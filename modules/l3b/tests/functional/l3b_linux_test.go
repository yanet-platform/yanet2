package l3b_test

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bobjectshm/l3bobjecttest"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

// counterServiceConfig returns two reals and an accepting source filter.
func counterServiceConfig() l3bobjectshm.VirtualServiceConfig {
	return l3bobjectshm.VirtualServiceConfig{
		SourceFilterRules: []l3bobjectshm.SourceFilterRule{
			{
				Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
				PortRanges: filter.PortRanges{
					{From: 1, To: 65535},
				},
			},
		},
		RealServers: []l3bobjectshm.RealServer{
			{Type: l3bobjectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.10"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
			{Type: l3bobjectshm.IPv4, DestinationAddress: netip.MustParseAddr("172.16.0.11"), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")},
		}, RingCapacity: 200,
	}
}

// publishedState snapshots publication identity and all worker counters.
func publishedState(t *testing.T, owner *testAgent) (uint64, []zone.CounterGroup) {
	t.Helper()
	generation, err := owner.Native.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	counters, err := generation.Counters(nil)
	require.NoError(t, err)
	if generation.Gen == nil {
		return 0, counters
	}
	return generation.Gen.Gen, counters
}

// Test_L3bVirtualService_RequiredCounterFailureReclaimsCandidate verifies every
// allocation failure leaves the active service, table, counters and pins intact.
func Test_L3bVirtualService_RequiredCounterFailureReclaimsCandidate(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	service, table := newVirtualService(t, owner, "svc", counterServiceConfig())
	require.NoError(t, service.SetRealServerState(0, true))
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish(owner.Native, owner.Delivery))
	publishModuleConfig(t, owner, "test", "svc")
	packet := classifyPacket(t, "10.0.0.1", "192.168.1.1", 12345, 80)
	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	sessions, _, _, err := service.ReadSessions(owner.Native, 0, 100)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	generation, counters := publishedState(t, owner)
	nativetest.FailEachAllocation(t, &owner.Native.Agent.BlockAllocator, func() error {
		candidate, err := createVirtualService(owner, "svc", counterServiceConfig(), table)
		if err == nil {
			require.NoError(t, candidate.Free())
		} else {
			require.Nil(t, candidate)
		}
		current, observed := publishedState(t, owner)
		require.Equal(t, generation, current)
		require.Equal(t, counters, observed)
		pins, _, _, readErr := service.ReadSessions(owner.Native, 0, 100)
		require.NoError(t, readErr)
		require.Equal(t, sessions, pins)
		require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
		return err
	})
}

// Test_L3bVirtualService_RealServerAllocationFailureReclaimsCandidate verifies
// the same complete unwind with an unpublished borrowed table.
func Test_L3bVirtualService_RealServerAllocationFailureReclaimsCandidate(t *testing.T) {
	owner := newCapacityAgent(t)
	before := owner.BlockAllocatorFreeSize()
	table, err := createSessionTable(owner, "svc", 1, 64)
	require.NoError(t, err)
	nativetest.FailEachAllocation(t, &owner.Native.Agent.BlockAllocator, func() error {
		candidate, err := createVirtualService(owner, "svc", counterServiceConfig(), table)
		if err != nil {
			require.Nil(t, candidate)
			return err
		}
		return candidate.Free()
	})
	require.NoError(t, table.Free())
	require.Equal(t, before, owner.BlockAllocatorFreeSize())
}

// Test_L3bVirtualService_InvalidRealFamilyPreservesActiveState verifies a bad
// later real allocates nothing and leaves published state usable for retry.
func Test_L3bVirtualService_InvalidRealFamilyPreservesActiveState(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	service, table := newVirtualService(t, owner, "svc", counterServiceConfig())
	require.NoError(t, service.Publish(owner.Native, owner.Delivery))
	publishModuleConfig(t, owner, "test", "svc")
	generation, counters := publishedState(t, owner)
	view, err := l3bobjecttest.Inspect(service)
	require.NoError(t, err)
	before := owner.BlockAllocatorFreeSize()
	for _, tc := range []struct {
		Name string
		Real l3bobjectshm.RealServer
	}{
		{
			"family mismatch",
			l3bobjectshm.RealServer{
				Type:               l3bobjectshm.IPv6,
				DestinationAddress: netip.MustParseAddr("2001:db8::1"),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
		{"invalid destination", l3bobjectshm.RealServer{Type: l3bobjectshm.IPv4, SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")}},
		{
			"unsupported type",
			l3bobjectshm.RealServer{
				Type:               99,
				DestinationAddress: netip.MustParseAddr("192.0.2.1"),
				SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
			},
		},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			for range 3 {
				config := counterServiceConfig()
				config.RealServers[1] = tc.Real
				candidate, err := createVirtualService(owner, "svc", config, table)
				require.Nil(t, candidate)
				require.ErrorIs(t, err, l3bobjectshm.ErrInvalidService)
				require.Equal(t, before, owner.BlockAllocatorFreeSize())
				current, observed := publishedState(t, owner)
				require.Equal(t, generation, current)
				require.Equal(t, counters, observed)
				got, err := l3bobjecttest.Inspect(service)
				require.NoError(t, err)
				require.Equal(t, view, got)
				require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
				retry, err := createVirtualService(owner, "svc", counterServiceConfig(), table)
				require.NoError(t, err)
				require.NoError(t, retry.Free())
				require.Equal(t, before, owner.BlockAllocatorFreeSize())
			}
		})
	}
}

// Test_L3bBackend_RequiredCounterFailurePreservesActiveState verifies failed
// replacement retains accepted settings and pins through a successful retry.
func Test_L3bBackend_RequiredCounterFailurePreservesActiveState(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	backend := l3b.NewBackend(owner.Native, owner.Delivery)
	request := &l3bpb.VirtualService{Name: "svc", SessionIndexSize: 64,
		SourceFilterRules: []*l3bpb.SourceFilterRule{
			{
				Net4S: []*commonpb.IPv4Network{commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("0.0.0.0/0"))},
				PortRanges: []*filterpb.PortRange{
					{From: 1, To: 65535},
				},
			},
		},
		RealServers: []*l3bpb.RealServer{
			{DestinationAddress: []byte{172, 16, 0, 10}, SourceNetwork: commonpb.NewIPNetworkFrom(xnetip.MustParseNetwork("192.0.2.0/24"))},
			{DestinationAddress: []byte{172, 16, 0, 11}, SourceNetwork: commonpb.NewIPNetworkFrom(xnetip.MustParseNetwork("192.0.2.0/24"))},
		}}
	require.NoError(t, backend.CreateService(request))
	require.NoError(t, backend.UpdateRealServerWeight("svc", 1, 0))
	require.NoError(t, backend.UpdateRealServerState("svc", 0, true))
	require.NoError(t, backend.UpdateRealServerState("svc", 1, true))
	publishModuleConfig(t, owner, "test", "svc")
	packet := classifyPacket(t, "10.0.0.1", "192.168.1.1", 12345, 80)
	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	accepted, err := backend.GetService("svc")
	require.NoError(t, err)
	sessions, _, _, err := backend.ListSessions("svc", 0, 100)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	replacement := proto.Clone(request).(*l3bpb.VirtualService)
	replacement.IndexMask = 1
	replacement.SchedulerFlags = l3bobjectshm.SchedulerCounter
	nativetest.FailEachAllocation(t, &owner.Native.Agent.BlockAllocator, func() error {
		generation, counters := publishedState(t, owner)
		err := backend.UpdateService(replacement)
		if err != nil {
			observed, readErr := backend.GetService("svc")
			require.NoError(t, readErr)
			require.Equal(t, accepted, observed)
			current, observedCounters := publishedState(t, owner)
			require.Equal(t, generation, current)
			require.Equal(t, counters, observedCounters)
		}
		pins, _, _, readErr := backend.ListSessions("svc", 0, 100)
		require.NoError(t, readErr)
		require.Equal(t, sessions, pins)
		return err
	})
	require.NoError(t, backend.UpdateService(replacement))
	pins, _, _, err := backend.ListSessions("svc", 0, 100)
	require.NoError(t, err)
	require.Equal(t, sessions, pins)
	result, err = harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
}

// Test_L3bModuleConfig_UpdateProtectsLinkedServiceLookup verifies counter ids
// resolve in the published registry, including duplicate and missing services.
func Test_L3bModuleConfig_UpdateProtectsLinkedServiceLookup(t *testing.T) {
	for _, tc := range []struct {
		Name     string
		Services []string
	}{
		{"present service", []string{"svc"}},
		{"duplicates and missing", []string{"svc", "other", "svc", "missing"}},
		{"missing service", []string{"missing"}},
		{"empty rules", nil},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			_, owner := setupL3bHarness(t, "port0", "test")
			for _, name := range []string{"svc", "other"} {
				service, _ := newVirtualService(t, owner, name, l3bobjectshm.VirtualServiceConfig{})
				require.NoError(t, service.Publish(owner.Native, owner.Delivery))
			}
			rules := make([]l3bshm.DestinationFilterRule, len(tc.Services))
			for idx, name := range tc.Services {
				rules[idx].VirtualService = name
			}
			module, err := l3bshm.NewModule(owner.Native, "lookup", rules)
			require.NoError(t, err)
			defer l3bshm.FreeModule(module)
			view := (*layout.L3bModuleConfig)(unsafe.Pointer(module))
			ids := unsafe.Slice(view.RuleLinkCounterIds.Get(), len(rules))
			links := unsafe.Slice(view.RuleObjectLinks.Get(), len(rules))
			generation, err := owner.Native.Instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			for idx, name := range tc.Services {
				object := generation.LookupObject(l3bobjectshm.VirtualServiceObjectType, name)
				if object == nil {
					require.EqualValues(t, layout.CounterInvalid, ids[idx])
				} else {
					require.Equal(t, cpconfig.LookupCounter(&object.LinkCounterRegistry, "packets"), ids[idx])
				}
			}
			if len(rules) == 4 {
				require.Equal(t, links[0], links[2])
				require.NotEqual(t, links[0], links[1])
			}
		})
	}
}

