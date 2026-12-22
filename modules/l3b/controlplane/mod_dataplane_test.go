package l3b_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// nativeDataplane starts a helper with one input device that loads the L3B
// and forward modules and both L3B object types.
func nativeDataplane(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	return nativeDataplaneWorkers(t, 1)
}

func nativeDataplaneWorkers(t *testing.T, workers int) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativeWorkerConfig(workers))
}

func nativeWorkerConfig(workers int) nativetest.Config {
	return nativetest.Config{
		Workers:  workers,
		CPMemory: uint64(128 * datasize.MB), Devices: []string{"port0"}, DeviceTypes: []string{"plain"},
		Modules: []string{"l3b", "forward", "unrdup"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	}
}

// nativePipeline publishes, through an agent of its own, the chain the "test"
// module configuration is reached through: L3B, then a forward sink to the
// "port0" device. The module configuration is published first.
func nativePipeline(t *testing.T, dataplane *nativetest.Dataplane, before ...cpconfig.ChainModuleConfig) {
	t.Helper()
	namedPipeline(t, dataplane, "test", before...)
}

func namedPipeline(t *testing.T, dataplane *nativetest.Dataplane, module string, before ...cpconfig.ChainModuleConfig) {
	t.Helper()
	owner, err := agent.Attach(dataplane.Instance(), "topology", uint64(16*datasize.MB))
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{
		{Target: "port0", Mode: forwardshm.ModeOut, Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}},
		{Target: "port0", Mode: forwardshm.ModeOut, Src6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, Dst6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, options...))
	modules := append(before, cpconfig.ChainModuleConfig{Type: "l3b", Name: module}, cpconfig.ChainModuleConfig{Type: "forward", Name: "sink"})
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "test", Modules: modules}, Weight: 1}}}}, options...))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{{Name: "test", Functions: []string{"test"}}, {Name: "out"}}, options...))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, options...))
}

