package l3b_test

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sync/errgroup"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v1"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// counterServiceConfig returns two reals and an accepting source filter.
func counterServiceConfig() objectshm.VirtualServiceConfig {
	return objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers: []objectshm.RealServer{
			{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.10"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
			{Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.11"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
		},
		RingCapacity: 200,
	}
}

// servicePacket builds a TCP flow of the given source port towards the
// service address the "test" module routes.
func servicePacket(t *testing.T, sourcePort uint16) gopacket.Packet {
	t.Helper()
	ethernet := layers.Ethernet{SrcMAC: net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}, DstMAC: net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}, EthernetType: layers.EthernetTypeIPv4}
	ipv4 := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolTCP, SrcIP: net.ParseIP("10.0.0.1"), DstIP: net.ParseIP("192.168.1.1")}
	tcp := layers.TCP{SrcPort: layers.TCPPort(sourcePort), DstPort: 80, Seq: 1, Window: 1024}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(&ipv4))
	return xpacket.LayersToPacket(t, &ethernet, &ipv4, &tcp)
}

// outerDestination sends one packet and returns the destination of the
// tunnel it left in.
func outerDestination(t *testing.T, harness *nativetest.Dataplane, packet gopacket.Packet) string {
	t.Helper()
	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 1)
	parsed, err := framework.NewPacketParser().ParsePacket(result.Output[0].RawData)
	require.NoError(t, err)
	require.True(t, parsed.IsTunneled)
	return parsed.DstIP.String()
}

// Test_L3bVirtualService_EachAllocationFailurePreservesPublishedState
// verifies that a replacement candidate refused at any of its allocations
// leaves the serving generation, the borrowed table and the pinned flows
// untouched.
func Test_L3bVirtualService_EachAllocationFailurePreservesPublishedState(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	service, table := newVirtualService(t, owner, "svc", counterServiceConfig())
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish())
	module := publishModuleConfig(t, owner, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	require.Equal(t, "172.16.0.10", outerDestination(t, harness, servicePacket(t, 12345)))
	sessions, next, _, err := service.ReadSessions(0, 100)
	require.NoError(t, err)
	require.Zero(t, next)
	require.Len(t, sessions, 1)
	state := readServiceState(t, owner, "svc")
	nativetest.FailEachAllocation(t, &owner.Native.Agent.BlockAllocator, func() error {
		candidate, err := createVirtualService(owner, "svc", counterServiceConfig(), table)
		if err != nil {
			require.Nil(t, candidate)
		} else {
			require.NoError(t, candidate.Free())
		}
		require.Equal(t, state, readServiceState(t, owner, "svc"))
		pins, _, _, readErr := service.ReadSessions(0, 100)
		require.NoError(t, readErr)
		require.Equal(t, sessions, pins)
		require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
		return err
	})
}

