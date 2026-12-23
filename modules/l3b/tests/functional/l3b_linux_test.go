package l3b_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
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

// Test_L3b_AdmissionAuthority verifies that missing bindings never look like
// an unclaimed VIP and that incomplete Echo headers fail before VIP lookup.
func Test_L3b_AdmissionAuthority(t *testing.T) {
	harness, owner := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, owner, "port0", "test")
	settings := counterServiceConfig()
	settings.SchedulerFlags = objectshm.SchedulerCounter
	active, activeTable := newVirtualService(t, owner, "active", settings)
	require.NoError(t, active.Publish())
	settings.RealServers = nil
	service, table := newVirtualService(t, owner, "svc", settings)
	require.NoError(t, service.Publish())
	const vip = "192.168.1.1"
	rule := func(address, name string) moduleshm.DestinationFilterRule {
		binding := moduleshm.DestinationFilterRule{VIP: netip.MustParseAddr(address), VirtualService: name}
		if binding.VIP.Is4() {
			binding.Net4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(address + "/32")}
			binding.ProtoRanges = filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8)), filter.NewProtoRange(6, filter.AnySubtype())}
		} else {
			binding.Net6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(address + "/128")}
			binding.ProtoRanges = filter.ProtoRanges{filter.NewProtoRange(58, filter.ExactSubtype(128))}
		}
		return binding
	}
	rules := []moduleshm.DestinationFilterRule{
		rule(vip, "svc"), rule("192.168.1.3", "active"), rule("224.0.0.1", "svc"),
		rule("2001:db8::3", "active"), rule("2001:db8::4", "svc"), rule("ff02::1", "svc"),
	}
	rules[0].ProtoRanges = append(rules[0].ProtoRanges, filter.NewProtoRange(17, filter.AnySubtype()))
	module := publishClassifyModule(t, owner, "test", rules)
	config := (*layout.ModuleConfig)(unsafe.Pointer(module.Module()))
	cursor := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object())).WorkerCursors.Get()
	*cursor = 41
	activeCursor := (*layout.L3bSessionTableObject)(unsafe.Pointer(activeTable.Object())).WorkerCursors.Get()
	*activeCursor = 23
	metrics := append(moduleshm.ReasonNames(config), "echo_replied")
	for _, binding := range rules {
		metrics = append(metrics, moduleshm.EchoCounter(binding.VIP.AsSlice()))
	}
	check := func(t *testing.T, reason string, frame []byte) {
		t.Helper()
		before := make(map[string][2]uint64, len(metrics))
		for _, metric := range metrics {
			before[metric] = moduleCounter(t, harness.Instance(), metric)
		}
		result, err := harness.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Output)
		require.Equal(t, [][]byte{frame}, result.Drop)
		require.Contains(t, before, reason)
		for metric, expected := range before {
			if metric == reason {
				expected[0]++
				expected[1] += uint64(len(frame))
			}
			require.Equal(t, expected, moduleCounter(t, harness.Instance(), metric), metric)
		}
		require.EqualValues(t, 41, *cursor)
		require.EqualValues(t, 23, *activeCursor)
		for _, name := range []string{"svc", "active"} {
			packets, octets := counterOf(t, harness, name, "incoming")
			require.Zero(t, packets)
			require.Zero(t, octets)
		}
	}
	echo := func(client, destination string) []byte { return classifyFrame(client, destination, 0, 0, 1, 8, nil) }
	claimed := echo("10.0.0.1", vip)
	unclaimed := echo("10.0.0.1", "192.168.1.2")
	check(t, "echo_vip", echo("0.1.2.3", "224.0.0.1"))
	check(t, "echo_client", echo("0.1.2.3", vip))
	check(t, "echo_inactive", claimed)
	echo6 := func(destination string) []byte { return classifyFrame("2001:db8::1", destination, 0, 0, 58, 128, nil) }
	check(t, "echo_vip", echo("10.0.0.1", "224.0.0.1"))
	check(t, "echo_vip", echo6("ff02::1"))
	for _, frame := range [][]byte{claimed, echo6("2001:db8::4")} {
		for length := 1; length < 8; length++ {
			check(t, "malformed_icmp", shortICMPFrame(frame, len(frame)-8, length))
		}
	}
	check(t, "no_match", unclaimed)
	check(t, "no_match", echo6("2001:db8::2"))
	check(t, "echo_inactive", echo6("2001:db8::4"))
	// The native harness runs workers only on demand. Restore each omitted
	// part before releasing the configuration to its allocator.
	t.Run("missing descriptor", func(t *testing.T) {
		bindings := config.Bindings.Get()
		defer config.Bindings.Set(bindings)
		config.Bindings.Set(nil)
		check(t, "acquisition", claimed)
		check(t, "acquisition", echo6("2001:db8::3"))
		check(t, "acquisition", unclaimed)
		check(t, "acquisition", classifyFrame("10.0.0.1", "192.168.1.2", 12345, 80, 6, 2, nil))
		check(t, "echo_vip", echo("0.1.2.3", "224.0.0.1"))
	})
	t.Run("broken transport chain", func(t *testing.T) {
		binding := config.Bindings.Get()
		original := *binding
		defer func() { *binding = original }()
		binding.PortPresent, binding.Port = 1, 80
		for _, protocol := range []byte{6, 17} {
			match := classifyFrame("10.0.0.1", vip, 12345, 80, protocol, 2, nil)
			miss := classifyFrame("10.0.0.1", vip, 12345, 81, protocol, 2, nil)
			binding.Next = original.Next
			check(t, "no_match", miss)
			for _, next := range []uint32{0, config.DestinationFilterRuleCount, 1} {
				binding.Next = next
				check(t, "acquisition", miss)
				check(t, "acquisition", match)
			}
		}
		binding.Next = 1
		check(t, "acquisition", claimed)
	})
	t.Run("missing VIP groups", func(t *testing.T) {
		groups := config.EchoGroups.Get()
		defer config.EchoGroups.Set(groups)
		config.EchoGroups.Set(nil)
		check(t, "acquisition", unclaimed)
		check(t, "acquisition", claimed)
	})
	t.Run("invalid echo counter", func(t *testing.T) {
		group := config.EchoGroups.Get()
		index := group.Replied
		defer func() { group.Replied = index }()
		group.Replied = config.CpModule.CounterRegistry.Count
		check(t, "acquisition", claimed)
	})
	check(t, "echo_inactive", claimed)
	sessions, _ := readEchoSessions(t, service)
	require.Empty(t, sessions)
	sessions, _ = readEchoSessions(t, active)
	require.Empty(t, sessions)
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
			harness, agent := setupL3bHarness(t, "port0", "bootstrap")
			// The harness bootstrap has no accepted v2 identity.
			require.NoError(t, cpconfig.DeleteModule(harness.Instance(), "l3b", "bootstrap", agent.Delivery))
			ctx := t.Context()
			domain, err := objectshm.ClockDomain()
			require.NoError(t, err)
			assignment := l3b.HealthAssignment{ID: "local", VS: "svc", Revision: "v2", ClockDomain: domain, LeaseMs: 30000}
			request := &pb.VirtualService{Name: "svc", Key: &pb.VsKey{Vip: []byte{192, 168, 1, 1}, Port: new(uint32(80))}, Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), MaxSessionSlots: new(uint32(64)), SourceBaseIpv4: []byte{192, 0, 2, 1}, Reals: pb.NewRealList(nil)}
			assignment.Checks = []l3b.HealthCheck{{ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 30000}}
			for idx, addr := range []string{"172.16.0.10", "172.16.0.11"} {
				request.Reals = pb.NewRealList(append(request.Reals.Items(), &pb.Real{Key: &pb.RealKey{DestinationAddress: netip.MustParseAddr(addr).AsSlice()}, InitialWeight: new(uint32(1 - idx))}))
			}
			backend, err := l3b.NewHealthPublisher(agent.Native, []l3b.HealthAssignment{assignment}, agent.Delivery)
			require.NoError(t, err)
			permit := func(kind pb.Kind, name string) []byte {
				t.Helper()
				grant, err := backend.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := backend.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
			require.NoError(t, err)
			_, err = backend.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
			require.NoError(t, err)
			request.Parent = &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}
			created, err := backend.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: request, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, "svc")})
			require.NoError(t, err)
			ref := &pb.ObjectRef{Name: "svc", Incarnation: created.Accepted.Incarnation}
			runtime, err := backend.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: "svc"})
			require.NoError(t, err)

			header := &pb.HealthContext{AssignmentId: []byte("local"), ActivationId: runtime.Page.VsState.HealthActivationId, ConfigRevision: []byte("v2"), Seq: 1}
			update := &pb.UpdateRealServerStateRequest{Name: "svc", ExpectedToken: created.Accepted.Token}
			checks := &pb.SubmitHealthViewRequest{Context: header}
			stream, err := backend.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: header.AssignmentId, ActivationId: header.ActivationId})
			require.NoError(t, err)
			header.StreamId = stream.StreamId
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			for idx, row := range runtime.Page.Reals {
				update.Targets = append(update.Targets, &pb.SetState{Real: row.Real, Enabled: new(true)})
				checks.Checks = append(checks.Checks, &pb.CheckerEvidence{Vs: ref, Real: row.Real, CheckerId: []byte("probe"), ProbeId: []byte{byte(idx + 1)}, ProbeStartedMs: now, ProbeCompletedMs: now, Success: new(true)})
			}
			enabled, err := backend.UpdateRealServerState(ctx, update)
			require.NoError(t, err)
			_, err = backend.SubmitHealthView(ctx, checks)
			require.NoError(t, err)
			inventory, err := backend.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: request.Parent})
			require.NoError(t, err)
			require.Equal(t, ref.Name, inventory.Page.Members[0].Name)
			_, err = backend.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "test", Services: pb.NewServiceList([]*pb.ServiceBinding{{Service: request.Parent, MembershipRevision: inventory.Page.MembershipRevision}})}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test")})
			require.NoError(t, err)
			wirePipeline(t, harness, agent, "port0", "test")
			key := fmt.Sprintf("vs-%x", sha256.Sum256([]byte("svc")))
			instance := harness.Instance()
			names, err := counterNames(instance, objectCounters(key))
			require.NoError(t, err)
			firstCounter := fmt.Sprintf("real/%x", runtime.Page.Reals[0].Real.Incarnation)
			secondCounter := fmt.Sprintf("real/%x", runtime.Page.Reals[1].Real.Incarnation)
			expected := objectshm.ServiceMetrics()
			for _, counter := range []string{firstCounter, secondCounter} {
				expected = append(expected, counter)
				for _, reason := range objectshm.RealMetrics()[1:] {
					expected = append(expected, counter+"/"+reason)
				}
			}
			require.ElementsMatch(t, expected, names)

			flow := servicePacket(t, 12345)
			require.Equal(t, "172.16.0.10", outerDestination(t, harness, flow))
			state := readServiceState(t, agent, key)
			require.Positive(t, state.TableReferences)
			incoming, err := readCounter(instance, objectCounters(key), "incoming")
			require.NoError(t, err)
			require.Equal(t, []uint64{1, uint64(len(flow.Data()))}, incoming)
			real, err := readCounter(instance, objectCounters(key), firstCounter)
			require.NoError(t, err)
			require.Equal(t, []uint64{1, uint64(len(flow.Data()) + 20)}, real)
			link, err := readCounter(instance, linkCounter(key, "test"), "packets")
			require.NoError(t, err)
			require.Equal(t, []uint64{1}, link)

			replacement := &pb.UpdateVirtualServiceRequest{Vs: proto.Clone(request).(*pb.VirtualService), ExpectedToken: enabled.Accepted.Token}
			replacement.Vs.Scheduler = pb.Scheduler_SCHEDULER_WRR.Enum()
			for _, member := range replacement.Vs.Reals.Items() {
				member.InitialWeight = nil
			}
			read := func() *pb.SnapshotPage {
				t.Helper()
				view, err := backend.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "svc"})
				require.NoError(t, err)
				return view.Page
			}
			list := func() []*pb.SessionRecord {
				t.Helper()
				view, err := backend.ListSessions(ctx, &pb.ListSessionsRequest{Name: "svc"})
				require.NoError(t, err)
				require.True(t, view.Page.Complete)
				return view.Page.Records
			}
			for idx := range 3 {
				accepted, sessions := read(), list()
				require.Len(t, sessions, idx+1)
				before := readServiceState(t, agent, key)
				capacity := agent.BlockAllocatorFreeSize()
				restore := nativetest.LeaveOnly(t, &agent.Native.Agent.BlockAllocator, tc.blocks...)
				_, err = backend.UpdateVirtualService(ctx, replacement)
				restore()
				require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
				require.Equal(t, capacity, agent.BlockAllocatorFreeSize())
				require.Equal(t, before, readServiceState(t, agent, key))
				require.True(t, proto.Equal(accepted, read()))
				members, err := backend.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{})
				require.NoError(t, err)
				require.Len(t, members.Page.Members, 1)
				require.True(t, proto.Equal(ref, members.Page.Members[0]))
				preserved := list()
				require.Len(t, preserved, len(sessions))
				for idx, row := range sessions {
					require.True(t, proto.Equal(row, preserved[idx]))
				}
				require.Equal(t, "172.16.0.10", outerDestination(t, harness, flow))
				require.Equal(t, "172.16.0.10", outerDestination(t, harness, servicePacket(t, uint16(20000+idx))))
			}
			previous := readServiceState(t, agent, key)
			_, err = backend.UpdateVirtualService(ctx, replacement)
			require.NoError(t, err)
			current := readServiceState(t, agent, key)
			require.NotEqual(t, previous.Service, current.Service)
			require.Equal(t, previous.Table, current.Table)
			require.Positive(t, current.TableReferences)
			require.Equal(t, previous.Counters, current.Counters)
			view, _, states, err := pb.DecodeVirtualServiceExport(read().Chunk)
			require.NoError(t, err)
			require.Equal(t, pb.Scheduler_SCHEDULER_WRR, view.GetScheduler())
			require.Zero(t, states[1].ConfiguredWeight)
			require.Equal(t, "172.16.0.10", outerDestination(t, harness, flow))
			require.Equal(t, "172.16.0.10", outerDestination(t, harness, servicePacket(t, 54321)))
			pins := map[uint32]string{}
			for _, session := range list() {
				pins[session.Key.GetClientPort()] = net.IP(session.Real.Key.DestinationAddress).String()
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
			require.NoError(t, moduleshm.Free(agent.Native.Instance, module))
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
			err = moduleshm.Free(updatingAgent.Native.Instance, module)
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