// Test_L3BModule_NativeRPCAndDataplane verifies that IPv4 and IPv6 pins
// survive weight changes, descriptor replacement and session table growth.
func Test_L3BModule_NativeRPCAndDataplane(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplaneWorkers(t, 2)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	originalInstance := dataplane.Instance()
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	families := []struct{ name, client, vip, real, source, outside string }{
		{"svc4", "10.0.0.1", "192.0.2.100", "192.0.2.1", "198.51.100.1", "198.51.100.200"},
		{"svc6", "2001:db8::1", "2001:db8:ffff::1", "2001:db8:2::1", "2001:db8:3::1", "2001:db8:1::1"},
	}
	for _, tc := range families {
		config.Health = append(config.Health, l3b.HealthAssignment{ID: tc.name, VS: tc.name, Revision: "revision", ClockDomain: domain, LeaseMs: 30000,
			Checks: []l3b.HealthCheck{{Address: tc.real, ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 30000}}})
	}
	config.Policy.SessionDefaultSlots = new(uint32(60))
	config.Policy.MaxSessionSlots = new(uint32(1024))
	options := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(options))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, module.Close()) })
	require.NotSame(t, originalInstance.Dp, module.NativeAgent().Instance.Dp)
	require.NoError(t, dataplane.UseAllocatorMapping(module.NativeAgent().Instance))
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, options))

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.WaitForHandlers(true))
	module.RegisterService(server)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close(); <-served })
	connection, err := grpc.NewClient("passthrough:///l3b", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := pb.NewL3BServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	bindings := &pb.BindingList{}
	for _, tc := range families {
		service := &pb.VirtualService{Name: tc.name, Parent: &pb.ObjectRef{Name: "parent", Incarnation: parent.GetAccepted().GetIncarnation()},
			Key: &pb.VsKey{Vip: netip.MustParseAddr(tc.vip).AsSlice(), Port: new(uint32(80))}, Scheduler: pb.Scheduler_SCHEDULER_WRR.Enum(),
			Reals: &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: netip.MustParseAddr(tc.real).AsSlice()}, InitialWeight: new(uint32(1))}}}}
		if netip.MustParseAddr(tc.source).Is4() {
			service.SourceBaseIpv4 = netip.MustParseAddr(tc.source).AsSlice()
		} else {
			service.SourceBaseIpv6 = netip.MustParseAddr(tc.source).AsSlice()
		}
		created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, tc.name)})
		require.NoError(t, err)
		ref := &pb.ObjectRef{Name: tc.name, Incarnation: created.GetAccepted().GetIncarnation()}
		bindings.Members = append(bindings.Members, ref)
		state, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: tc.name})
		require.NoError(t, err)
		require.EqualValues(t, 64, state.Page.VsState.FrontSlots)
		real := state.Page.Reals[0].Real
		_, err = client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{Name: tc.name, ExpectedToken: created.GetAccepted().GetToken(), Targets: []*pb.SetState{{Real: real, Enabled: new(true)}}})
		require.NoError(t, err)
		open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(tc.name), ActivationId: state.Page.VsState.HealthActivationId}
		stream, err := client.OpenHealthStream(ctx, open)
		require.NoError(t, err)
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		_, err = client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{AssignmentId: open.AssignmentId, ActivationId: open.ActivationId, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("revision")},
			Checks: []*pb.CheckerEvidence{{Vs: ref, Real: real, CheckerId: []byte("probe"), ProbeId: []byte("first"), Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now}}})
		require.NoError(t, err)
	}
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "test", Bindings: bindings}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test")})
	require.NoError(t, err)
	firstStatus, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test", Limit: 1})
	require.NoError(t, err)
	require.Equal(t, pb.Adoption_ADOPTION_NOT_APPLICABLE, firstStatus.Page.Adoption)
	require.NotEmpty(t, firstStatus.Page.End.NextCursor)
	require.Len(t, firstStatus.Page.Groups, 3)
	nativePipeline(t, dataplane)
	lastStatus, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test", Limit: 2, Cursor: firstStatus.Page.End.NextCursor})
	require.NoError(t, err)
	require.True(t, lastStatus.Page.End.Complete)
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, lastStatus.Page.Adoption)
	require.Len(t, lastStatus.Page.Workers, 1)
	attached, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test", Limit: 1})
	require.NoError(t, err)
	require.Len(t, attached.Page.Workers, 1)
	require.NotEqual(t, attached.Page.Workers[0].WorkerId, lastStatus.Page.Workers[0].WorkerId)
	require.Equal(t, attached.Page.Cohort, lastStatus.Page.Cohort)
	require.Equal(t, firstStatus.Page.AcceptedToken, lastStatus.Page.AcceptedToken)
	require.NotEqual(t, firstStatus.Page.TargetPublication, lastStatus.Page.TargetPublication)
	require.Len(t, lastStatus.Page.Groups, 1)
	require.NotEqual(t, firstStatus.Page.Groups[2].SemanticId, lastStatus.Page.Groups[0].SemanticId)
	require.Equal(t, lastStatus.Page.TargetPublication, lastStatus.Page.Groups[0].Provenance)
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config:        &pb.ModuleConfig{Name: "test", Bindings: bindings, Metadata: new("changed")},
		ExpectedToken: firstStatus.Page.AcceptedToken,
	})
	require.NoError(t, err)
	_, err = client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test", Cursor: firstStatus.Page.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	t.Log("module continuation survived topology publication and expired on accepted change")
	for idx, family := range families {
		ipv6 := idx != 0
		source, destination, outsideDestination := family.client, family.vip, family.outside
		objectName := fmt.Sprintf("vs-%x", sha256.Sum256([]byte(family.name)))
		read := func(cursor []byte, limit uint32) *pb.SessionPage {
			t.Helper()
			result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: family.name, Cursor: cursor, Limit: limit})
			require.NoError(t, err)
			require.NoError(t, result.Page.Validate())
			return result.Page
		}
		started, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		instance := dataplane.Instance()
		admitted := nativeFrame(t, ipv6, layers.IPProtocolUDP, source, destination, 12345, 80)
		result, err := dataplane.Round(0, 0, admitted)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		packet := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		require.Equal(t, family.real, packet.NetworkLayer().NetworkFlow().Dst().String())
		page := read(nil, 1)
		require.Len(t, page.Batches[0].Records, 1)
		require.EqualValues(t, 12345, page.Batches[0].Records[0].Key.GetClientPort())
		require.Equal(t, netip.MustParseAddr(family.real).AsSlice(), page.Batches[0].Records[0].Real.Key.DestinationAddress)
		require.GreaterOrEqual(t, page.Batches[0].Records[0].ExpiresAtMs, started+60000)
		require.LessOrEqual(t, page.Batches[0].Records[0].ExpiresAtMs, page.Batches[0].GetNowMs()+60000)
		counts := nativeServiceCounts(t, instance, objectName)
		require.EqualValues(t, 1, counts["incoming"])
		realCounter := fmt.Sprintf("real/%x", page.Batches[0].Records[0].Real.Incarnation)
		require.EqualValues(t, 1, counts[realCounter])
		observed, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: family.name})
		require.NoError(t, err)
		require.Len(t, observed.Page.Groups, 2)
		forwarded := len(result.Output[0])
		for position, group := range observed.Page.Groups {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.Equal(t, observed.Page.VsState.Publication, group.Provenance)
			require.EqualValues(t, 1, group.Values[0].GetPackets())
			require.EqualValues(t, []int{len(admitted), forwarded}[position], group.Values[0].GetBytes())
		}
		// A session is keyed by source address and port, and every refused
		// frame comes from another source port than the admitted session, so
		// no session answers it before the refusal is reached.
		for _, tc := range []struct {
			name                string
			protocol            layers.IPProtocol
			source, destination string
			port                uint16
			moved               []string
		}{
			{"port outside every binding", layers.IPProtocolUDP, source, destination, 81, nil},
			{"destination outside every destination rule", layers.IPProtocolUDP, source, outsideDestination, 80, nil},
		} {
			result, err := dataplane.Round(0, 0, nativeFrame(t, ipv6, tc.protocol, tc.source, tc.destination, 23456, tc.port))
			require.NoError(t, err)
			require.Empty(t, result.Output, tc.name)
			require.Len(t, result.Drop, 1, tc.name)
			moved := nativeServiceCounts(t, instance, objectName)
			require.Equal(t, tc.moved, movedCounters(counts, moved), tc.name)
			counts = moved
		}
		unchanged := read(nil, 10)
		require.Len(t, unchanged.Batches[0].Records, 1)
		require.True(t, proto.Equal(page.Batches[0].Records[0], unchanged.Batches[0].Records[0]))
		syn := nativeFrame(t, ipv6, layers.IPProtocolTCP, source, destination, 54321, 80)
		result, err = dataplane.Round(1, 0, syn)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		combined, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: family.name})
		require.NoError(t, err)
		require.Len(t, combined.Page.Groups, 2)
		require.Equal(t, observed.Page.Groups[1].AccumulationId, combined.Page.Groups[1].AccumulationId)
		require.EqualValues(t, 2, combined.Page.Groups[1].Values[0].GetPackets())
		forwarded += len(result.Output[0])
		require.EqualValues(t, forwarded, combined.Page.Groups[1].Values[0].GetBytes())

		// The helper maps the file a second time. The real's counter
		// resolves in that mapping, and both flows keep passing and
		// counting through their pins once the ring no longer offers the
		// real.
		current, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: family.name})
		require.NoError(t, err)
		descriptor, _, _, err := pb.DecodeVirtualServiceExport(current.Page.Chunk)
		require.NoError(t, err)
		require.EqualValues(t, 1024, descriptor.GetMaxSessionSlots())
		weighted, err := client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{Name: family.name, ExpectedToken: current.Page.Accepted.Token, Targets: []*pb.SetWeight{{Real: page.Batches[0].Records[0].Real, Weight: new(uint32(0))}}})
		require.NoError(t, err)
		sent := map[string][2]uint64{}
		traffic := []string{"forwarded", "incoming", realCounter, realCounter + "/incoming"}
		for _, name := range traffic {
			sent[name] = nativeServiceAmounts(t, instance, objectName, name)
		}
		counts = nativeServiceCounts(t, instance, objectName)
		for _, frame := range [][]byte{admitted, syn} {
			result, err = dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
		}
		moved := nativeServiceCounts(t, instance, objectName)
		require.Equal(t, traffic, movedCounters(counts, moved))
		counts = moved
		for _, name := range traffic {
			amounts := nativeServiceAmounts(t, instance, objectName, name)
			length := len(admitted) + len(syn)
			if name == realCounter || name == "forwarded" {
				length = forwarded
			}
			require.Equal(t, [2]uint64{2, uint64(length)},
				[2]uint64{amounts[0] - sent[name][0], amounts[1] - sent[name][1]}, name)
		}

		first := read(nil, 1)
		require.Len(t, first.Batches[0].Records, 1)
		require.NotEmpty(t, first.End.NextCursor)
		previous := read(first.End.NextCursor, 1)
		require.Len(t, previous.Batches[0].Records, 1)
		descriptor.Metadata = new("updated")
		descriptor.SessionTimeouts = &pb.SessionTimeouts{
			Tcp:            new(uint32(9000)),
			TcpSyn:         new(uint32(0)),
			TcpEstablished: new(uint32(321)),
			TcpTimeWait:    new(uint32(765)),
		}
		replaced, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: descriptor, ExpectedToken: weighted.GetAccepted().GetToken()})
		require.NoError(t, err)
		second := read(first.End.NextCursor, 1)
		require.True(t, second.End.Complete)
		require.Len(t, second.Batches[0].Records, 1)
		require.EqualValues(t, 54321, second.Batches[0].Records[0].Key.GetClientPort())
		require.Equal(t, previous.Batches[0].Records[0].ExpiresAtMs, second.Batches[0].Records[0].ExpiresAtMs)
		require.Equal(t, counts, nativeServiceCounts(t, instance, objectName))
		grown, err := client.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{Name: family.name, ExpectedToken: replaced.GetAccepted().GetToken(), NewSlots: new(uint32(65))})
		require.NoError(t, err)
		require.NotEqual(t, replaced.GetAccepted().GetToken(), grown.GetAccepted().GetToken())
		_, err = client.ListSessions(ctx, &pb.ListSessionsRequest{Name: family.name, Cursor: first.End.NextCursor})
		require.Equal(t, codes.Aborted, status.Code(err))
		back := read(nil, 10)
		require.Len(t, back.Batches[0].Records, 2)
		require.Equal(t, pb.LayerRole_LAYER_ROLE_BACK, back.Batches[0].Records[0].LayerRole)
		require.Equal(t, first.Batches[0].Records[0].LayerId, back.Batches[0].Records[0].LayerId)
		result, err = dataplane.Round(0, 0, admitted)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)

		promoted := read(nil, 10)
		require.Len(t, promoted.Batches[0].Records, 3)
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, promoted.Batches[0].Records[0].LayerRole)
		require.True(t, proto.Equal(first.Batches[0].Records[0].Real, promoted.Batches[0].Records[0].Real))
		require.True(t, proto.Equal(back.Batches[0].Records[0], promoted.Batches[0].Records[1]))
		_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: family.name, ExpectedToken: grown.GetAccepted().GetToken()})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))

		_, err = client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{
			Name:          family.name,
			ExpectedToken: grown.GetAccepted().GetToken(),
			Targets:       []*pb.SetWeight{{Real: page.Batches[0].Records[0].Real, Weight: new(uint32(1))}},
		})
		require.NoError(t, err)
		// A separate flow keeps the earlier physical front and back copies out of the comparison.
		const clientPort = 45678
		deadline := func() uint64 {
			t.Helper()
			snapshot := read(nil, 10)
			require.True(t, snapshot.End.Complete)
			for _, record := range snapshot.Batches[0].Records {
				if record.Key.GetClientPort() == clientPort {
					require.Greater(t, record.ExpiresAtMs, snapshot.Batches[0].GetNowMs())
					return record.ExpiresAtMs
				}
			}
			return 0
		}
		sendTCP := func(flags layers.TCP, lifetime uint64) uint64 {
			t.Helper()
			frame := nativeFrame(t, ipv6, layers.IPProtocolTCP, source, destination, clientPort, 80)
			packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
			transport := packet.TransportLayer().(*layers.TCP)
			transport.SYN, transport.ACK, transport.FIN = flags.SYN, flags.ACK, flags.FIN
			require.NoError(t, transport.SetNetworkLayerForChecksum(packet.NetworkLayer()))
			buffer := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializePacket(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, packet))
			before, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			result, err := dataplane.Round(1, 0, buffer.Bytes())
			require.NoError(t, err)
			after, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			expires := deadline()
			if lifetime == 0 {
				require.Zero(t, expires)
			} else {
				require.GreaterOrEqual(t, expires, before+lifetime)
				require.LessOrEqual(t, expires, after+lifetime)
			}
			return expires
		}
		sendTCP(layers.TCP{ACK: true}, 321)
		closing := sendTCP(layers.TCP{FIN: true, ACK: true}, 765)
		require.Equal(t, closing, deadline())
		// A new SYN replaces even a live pin. Its explicit zero overrides the common lifetime.
		sendTCP(layers.TCP{SYN: true}, 0)
		expires := sendTCP(layers.TCP{ACK: true}, 321)
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		if expires > now {
			time.Sleep(time.Duration(expires-now) * time.Millisecond)
		}
		require.Zero(t, deadline())
		t.Logf("%s: SYN 0 replaced live FIN 765, established 321 expired without traffic", family.name)
	}
}