// Test_L3bVirtualService_InvalidRealFamilyPreservesActiveState verifies that
// rejecting a later real allocates nothing and leaves the published state,
// the borrowed table and the retry over it intact.
func Test_L3bVirtualService_InvalidRealFamilyPreservesActiveState(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	service, table := newVirtualService(t, owner, "svc", counterServiceConfig())
	require.NoError(t, service.Publish())
	module := publishModuleConfig(t, owner, "test", "svc")
	t.Cleanup(func() { _ = module.Free() })

	state := readServiceState(t, owner, "svc")
	require.NotZero(t, state.Service)
	require.NotZero(t, state.Table)
	require.Positive(t, state.TableReferences)
	view, err := service.Inspect()
	require.NoError(t, err)
	capacity := owner.BlockAllocatorFreeSize()
	for _, tc := range []struct {
		name string
		real objectshm.RealServer
	}{
		{"family mismatch", objectshm.RealServer{Type: objectshm.IPv6, DestinationAddress: netip.MustParseAddr("2001:db8::1"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")}},
		{"invalid destination", objectshm.RealServer{Type: objectshm.IPv4, SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")}},
		{"unsupported type", objectshm.RealServer{Type: objectshm.IPFamily(99), DestinationAddress: netip.MustParseAddr("192.0.2.1"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 3 {
				config := counterServiceConfig()
				config.RealServers[1] = tc.real
				var candidate *testService
				var err error
				require.NotPanics(t, func() {
					candidate, err = createVirtualService(owner, "svc", config, table)
				})
				require.ErrorContains(t, err, "real server 1")
				require.Nil(t, candidate)
				require.Equal(t, capacity, owner.BlockAllocatorFreeSize())
				require.Equal(t, state, readServiceState(t, owner, "svc"))
				observed, err := service.Inspect()
				require.NoError(t, err)
				require.Equal(t, view, observed)
				require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
				retry, err := createVirtualService(owner, "svc", counterServiceConfig(), table)
				require.NoError(t, err)
				require.NoError(t, retry.Free())
				require.Equal(t, capacity, owner.BlockAllocatorFreeSize())
			}
		})
	}
}

// Test_L3bBackend_AllocationFailurePreservesActiveState verifies that a
// real rejected update keeps accepted state, accounting and pins through retry.
func Test_L3bBackend_AllocationFailurePreservesActiveState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		blocks []uintptr
	}{
		{name: "empty arena"},
		{name: "one object block", blocks: []uintptr{2048}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, agent := setupL3bHarness(t, "port0", "test")
			wirePipeline(t, harness, agent, "port0", "test")
			backend := l3b.NewBackend(agent.Native, agent.Delivery)
			request := &l3bfb.VirtualServiceT{
				Name:             "svc",
				SessionIndexSize: 64,
				SourceFilterRules: []*l3bfb.SourceFilterRuleT{{
					Net4s:      []*commonfb.IPv4NetworkT{commonfb.NewIPv4Network(xnetip.MustParseNetwork4("0.0.0.0/0"))},
					PortRanges: []*filterfb.PortRangeT{{From: 1, To: 65535}},
				}},
				RealServers: []*l3bfb.RealServerT{
					{DestinationAddress: []byte{172, 16, 0, 10}, SourceNetwork: commonfb.NewIPNetwork(xnetip.MustParseNetwork("192.0.2.0/24"))},
					{DestinationAddress: []byte{172, 16, 0, 11}, SourceNetwork: commonfb.NewIPNetwork(xnetip.MustParseNetwork("192.0.2.0/24"))},
				},
			}
			require.NoError(t, backend.CreateService(fbtest.Receive(l3bfb.NewCreateServiceRequest(request)).Service(nil)))
			require.NoError(t, backend.UpdateRealServerWeight("svc", 1, 0))
			require.NoError(t, backend.UpdateRealServerState("svc", 0, true))
			require.NoError(t, backend.UpdateRealServerState("svc", 1, true))
			module := publishModuleConfig(t, agent, "test", "svc")
			t.Cleanup(func() { _ = module.Free() })
			instance := harness.Instance()
			names, err := counterNames(instance, objectCounters("svc"))
			require.NoError(t, err)
			require.Equal(t, []string{"filter_rejected", "icmp_replied", "incoming", "real/0", "real/1", "real_disabled", "ring_empty"}, names)

			flow := servicePacket(t, 12345)
			require.Equal(t, "172.16.0.10", outerDestination(t, harness, flow))
			state := readServiceState(t, agent, "svc")
			require.Positive(t, state.TableReferences)
			incoming, err := readCounter(instance, objectCounters("svc"), "incoming")
			require.NoError(t, err)
			require.Equal(t, []uint64{1, uint64(len(flow.Data()))}, incoming)
			real, err := readCounter(instance, objectCounters("svc"), "real/0")
			require.NoError(t, err)
			require.Equal(t, incoming, real)
			link, err := readCounter(instance, linkCounter("svc", "test"), "packets")
			require.NoError(t, err)
			require.Equal(t, []uint64{1}, link)

			replacement := *request
			replacement.IndexMask = 1
			replacement.SchedulerFlags = objectshm.SchedulerCounter
			for idx := range 3 {
				accepted, err := backend.GetService("svc")
				require.NoError(t, err)
				sessions, next, _, err := backend.ListSessions("svc", 0, 100)
				require.NoError(t, err)
				require.Zero(t, next)
				before := readServiceState(t, agent, "svc")
				capacity := agent.BlockAllocatorFreeSize()
				restore := nativetest.LeaveOnly(t, &agent.Native.Agent.BlockAllocator, tc.blocks...)
				err = backend.UpdateService(fbtest.Receive(l3bfb.NewUpdateServiceRequest(&replacement)).Service(nil))
				restore()
				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				require.Equal(t, capacity, agent.BlockAllocatorFreeSize())
				require.Equal(t, before, readServiceState(t, agent, "svc"))
				view, err := backend.GetService("svc")
				require.NoError(t, err)
				require.Equal(t, accepted, view)
				require.Equal(t, []string{"svc"}, backend.ListServices())
				preserved, next, _, err := backend.ListSessions("svc", 0, 100)
				require.NoError(t, err)
				require.Zero(t, next)
				require.Equal(t, sessions, preserved)
				require.Equal(t, "172.16.0.10", outerDestination(t, harness, flow))
				require.Equal(t, "172.16.0.10", outerDestination(t, harness, servicePacket(t, uint16(20000+idx))))
			}
			previous := readServiceState(t, agent, "svc")
			require.NoError(t, backend.UpdateService(fbtest.Receive(l3bfb.NewUpdateServiceRequest(&replacement)).Service(nil)))
			current := readServiceState(t, agent, "svc")
			require.NotEqual(t, previous.Service, current.Service)
			require.Equal(t, previous.Table, current.Table)
			require.Positive(t, current.TableReferences)
			require.Equal(t, previous.Counters, current.Counters)
			view, err := backend.GetService("svc")
			require.NoError(t, err)
			response := fbtest.Receive(view).UnPack()
			require.EqualValues(t, 1, response.IndexMask)
			require.Zero(t, response.RealServers[1].Weight)
			require.Equal(t, "172.16.0.10", outerDestination(t, harness, flow))
			require.Equal(t, "172.16.0.10", outerDestination(t, harness, servicePacket(t, 54321)))
			sessions, next, _, err := backend.ListSessions("svc", 0, 100)
			require.NoError(t, err)
			require.Zero(t, next)
			pins := map[uint16]string{}
			for _, session := range sessions {
				pins[session.SourcePort] = session.RealAddress.String()
			}
			require.Equal(t, "172.16.0.10", pins[12345])
			require.Equal(t, "172.16.0.10", pins[54321])
		})
	}
}

// Test_L3bModuleConfig_UpdateProtectsLinkedServiceLookup verifies that each
// rule carries the link counter of its service as the published generation
// registers it, and no counter for a service it cannot find.
func Test_L3bModuleConfig_UpdateProtectsLinkedServiceLookup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		services []string
	}{
		{name: "present service", services: []string{"svc"}},
		{name: "multiple duplicate and missing services", services: []string{"svc", "other", "svc", "missing"}},
		{name: "missing service", services: []string{"missing"}},
		{name: "empty rules"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, agent := setupL3bHarness(t, "port0", "test")
			for _, name := range []string{"svc", "other"} {
				service, _ := newVirtualService(t, agent, name, objectshm.VirtualServiceConfig{})
				require.NoError(t, service.Publish())
			}
			rules := make([]moduleshm.DestinationFilterRule, len(tc.services))
			for idx, name := range tc.services {
				rules[idx].VirtualService = name
			}
			module, err := moduleshm.NewConfig(agent.Native, "lookup", rules)
			require.NoError(t, err)
			config := (*layout.ModuleConfig)(unsafe.Pointer(module))
			ids := unsafe.Slice(config.RuleLinkCounterIds.Get(), len(rules))
			links := unsafe.Slice(config.RuleObjectLinks.Get(), len(rules))
			generation, err := agent.Native.Instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			for idx, name := range tc.services {
				object := generation.LookupObject(objectshm.VirtualServiceObjectType, name)
				if object == nil {
					require.EqualValues(t, layout.CounterInvalid, ids[idx])
					continue
				}
				require.Equal(t, cpconfig.LookupCounter(&object.LinkCounterRegistry, "packets"), ids[idx])
			}
			if len(rules) == 4 {
				require.Equal(t, links[0], links[2], "rules naming one service share its link")
				require.NotEqual(t, links[0], links[1])
			}
			require.NoError(t, moduleshm.Free(module))
			require.NoError(t, agent.DeleteObject(objectshm.VirtualServiceObjectType, "other"))
		})
	}
}

