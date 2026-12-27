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
	"unsafe"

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
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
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
		Modules: []string{"l3b", "forward", "unrdup"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	}
}

// nativePipeline publishes, through an agent of its own, the chain the "test"
// module configuration is reached through: L3B, then a forward sink to the
// "port0" device. The module configuration is published first.
func nativePipeline(t *testing.T, dataplane *nativetest.Dataplane, before ...cpconfig.ChainModuleConfig) {
	t.Helper()
	owner, err := agent.Attach(dataplane.Instance(), "topology", uint64(16*datasize.MB))
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, Dst6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, options...))
	modules := append(before, cpconfig.ChainModuleConfig{Type: "l3b", Name: "test"}, cpconfig.ChainModuleConfig{Type: "forward", Name: "sink"})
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
	type endpoint struct{ name, client, vip, real, source, outside string }
	families := []endpoint{
		{"svc4", "10.0.0.1", "192.0.2.100", "192.0.2.1", "198.51.100.1", "198.51.100.200"},
		{"svc6", "2001:db8::1", "2001:db8:ffff::1", "2001:db8:2::1", "2001:db8:3::1", "2001:db8:1::1"},
	}
	joining := families[0]
	joining.name = "https"
	config.Policy.SessionDefaultSlots = new(uint32(60))
	config.Policy.MaxSessionSlots = new(uint32(1024))
	beforeSwitch := make(chan func(), 1)
	options := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		select {
		case observe := <-beforeSwitch:
			observe()
		default:
		}
	}))
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(options))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	require.NotSame(t, originalInstance.Dp, module.NativeAgent().Instance.Dp)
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
	create := &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")}
	_, err = client.CreateService(ctx, create)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	create.PolicyRef = &pb.PolicyRef{Source: "test", Key: "allow"}
	parent, err := client.CreateService(ctx, create)
	require.NoError(t, err)
	t.Log("missing policyRef: InvalidArgument; corrected CreateService accepted with the same permit")
	parentRef := &pb.ObjectRef{Name: create.Name, Incarnation: parent.Accepted.Incarnation}
	bindings := &pb.BindingList{}
	addVS := func(tc endpoint, port uint32) {
		t.Helper()
		service := &pb.VirtualService{Name: tc.name, Parent: parentRef,
			Key: &pb.VsKey{Vip: netip.MustParseAddr(tc.vip).AsSlice(), Port: &port}, Scheduler: pb.Scheduler_SCHEDULER_WRR.Enum(),
			Reals: &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: netip.MustParseAddr(tc.real).AsSlice()}, InitialWeight: new(uint32(1))}}}}
		if netip.MustParseAddr(tc.source).Is4() {
			service.SourceBaseIpv4 = netip.MustParseAddr(tc.source).AsSlice()
		} else {
			service.SourceBaseIpv6 = netip.MustParseAddr(tc.source).AsSlice()
		}
		assignReals(service)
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
		publishReals(t, client, ref, 1)
	}
	for _, tc := range families {
		addVS(tc, 80)
	}
	cfg := &pb.ModuleConfig{Name: "test", Services: checkedService(t, client, parentRef, bindings.Members...)}
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: cfg, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test")})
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
	legacy, err := proto.Marshal(bindings)
	require.NoError(t, err)
	obsolete := proto.CloneOf(cfg)
	obsolete.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 18, protowire.BytesType), legacy))
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: obsolete, ExpectedToken: firstStatus.Page.AcceptedToken})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	t.Log("legacy field 18 mixed with valid Service bindings: InvalidArgument")
	cfg.Metadata = new("changed")
	updated, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config:        cfg,
		ExpectedToken: firstStatus.Page.AcceptedToken,
	})
	require.NoError(t, err)
	_, err = client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test", Cursor: firstStatus.Page.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	t.Log("module continuation survived topology publication and expired on accepted change")

	probe := func(port uint16, forwarded bool) {
		t.Helper()
		frame := nativeFrame(t, false, layers.IPProtocolUDP, joining.client, joining.vip, 12345, port)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		if forwarded {
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
		} else {
			require.Len(t, result.Drop, 1)
			require.Empty(t, result.Output)
		}
	}
	probe(80, false)
	t.Log("healthy confirmed VS :80 dropped traffic before the matching policy")
	policyRequest := &pb.ApplyServicePolicyRequest{
		Service: parentRef, ExpectedToken: parent.Accepted.Token,
		Policy: &pb.PolicyBinding{PolicyRef: create.PolicyRef, Revision: "1", Rules: []*aclpb.Rule{
			{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}},
		}},
	}
	applied, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	policyRequest.ExpectedPolicyToken = applied.PolicyToken
	serviceState := func() *pb.SnapshotPage {
		t.Helper()
		r, err := client.GetService(ctx, &pb.GetServiceRequest{Name: create.Name})
		require.NoError(t, err)
		return r.Page
	}
	good := serviceState()
	for _, kind := range []aclpb.ActionKind{aclpb.ActionKind_ACTION_KIND_LOG, aclpb.ActionKind_ACTION_KIND_CHECK_STATE, aclpb.ActionKind_ACTION_KIND_CREATE_STATE} {
		request := proto.CloneOf(policyRequest)
		request.Policy.Revision = "unsupported"
		request.Policy.Rules[0].Actions[0].Kind = kind
		_, err := client.ApplyServicePolicy(ctx, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err), kind)
		require.True(t, proto.Equal(good, serviceState()))
	}
	t.Log("LOG, CHECK_STATE and CREATE_STATE rejected; accepted policy unchanged")
	vlan := &aclpb.Rule{Kind: aclpb.RuleKind_RULE_KIND_L2}
	vlan.ProtoReflect().SetUnknown([]byte{0x22, 4, 8, 1, 16, 1})
	for _, rule := range []*aclpb.Rule{
		vlan,
		{Kind: aclpb.RuleKind_RULE_KIND_L4, SrcPortRanges: []*filterpb.PortRange{{From: 80, To: 80}}},
		{Kind: aclpb.RuleKind_RULE_KIND_L4, DstPortRanges: []*filterpb.PortRange{{From: 80, To: 80}}},
		{Kind: aclpb.RuleKind_RULE_KIND_L4, ProtoRanges: []*filterpb.ProtoRange{{From: 17 << 8, To: 17<<8 | 255}}},
		{Kind: aclpb.RuleKind_RULE_KIND_L4, Fragment: &filterpb.Fragment{Kind: filterpb.FragmentKind_Frag}},
	} {
		request := proto.CloneOf(policyRequest)
		request.Policy.Revision = "ignored"
		rule.Actions = []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}
		request.Policy.Rules = []*aclpb.Rule{rule}
		_, err := client.ApplyServicePolicy(ctx, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.True(t, proto.Equal(good, serviceState()))
	}
	unknown := proto.CloneOf(policyRequest.Policy)
	unknown.Revision = "nested"
	unknown.Rules[0].Fragment = &filterpb.Fragment{Kind: filterpb.FragmentKind_Any}
	unknown.Rules[0].Fragment.ProtoReflect().SetUnknown([]byte{0x78, 1})
	reserved := proto.CloneOf(policyRequest.Policy)
	reserved.Revision = "missing:1"
	for _, invalid := range []*pb.PolicyBinding{nil, {PolicyRef: create.PolicyRef, Revision: "empty"}, unknown, reserved} {
		request := proto.CloneOf(policyRequest)
		request.Policy = invalid
		_, err = client.ApplyServicePolicy(ctx, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.True(t, proto.Equal(good, serviceState()))
	}
	t.Log("missing Policy and empty rules at a fresh revision: InvalidArgument; accepted Service and policy unchanged")
	addVS(joining, 443)
	probe(443, false)
	cfg.Services = checkedService(t, client, parentRef, bindings.Members...)
	pending, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: cfg, ExpectedToken: updated.Accepted.Token})
	require.NoError(t, err)
	probe(443, false)
	admission, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: cfg.Name})
	require.NoError(t, err)
	admitAt, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
		Config: cfg, ExpectedToken: pending.Accepted.Token, ExpectedPublication: admission.Page.TargetPublication, AdmitBeforeMs: new(admitAt + 10000),
	})
	require.NoError(t, err)
	probe(443, true)
	t.Log("healthy joining VS :443 dropped under allow policy until explicit confirmation, then forwarded")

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
		require.Len(t, page.Records, 1)
		require.EqualValues(t, 12345, page.Records[0].Key.GetClientPort())
		require.Equal(t, netip.MustParseAddr(family.real).AsSlice(), page.Records[0].Real.Key.DestinationAddress)
		require.GreaterOrEqual(t, page.Records[0].ExpiresAtMs, started+60000)
		require.LessOrEqual(t, page.Records[0].ExpiresAtMs, page.NowMs+60000)
		counts := nativeServiceCounts(t, instance, objectName)
		require.EqualValues(t, 1, counts["incoming"])
		realCounter := fmt.Sprintf("real/%x", page.Records[0].Real.Incarnation)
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
		require.Len(t, unchanged.Records, 1)
		require.True(t, proto.Equal(page.Records[0], unchanged.Records[0]))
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
		publishReals(t, client, &pb.ObjectRef{Name: family.name, Incarnation: current.Page.Accepted.Incarnation}, 0)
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
		require.Len(t, first.Records, 1)
		require.NotEmpty(t, first.NextCursor)
		previous := read(first.NextCursor, 1)
		require.Len(t, previous.Records, 1)
		descriptor.Metadata = new("updated")
		descriptor.SessionTimeouts = &pb.SessionTimeouts{
			Tcp:            new(uint32(9000)),
			TcpSyn:         new(uint32(0)),
			TcpEstablished: new(uint32(321)),
			TcpTimeWait:    new(uint32(765)),
		}
		replaced, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: descriptor, ExpectedToken: current.Page.Accepted.Token})
		require.NoError(t, err)
		second := read(first.NextCursor, 1)
		require.True(t, second.Complete)
		require.Len(t, second.Records, 1)
		require.EqualValues(t, 54321, second.Records[0].Key.GetClientPort())
		require.Equal(t, previous.Records[0].ExpiresAtMs, second.Records[0].ExpiresAtMs)
		require.Equal(t, counts, nativeServiceCounts(t, instance, objectName))
		grown, err := client.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{Name: family.name, ExpectedToken: replaced.GetAccepted().GetToken(), NewSlots: new(uint32(65))})
		require.NoError(t, err)
		require.NotEqual(t, replaced.GetAccepted().GetToken(), grown.GetAccepted().GetToken())
		_, err = client.ListSessions(ctx, &pb.ListSessionsRequest{Name: family.name, Cursor: first.NextCursor})
		require.Equal(t, codes.Aborted, status.Code(err))
		back := read(nil, 10)
		require.Len(t, back.Records, 2)
		require.Equal(t, pb.LayerRole_LAYER_ROLE_BACK, back.Records[0].LayerRole)
		require.Equal(t, first.Records[0].LayerId, back.Records[0].LayerId)
		result, err = dataplane.Round(0, 0, admitted)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)

		promoted := read(nil, 10)
		require.Len(t, promoted.Records, 3)
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, promoted.Records[0].LayerRole)
		require.True(t, proto.Equal(first.Records[0].Real, promoted.Records[0].Real))
		require.True(t, proto.Equal(back.Records[0], promoted.Records[1]))
		_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: family.name, ExpectedToken: grown.GetAccepted().GetToken()})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))

		publishReals(t, client, &pb.ObjectRef{Name: family.name, Incarnation: grown.Accepted.Incarnation}, 1)
		// A separate flow keeps the earlier physical front and back copies out of the comparison.
		const clientPort = 45678
		deadline := func() uint64 {
			t.Helper()
			snapshot := read(nil, 10)
			require.True(t, snapshot.Complete)
			for _, record := range snapshot.Records {
				if record.Key.GetClientPort() == clientPort {
					require.Greater(t, record.ExpiresAtMs, snapshot.NowMs)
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
	// Both UDP pins survive the shared policy switch. The destination is 80, not 12345.
	any4 := []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}}
	any6 := []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{}, Mask: &commonpb.IPv6Address{}}}
	ports := []*filterpb.PortRange{{From: 12345, To: 12345}}
	allPorts := []*filterpb.PortRange{{To: 65535}}
	rule := &aclpb.Rule{
		Kind:     aclpb.RuleKind_RULE_KIND_L4,
		Sources4: any4, Destinations4: any4, Sources6: any6, Destinations6: any6,
		Transports: []*aclpb.Transport{{Protocol: &aclpb.Transport_Udp{Udp: &aclpb.Udp{}}}}, SrcPortRanges: ports, DstPortRanges: allPorts,
		Counter: "blocked", Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}, {Kind: aclpb.ActionKind_ACTION_KIND_DENY}},
	}
	moduleBefore, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.NoError(t, err)
	policyRequest.Policy.Revision = "2"
	pass := &aclpb.Rule{
		Kind:     aclpb.RuleKind_RULE_KIND_L3,
		Sources4: any4, Destinations4: any4, Sources6: any6, Destinations6: any6,
		ProtoRanges: []*filterpb.ProtoRange{{To: 255}},
		Actions:     policyRequest.Policy.Rules[0].Actions,
	}
	synOnly := proto.CloneOf(rule)
	synOnly.SrcPortRanges = allPorts
	synOnly.Transports = []*aclpb.Transport{{Protocol: &aclpb.Transport_Tcp{Tcp: &aclpb.Tcp{Syn: new(true), Ack: new(false)}}}}
	synOnly.Actions = []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}
	synOnly.Counter = ""
	rule.Sources4 = []*commonpb.IPv4Network{commonpb.NewIPv4NetworkFrom4(xnetip.MustParseNetwork4("10.0.0.0/24"))}
	rule.Sources6 = []*commonpb.IPv6Network{commonpb.NewIPv6NetworkFrom6(xnetip.MustParseNetwork6("2001:db8::/64"))}
	policyRequest.Policy.Rules = []*aclpb.Rule{rule, synOnly, pass}
	deny, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	published, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "parent"})
	require.NoError(t, err)
	require.NotEmpty(t, published.Page.TargetPublication)
	_, err = client.ApplyServicePolicy(ctx, policyRequest)
	require.Equal(t, codes.Aborted, status.Code(err))
	policyRequest.ExpectedPolicyToken = deny.PolicyToken
	pass.Fragment = &filterpb.Fragment{Kind: filterpb.FragmentKind_Any}
	same, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	require.Equal(t, deny.PolicyToken, same.PolicyToken)
	for idx, family := range families {
		for _, ack := range []bool{false, true} {
			frame := nativeFrame(t, idx != 0, layers.IPProtocolTCP, family.client, family.vip, 45679, 80)
			packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
			tcp := packet.TransportLayer().(*layers.TCP)
			tcp.SYN, tcp.ACK = true, ack
			require.NoError(t, tcp.SetNetworkLayerForChecksum(packet.NetworkLayer()))
			buffer := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializePacket(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, packet))
			result, err := dataplane.Round(1, 0, buffer.Bytes())
			require.NoError(t, err)
			require.Equal(t, ack, len(result.Output) == 1)
			require.Equal(t, !ack, len(result.Drop) == 1)
		}
		frame := nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, 12345, 80)
		key := &pb.SessionKey{
			Protocol:   pb.Transport_TRANSPORT_UDP,
			Client:     netip.MustParseAddr(family.client).AsSlice(),
			Vip:        netip.MustParseAddr(family.vip).AsSlice(),
			ClientPort: new(uint32(12345)),
			VipPort:    new(uint32(80)),
		}
		frontUDP := func() *pb.SessionRecord {
			t.Helper()
			sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: family.name, Limit: 10})
			require.NoError(t, err)
			require.True(t, sessions.Page.Complete)
			var pin *pb.SessionRecord
			for _, record := range sessions.Page.Records {
				if record.LayerRole == pb.LayerRole_LAYER_ROLE_FRONT && proto.Equal(record.Key, key) {
					require.Nil(t, pin, "duplicate FRONT pin for %v", key)
					pin = record
				}
			}
			require.NotNil(t, pin, "missing FRONT pin for %v", key)
			return pin
		}
		before := frontUDP()
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Len(t, result.Drop, 1)
		require.Empty(t, result.Output)
		require.True(t, proto.Equal(before, frontUDP()), "ACL drop changed FRONT pin for %v", key)
		outside := nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.outside, family.vip, 12345, 80)
		result, err = dataplane.Round(0, 0, outside)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		packet := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		require.Equal(t, family.real, packet.NetworkLayer().NetworkFlow().Dst().String())
	}
	observed, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "parent"})
	require.NoError(t, err)
	require.Equal(t, published.Page.TargetPublication, observed.Page.TargetPublication)
	t.Log("stale policy token aborted; normalized replay retained policy token and publication")
	require.NotEmpty(t, observed.Page.Groups)
	counter := observed.Page.Groups[0]
	require.Equal(t, deny.PolicyToken, counter.AccumulationId)
	require.Equal(t, "blocked", counter.Values[0].Metric)
	require.EqualValues(t, len(families), counter.Values[0].GetPackets())
	require.Positive(t, counter.Values[0].GetBytes())
	good = serviceState()
	rule.SrcPortRanges, rule.DstPortRanges = allPorts, ports
	_, err = client.ApplyServicePolicy(ctx, policyRequest)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.True(t, proto.Equal(good, serviceState()))
	probe(80, false)
	t.Log("immutable revision conflict: InvalidArgument; previous deny still enforced")
	policyRequest.Policy.Revision = "3"
	replaced, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	for idx, family := range families {
		result, err := dataplane.Round(0, 0, nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, 12345, 80))
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
	}
	// Even a worker still running the previous generation must enforce protective denial.
	frame := nativeFrame(t, false, layers.IPProtocolUDP, joining.client, joining.vip, 12345, 80)
	dropped := make(chan bool, 1)
	beforeSwitch <- func() {
		result, err := dataplane.Round(0, 0, frame)
		dropped <- err == nil && len(result.Drop) == 1 && len(result.Output) == 0
	}
	protect := proto.CloneOf(policyRequest)
	protect.ExpectedPolicyToken = replaced.PolicyToken
	protect.Policy = &pb.PolicyBinding{PolicyRef: create.PolicyRef, Revision: "missing:1", DenyAll: new(true)}
	blocked, err := client.ApplyServicePolicy(ctx, protect)
	require.NoError(t, err)
	require.Len(t, dropped, 1)
	require.True(t, <-dropped)

	policyRequest.ExpectedPolicyToken = blocked.PolicyToken
	policyRequest.Policy.Revision = "l2-first"
	policyRequest.Policy.Rules = []*aclpb.Rule{
		{Kind: aclpb.RuleKind_RULE_KIND_L2, Counter: "first", Actions: rule.Actions},
		pass,
	}
	firstMatch, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	for idx, family := range families {
		result, err := dataplane.Round(0, 0, nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, 12345, 80))
		require.NoError(t, err)
		require.Len(t, result.Drop, 1)
		require.Empty(t, result.Output)
	}
	firstPolicyStatus, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "parent"})
	require.NoError(t, err)
	require.NotEmpty(t, firstPolicyStatus.Page.Groups)
	firstCounter := firstPolicyStatus.Page.Groups[0]
	require.Equal(t, firstMatch.PolicyToken, firstCounter.AccumulationId)
	require.Equal(t, "first", firstCounter.Values[0].Metric)
	require.EqualValues(t, len(families), firstCounter.Values[0].GetPackets())
	require.Positive(t, firstCounter.Values[0].GetBytes())
	policyRequest.ExpectedPolicyToken = firstMatch.PolicyToken
	policyRequest.Policy = &pb.PolicyBinding{PolicyRef: create.PolicyRef, Revision: "empty", DenyAll: new(true)}
	explicit, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	require.NotEqual(t, replaced.PolicyToken, explicit.PolicyToken)
	reasons := func() map[string]uint64 {
		t.Helper()
		reply, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		counts := map[string]uint64{}
		for _, group := range reply.Page.Groups {
			if string(group.SemanticId) == "module:reasons" {
				for _, value := range group.Values {
					counts[value.Metric] = value.GetPackets()
				}
			}
		}
		require.Contains(t, counts, "policy_denied")
		require.Contains(t, counts, "acquisition")
		return counts
	}
	beforeDeny := reasons()
	probe(80, false)
	afterDeny := reasons()
	require.Equal(t, beforeDeny["acquisition"], afterDeny["acquisition"])
	require.EqualValues(t, 1, afterDeny["policy_denied"]-beforeDeny["policy_denied"])
	moduleAfter, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.NoError(t, err)
	require.True(t, proto.Equal(moduleBefore, moduleAfter))
	t.Log("explicit deny_all at the previously rejected empty revision accepted and enforced on a live pin")

	rule.Sources4, rule.Sources6 = any4, any6
	rule.DstPortRanges = []*filterpb.PortRange{{From: 80, To: 80}}
	rule.Counter = "wildcard"
	rule.Actions[1].Kind = aclpb.ActionKind_ACTION_KIND_PASS
	policyRequest.ExpectedPolicyToken = explicit.PolicyToken
	policyRequest.Policy = &pb.PolicyBinding{PolicyRef: create.PolicyRef, Rules: []*aclpb.Rule{rule}}
	restricted := proto.CloneOf(rule)
	restricted.SrcPortRanges = ports
	policyRequest.Policy.Revision = "restricted-pass"
	policyRequest.Policy.Rules = []*aclpb.Rule{restricted}
	bound, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	policyRequest.ExpectedPolicyToken = bound.PolicyToken
	for idx, family := range families {
		for _, src := range []uint16{12345, 23456} {
			frame := nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, src, 80)
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			if src == 12345 {
				require.Len(t, result.Output, 1)
				require.Empty(t, result.Drop)
			} else {
				require.Len(t, result.Drop, 1)
				require.Empty(t, result.Output)
			}
		}
	}
	policyRequest.Policy.Rules = []*aclpb.Rule{rule}
	for _, revision := range []string{"count-pass", "count-only"} {
		policyRequest.Policy.Revision = revision
		if revision == "count-only" {
			rule.Actions = rule.Actions[:1]
		}
		bound, err := client.ApplyServicePolicy(ctx, policyRequest)
		require.NoError(t, err)
		policyRequest.ExpectedPolicyToken = bound.PolicyToken
		var bytesSeen int
		for idx, family := range families {
			for _, src := range []uint16{23456, 54321} {
				frame := nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, src, 80)
				bytesSeen += len(frame)
				result, err := dataplane.Round(0, 0, frame)
				require.NoError(t, err)
				if revision == "count-only" {
					require.Len(t, result.Drop, 1)
					require.Empty(t, result.Output)
				} else {
					require.Empty(t, result.Drop)
					require.Len(t, result.Output, 1)
				}
			}
		}
		status, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "parent"})
		require.NoError(t, err)
		require.NotEmpty(t, status.Page.Groups)
		group := status.Page.Groups[0]
		require.Equal(t, bound.PolicyToken, group.AccumulationId)
		require.NotEmpty(t, group.Values)
		require.Equal(t, "wildcard", group.Values[0].Metric)
		require.EqualValues(t, 2*len(families), group.Values[0].GetPackets())
		require.EqualValues(t, bytesSeen, group.Values[0].GetBytes())
		t.Logf("%s: IPv4/IPv6 UDP 23456 and 54321 -> :80, no source constraint, %d packets, %d bytes", revision, group.Values[0].GetPackets(), bytesSeen)
	}

	specific := proto.CloneOf(rule)
	specific.Counter = "specific"
	specific.SrcPortRanges = ports
	policyRequest.Policy.Revision = "paged"
	policyRequest.Policy.Rules = []*aclpb.Rule{specific, rule}
	paged, err := client.ApplyServicePolicy(ctx, policyRequest)
	require.NoError(t, err)
	var lengths []int
	for idx, family := range families {
		frame := nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, []uint16{12345, 23456}[idx], 80)
		lengths = append(lengths, len(frame))
		for range idx + 1 {
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Len(t, result.Drop, 1)
		}
	}
	request := &pb.GetServiceStatusRequest{Name: "parent", Limit: 1}
	for idx, metric := range []string{"specific", "wildcard"} {
		page, err := client.GetServiceStatus(ctx, request)
		require.NoError(t, err)
		require.Len(t, page.Page.Groups, 1)
		group := page.Page.Groups[0]
		require.Equal(t, paged.PolicyToken, group.AccumulationId)
		require.Equal(t, []byte("acl:"+metric), group.SemanticId)
		require.Len(t, group.Values, 1)
		require.Equal(t, metric, group.Values[0].Metric)
		require.EqualValues(t, idx+1, group.Values[0].GetPackets())
		require.EqualValues(t, (idx+1)*lengths[idx], group.Values[0].GetBytes())
		if idx == 0 {
			request.Cursor = page.Page.End.NextCursor
			require.NotEmpty(t, request.Cursor)
		}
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
		allowNativePackets(t, owner, service)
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

// Test_L3BModule_ReplacePinnedTraffic checks that replacing the service starts with an empty session table.
func Test_L3BModule_ReplacePinnedTraffic(t *testing.T) {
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
		allowNativePackets(t, owner, service)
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
	// Attaching alone does not replace the published service.
	forwarded(false)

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

func allowNativePackets(t *testing.T, owner *agent.Agent, service *objectshm.VirtualService) {
	t.Helper()
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object()))
	require.NoError(t, objectshm.BuildPolicy(owner, record, "policy", []aclshm.ACLRule{{Kind: aclshm.RuleKindL2, Actions: []aclshm.ACLAction{{Kind: aclshm.ActionAllow}}}}))
	record.PolicyRoot.Set(record)
	record.CurrentPolicy.Store(record)
}