// Test_L3BModule_FlowIdentity verifies that only eligible, identical real
// incarnations retain a pin and a mixed VS separates TCP from UDP.
func Test_L3BModule_FlowIdentity(t *testing.T) {
	dataplane := nativeDataplane(t)
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 32<<20)
	require.NoError(t, err)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	table, err := objectshm.NewSessionTable(owner, "svc", 1, 64, 4)
	require.NoError(t, err)
	real := objectshm.RealServer{
		Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("192.0.2.1"),
		SourceNet: xnetip.MustParseNetwork("198.51.100.1/32"), Incarnation: [32]byte{1}, EligibleUntilMs: ^uint64(0),
	}
	config := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}}},
		Flags:             objectshm.PureL3, RingCapacity: 1,
	}
	publish := func() *objectshm.VirtualService {
		t.Helper()
		config.RealServers = []objectshm.RealServer{real}
		service, err := objectshm.NewVirtualService(owner, "svc", config, table)
		require.NoError(t, err)
		require.NoError(t, service.SetRealServerState(0, true))
		require.NoError(t, service.UpdateRing([]uint32{0}))
		require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, delivery))
		return service
	}
	service := publish()
	module, err := moduleshm.NewConfig(owner, "test", []moduleshm.DestinationFilterRule{{
		VirtualService: "svc", Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		ProtoRanges: filter.ProtoRanges{{From: 6 << 8, To: 6<<8 | 255}, {From: 17 << 8, To: 17<<8 | 255}},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module}, delivery))
	nativePipeline(t, dataplane)
	send := func(protocol layers.IPProtocol, port uint16, accepted bool) {
		t.Helper()
		frame := nativeFrame(t, false, protocol, "10.0.0.1", "192.0.2.100", port, port)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Equal(t, accepted, len(result.Output) == 1)
		require.Equal(t, !accepted, len(result.Drop) == 1)
	}
	send(layers.IPProtocolTCP, 80, true)
	require.NoError(t, service.UpdateRing(nil))
	send(layers.IPProtocolTCP, 81, true)
	send(layers.IPProtocolUDP, 80, false)
	require.NoError(t, service.UpdateRing([]uint32{0}))
	send(layers.IPProtocolUDP, 80, true)
	rows, _, _, err := service.ReadSessions(owner.Instance, 0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.ElementsMatch(t, []byte{6, 17}, []byte{rows[0].Transport, rows[1].Transport})
	for _, row := range rows {
		require.False(t, row.PortsPresent)
		require.Zero(t, row.SourcePort)
		require.Zero(t, row.VIPPort)
		require.Equal(t, "192.0.2.100", row.VIPAddress.String())
		require.False(t, row.RealPortPresent)
		require.Equal(t, real.Incarnation, row.RealIncarnation)
	}
	real.Port = new(uint16(0))
	service = publish()
	send(layers.IPProtocolTCP, 80, false)
	send(layers.IPProtocolUDP, 80, true)
	rows, _, _, err = service.ReadSessions(owner.Instance, 0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, row.Transport == 17, row.RealPortPresent)
	}
	real.Port = nil
	real.Incarnation[0]++
	publish()
	send(layers.IPProtocolTCP, 80, false)
	real.Incarnation[0]--
	real.EligibleUntilMs = 1
	publish()
	send(layers.IPProtocolTCP, 80, false)
	send(layers.IPProtocolUDP, 80, false)
	config.Flags = objectshm.UDPOps
	real.EligibleUntilMs = ^uint64(0)
	service = publish()
	send(layers.IPProtocolUDP, 0, true)
	send(layers.IPProtocolTCP, 0, true)
	require.NoError(t, service.UpdateRing(nil))
	send(layers.IPProtocolUDP, 0, false)
	send(layers.IPProtocolTCP, 0, true)
	send(layers.IPProtocolTCP, 80, false)
	rows, _, _, err = service.ReadSessions(owner.Instance, 0, 10)
	require.NoError(t, err)
	require.Len(t, rows, 3)
}