// Test_L3bModuleConfig_UpdateDuringOtherAgentPublication verifies native
// lookups remain valid while another agent replaces and frees services.
func Test_L3bModuleConfig_UpdateDuringOtherAgentPublication(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	publisher, err := agent.Attach(owner.Native.Instance, "publisher", uint64(l3bMemSize/2))
	require.NoError(t, err)
	table, err := l3bobjectshm.NewSessionTable(publisher, "svc", 1, 64, 16)
	require.NoError(t, err)
	current, err := l3bobjectshm.NewVirtualService(publisher, "svc", table, l3bobjectshm.VirtualServiceConfig{})
	require.NoError(t, err)
	delivery := cpconfig.WithDelivery(harness.NativeDelivery(t))
	require.NoError(t, current.Publish(publisher, delivery))
	var retired []*l3bobjectshm.VirtualServiceObject
	group, ctx := errgroup.WithContext(t.Context())
	ready := make(chan struct{})
	done := make(chan struct{})
	group.Go(func() error {
		for range 128 {
			select {
			case ready <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			module, err := l3bshm.NewModule(owner.Native, "lookup", []l3bshm.DestinationFilterRule{{VirtualService: "svc"}, {VirtualService: "svc"}})
			if err != nil {
				return err
			}
			view := (*layout.L3bModuleConfig)(unsafe.Pointer(module))
			ids := unsafe.Slice(view.RuleLinkCounterIds.Get(), 2)
			valid := ids[0] != uint64(layout.CounterInvalid) && ids[0] == ids[1]
			err = l3bshm.FreeModule(module)
			if !valid {
				return errors.New("lost published counter")
			}
			if err != nil {
				return err
			}
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	group.Go(func() error {
		for range 128 {
			select {
			case <-ready:
			case <-ctx.Done():
				return ctx.Err()
			}
			replacement, err := l3bobjectshm.NewVirtualService(publisher, "svc", table, l3bobjectshm.VirtualServiceConfig{})
			if err != nil {
				return err
			}
			if err := replacement.Publish(publisher, delivery); err != nil {
				return err
			}
			old := current
			current = replacement
			if err := old.Free(); errors.Is(err, cpconfig.ErrStillReferenced) {
				retired = append(retired, old)
			} else if err != nil {
				return fmt.Errorf("retired service: %w", err)
			}
			select {
			case done <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	require.NoError(t, group.Wait())
	for _, object := range retired {
		require.NoError(t, object.Free())
	}
}

// classifyPacket builds a TCP flow that the shared dataplane harness can pin.
func classifyPacket(t *testing.T, source, destination string, sourcePort, destinationPort uint16) gopacket.Packet {
	t.Helper()
	ethernet := layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: layers.EthernetTypeIPv4,
	}
	ipv4 := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolTCP, SrcIP: net.ParseIP(source), DstIP: net.ParseIP(destination)}
	tcp := layers.TCP{SrcPort: layers.TCPPort(sourcePort), DstPort: layers.TCPPort(destinationPort), Seq: 1, Window: 1024}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(&ipv4))
	return xpacket.LayersToPacket(t, &ethernet, &ipv4, &tcp)
}