// checkedService checks the live membership and binds its revision.
func checkedService(t *testing.T, backend any, parent *pb.ObjectRef, refs ...*pb.ObjectRef) *pb.ServiceList {
	t.Helper()
	links := &pb.ServiceList{}
	if len(refs) == 0 {
		return links
	}
	req := &pb.ListVirtualServicesRequest{Parent: parent}
	var members []*pb.ObjectRef
	var revision []byte
	for {
		var r *pb.ListVirtualServicesResponse
		var err error
		switch c := backend.(type) {
		case pb.L3BServiceClient:
			r, err = c.ListVirtualServices(t.Context(), req)
		case *l3b.ModulePublisher:
			r, err = c.ListVirtualServices(t.Context(), req)
		default:
			t.Fatalf("unexpected backend %T", c)
		}
		require.NoError(t, err)
		if revision != nil {
			require.Equal(t, revision, r.Page.MembershipRevision)
		}
		revision = r.Page.MembershipRevision
		for _, row := range r.Page.Members {
			if !row.Retiring {
				members = append(members, row.Ref)
			}
		}
		if r.Page.Complete {
			break
		}
		req.Cursor = r.Page.NextCursor
		require.NotEmpty(t, req.Cursor)
	}
	require.Len(t, members, len(refs))
	for _, ref := range refs {
		require.True(t, slices.ContainsFunc(members, func(got *pb.ObjectRef) bool { return proto.Equal(got, ref) }))
	}
	links = &pb.ServiceList{Members: []*pb.ServiceBinding{{Service: parent, MembershipRevision: revision}}}
	return links
}