// Test_L3BModule_RestartRevokesPinnedTraffic verifies that takeover revokes
// traffic before the old configuration can be reclaimed.
func Test_L3BModule_RestartRevokesPinnedTraffic(t *testing.T) {
	dataplane := nativeDataplane(t)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	config := objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}}},
		RealServers:       []objectshm.RealServer{{EligibleUntilMs: ^uint64(0), Type: objectshm.IPv4, DestinationAddress: netip.MustParseAddr("192.0.2.1"), SourceNet: xnetip.MustParseNetwork("198.51.100.0/24")}},
		RingCapacity:      1,
	}
	rules := []moduleshm.DestinationFilterRule{{
		VirtualService: "svc",
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		ProtoRanges:    filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}},
	}}
	// publish builds the service over a table of the owner's own.
	publish := func(owner *agent.Agent) *objectshm.VirtualService {
		table, err := objectshm.NewSessionTable(owner, "svc", 1, 64, 0)
		require.NoError(t, err)
		service, err := objectshm.NewVirtualService(owner, "svc", config, table)
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, options...))
		return service
	}
	// superseded counts the attachments of the module's agent name that
	// still hold memory behind the latest one.
	superseded := func() int {
		for _, entry := range dataplane.Instance().Agents() {
			if entry.Name == "l3b" {
				return entry.Superseded
			}
		}
		return -1
	}

	predecessor, err := agent.Attach(dataplane.Instance(), "l3b", uint64(16*datasize.MB))
	require.NoError(t, err)
	service := publish(predecessor)
	require.NoError(t, service.SetRealServerState(0, true))
	require.NoError(t, service.UpdateRing([]uint32{0}))
	module, err := moduleshm.NewConfig(predecessor, "test", rules)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(predecessor.Instance, []*layout.CpModule{module}, options...))
	nativePipeline(t, dataplane)
	frame := nativeFrame(t, false, layers.IPProtocolUDP, "10.0.0.1", "192.0.2.100", 12345, 80)
	forwarded := func(dropped bool) {
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		if dropped {
			require.Len(t, result.Drop, 1)
			return
		}
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
	}
	forwarded(false)
	// The flow is pinned: it passes once the ring no longer offers the real.
	require.NoError(t, service.UpdateRing(nil))
	forwarded(false)

	successor, err := agent.Attach(dataplane.Instance(), "l3b", uint64(16*datasize.MB))
	require.NoError(t, err)
	require.Equal(t, 1, superseded())
	// The old pin cannot certify health for the new owner.
	forwarded(true)

	replacement := publish(successor)
	sessions, next, _, err := replacement.ReadSessions(successor.Instance, 0, 100)
	require.NoError(t, err)
	require.Empty(t, sessions)
	require.Zero(t, next)
	forwarded(true)
	require.NoError(t, replacement.SetRealServerState(0, true))
	require.NoError(t, replacement.UpdateRing([]uint32{0}))
	forwarded(false)
	sessions, next, _, err = replacement.ReadSessions(successor.Instance, 0, 100)
	require.NoError(t, err)
	require.Len(t, sessions, 1)
	require.Zero(t, next)

	// The predecessor's module configuration is published until the
	// successor's replaces it; only then is the predecessor reclaimed.
	require.Equal(t, 1, superseded())
	module, err = moduleshm.NewConfig(successor, "test", rules)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(successor.Instance, []*layout.CpModule{module}, options...))
	require.Equal(t, 0, superseded())
	forwarded(false)
}