// Test_L3bModuleConfig_UpdateDuringOtherAgentPublication verifies that module
// builds keep the counter of a service another agent replaces and frees.
func Test_L3bModuleConfig_UpdateDuringOtherAgentPublication(t *testing.T) {
	harness, updatingAgent := setupL3bHarness(t, "port0", "test")
	// Leave control-plane capacity for metadata.
	publishingAgent := attachTestAgent(t, harness, "l3b-publisher", l3bMemSize/2)
	current, table := newVirtualService(t, publishingAgent, "svc", objectshm.VirtualServiceConfig{})
	require.NoError(t, current.Publish())

	const rounds = 128
	ready := make(chan struct{})
	published := make(chan struct{})
	group, ctx := errgroup.WithContext(t.Context())
	updates, replacements, retiredFrees := 0, 0, 0
	group.Go(func() error {
		for range rounds {
			module, err := moduleshm.NewConfig(updatingAgent.Native, "lookup", []moduleshm.DestinationFilterRule{
				{VirtualService: "svc"}, {VirtualService: "svc"},
			})
			if err != nil {
				return err
			}
			config := (*layout.ModuleConfig)(unsafe.Pointer(module))
			ids := unsafe.Slice(config.RuleLinkCounterIds.Get(), 2)
			lost := ids[0] == layout.CounterInvalid || ids[0] != ids[1]
			err = moduleshm.Free(module)
			if lost {
				return fmt.Errorf("a rule lost the counter of the published service: %v", ids)
			}
			if err != nil {
				return err
			}
			updates++
			select {
			case ready <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			// Synchronize rounds only after the observed build has returned.
			select {
			case <-published:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	group.Go(func() error {
		for range rounds {
			replacement, err := createVirtualService(publishingAgent, "svc", objectshm.VirtualServiceConfig{}, table)
			if err != nil {
				return err
			}
			select {
			case <-ready:
			case <-ctx.Done():
				return errors.Join(ctx.Err(), replacement.Free())
			}
			if err := replacement.Publish(); err != nil {
				return errors.Join(err, replacement.Free())
			}
			previous := current
			current = replacement
			replacements++
			// The publish may have retired a generation the other
			// goroutine's lookup still pins, so the retiring free can be
			// answered with still-referenced until that read drains; keep
			// trying, but bound the wait so a leaked pin reports instead of
			// hanging the suite.
			freeDeadline := time.Now().Add(30 * time.Second)
			for {
				err := previous.Free()
				if !errors.Is(err, cpconfig.ErrStillReferenced) {
					if err != nil {
						return err
					}
					break
				}
				if time.Now().After(freeDeadline) {
					return fmt.Errorf("retired service stayed referenced for %v; a generation pin leaked", 30*time.Second)
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Millisecond):
				}
			}
			retiredFrees++
			select {
			case published <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	require.NoError(t, group.Wait())
	require.Equal(t, rounds, updates)
	require.Equal(t, rounds, replacements)
	require.Equal(t, rounds, retiredFrees)
	require.NoError(t, publishingAgent.DeleteObject(objectshm.VirtualServiceObjectType, "svc"))
	require.NoError(t, current.Free())
	require.NoError(t, publishingAgent.DeleteObject(objectshm.SessionTableObjectType, "svc"))
	require.NoError(t, table.Free())
}