// nativeServiceAmounts returns the packets and the bytes of one counter of a
// service, summed over the workers.
func nativeServiceAmounts(t *testing.T, instance *zone.Instance, name, counter string) [2]uint64 {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: name}, {Key: "kind", Value: "object"}})
	require.NoError(t, err)
	var amounts [2]uint64
	for _, group := range groups {
		for _, entry := range group.Counters {
			if entry.Name != counter {
				continue
			}
			for _, values := range entry.Values {
				amounts[0] += values[0]
				amounts[1] += values[1]
			}
		}
	}
	return amounts
}

func nativeServiceCounts(t *testing.T, instance *zone.Instance, name string) map[string]uint64 {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: name}, {Key: "kind", Value: "object"}})
	require.NoError(t, err)
	counts := map[string]uint64{}
	for _, group := range groups {
		for _, counter := range group.Counters {
			for _, values := range counter.Values {
				counts[counter.Name] += values[0]
			}
		}
	}
	return counts
}

// nativeFrame builds one client frame of the address family that carries a
// UDP or a TCP header and a small payload.
func nativeFrame(t *testing.T, ipv6 bool, protocol layers.IPProtocol, source, destination string, sourcePort, destinationPort uint16) []byte {
	t.Helper()
	ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4}
	var network gopacket.SerializableLayer
	if ipv6 {
		ethernet.EthernetType = layers.EthernetTypeIPv6
		network = &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: protocol, SrcIP: net.ParseIP(source), DstIP: net.ParseIP(destination)}
	} else {
		network = &layers.IPv4{Version: 4, TTL: 64, Protocol: protocol, SrcIP: net.ParseIP(source), DstIP: net.ParseIP(destination)}
	}
	var transport gopacket.SerializableLayer
	switch protocol {
	case layers.IPProtocolICMPv4:
		transport = &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0), Id: 41, Seq: 9}
	case layers.IPProtocolTCP:
		tcp := &layers.TCP{SrcPort: layers.TCPPort(sourcePort), DstPort: layers.TCPPort(destinationPort), Seq: 1, Window: 1024}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(network.(gopacket.NetworkLayer)))
		transport = tcp
	default:
		udp := &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}
		require.NoError(t, udp.SetNetworkLayerForChecksum(network.(gopacket.NetworkLayer)))
		transport = udp
	}
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, ethernet, network, transport, gopacket.Payload("native l3b")))
	return buffer.Bytes()
}

// movedCounters returns, sorted, the counters whose values differ between two reads.
func movedCounters(before, after map[string]uint64) []string {
	var moved []string
	for name, value := range after {
		if value != before[name] {
			moved = append(moved, name)
		}
	}
	slices.Sort(moved)
	return moved
}
