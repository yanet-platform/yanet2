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
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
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
		CPMemory: uint64(128 * datasize.MB), Devices: []string{"port0"},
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
	var refuseGrowth bool
	var beforeInstall func() error
	check := cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if beforeInstall != nil {
			return beforeInstall()
		}
		if refuseGrowth {
			return zone.ErrNotReady
		}
		return nil
	})
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(options, check))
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
	client := pb.NewL3bServiceClient(connection)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	create := &pb.CreateServiceRequestT{Name: "parent", Permit: permit(pb.KindService, "parent")}
	_, err = pb.Call(ctx, client.CreateService, create)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	create.PolicyRef = &pb.PolicyRefT{Source: "test", Key: "allow"}
	parent, err := pb.Call(ctx, client.CreateService, create)
	require.NoError(t, err)
	t.Log("missing policyRef: InvalidArgument; corrected CreateService accepted with the same permit")
	parentRef := &pb.ObjectRefT{Name: create.Name, Incarnation: parent.Accepted.Incarnation}
	bindings := &pb.BindingListT{}
	addVS := func(tc endpoint, port uint32) {
		t.Helper()
		service := &pb.VirtualServiceT{Name: tc.name, Parent: parentRef,
			Key: &pb.VsKeyT{Vip: netip.MustParseAddr(tc.vip).AsSlice(), Port: &port}, Scheduler: new(pb.SchedulerWrr),
			Reals: &pb.RealListT{Members: []*pb.RealT{{Key: &pb.RealKeyT{DestinationAddress: netip.MustParseAddr(tc.real).AsSlice()}, InitialWeight: new(uint32(1))}}}}
		if tc.name == joining.name {
			service.Scheduler = new(pb.SchedulerWlc)
		}
		if netip.MustParseAddr(tc.source).Is4() {
			service.SourceBaseIpv4 = netip.MustParseAddr(tc.source).AsSlice()
		} else {
			service.SourceBaseIpv6 = netip.MustParseAddr(tc.source).AsSlice()
		}
		assignReals(service)
		created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: service, Permit: permit(pb.KindVirtualService, tc.name)})
		require.NoError(t, err)
		ref := &pb.ObjectRefT{Name: tc.name, Incarnation: created.Accepted.Incarnation}
		bindings.Members = append(bindings.Members, ref)
		state, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: tc.name})
		require.NoError(t, err)
		require.EqualValues(t, 64, state.Page.VsState.FrontSlots)
		real := state.Page.Reals[0].Real
		_, err = pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{Name: tc.name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetStateT{{Real: real, Enabled: new(true)}}})
		require.NoError(t, err)
		publishReals(t, client, ref, 1)
	}
	for _, tc := range families {
		addVS(tc, 80)
	}
	cfg := &pb.ModuleConfigT{Name: "test", Services: checkedService(t, client, parentRef, bindings.Members...)}
	_, err = pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{Config: cfg, Permit: permit(pb.KindModuleConfig, "test")})
	require.NoError(t, err)
	firstStatus, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "test", Limit: 1})
	require.NoError(t, err)
	require.Equal(t, pb.AdoptionNotApplicable, firstStatus.Page.Adoption)
	require.NotEmpty(t, firstStatus.Page.End.NextCursor)
	require.Len(t, firstStatus.Page.Groups, 3)
	nativePipeline(t, dataplane)
	lastStatus, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "test", Limit: 2, Cursor: firstStatus.Page.End.NextCursor})
	require.NoError(t, err)
	require.True(t, lastStatus.Page.End.Complete)
	require.Equal(t, pb.AdoptionAdopted, lastStatus.Page.Adoption)
	require.Len(t, lastStatus.Page.Workers, 1)
	attached, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "test", Limit: 1})
	require.NoError(t, err)
	require.Len(t, attached.Page.Workers, 1)
	require.NotEqual(t, attached.Page.Workers[0].WorkerId, lastStatus.Page.Workers[0].WorkerId)
	require.Equal(t, attached.Page.Cohort, lastStatus.Page.Cohort)
	require.Equal(t, firstStatus.Page.AcceptedToken, lastStatus.Page.AcceptedToken)
	require.NotEqual(t, firstStatus.Page.TargetPublication, lastStatus.Page.TargetPublication)
	require.Len(t, lastStatus.Page.Groups, 1)
	require.NotEqual(t, firstStatus.Page.Groups[2].SemanticId, lastStatus.Page.Groups[0].SemanticId)
	require.Equal(t, lastStatus.Page.TargetPublication, lastStatus.Page.Groups[0].Provenance)
	b := flatbuffers.NewBuilder(0)
	legacy := bindings.Pack(b)
	services := cfg.Services.Pack(b)
	configName := b.CreateString(cfg.Name)
	tokenOffset := b.CreateByteVector(firstStatus.Page.AcceptedToken)
	b.StartObject(18)
	b.PrependUOffsetTSlot(17, legacy, 0)
	pb.ModuleConfigAddName(b, configName)
	pb.ModuleConfigAddServices(b, services)
	obsolete := b.EndObject()
	pb.UpdateModuleConfigRequestStart(b)
	pb.UpdateModuleConfigRequestAddConfig(b, obsolete)
	pb.UpdateModuleConfigRequestAddExpectedToken(b, tokenOffset)
	b.Finish(pb.UpdateModuleConfigRequestEnd(b))
	_, err = client.UpdateModuleConfig(ctx, xgrpc.TakeFlatBuffer[pb.UpdateModuleConfigRequest](b))
	require.Equal(t, codes.Internal, status.Code(err))
	t.Log("legacy field 18 mixed with valid Service bindings: rejected by verifier")
	cfg.Metadata = "changed"
	updated, err := pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{
		Config:        cfg,
		ExpectedToken: firstStatus.Page.AcceptedToken,
	})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "test", Cursor: firstStatus.Page.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	t.Log("module continuation survived topology publication and expired on accepted change")

	probe := func(t *testing.T, port uint16, forwarded bool) {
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
	probe(t, 80, false)
	t.Log("healthy confirmed VS :80 dropped traffic before the matching policy")
	policyRequest := &pb.ApplyServicePolicyRequestT{
		Service: parentRef, ExpectedToken: parent.Accepted.Token,
		Policy: &pb.PolicyBindingT{PolicyRef: create.PolicyRef, Revision: "1", Rules: []*aclfb.RuleT{
			{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}},
		}},
	}
	applied, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.NoError(t, err)
	policyRequest.ExpectedPolicyToken = applied.PolicyToken
	serviceState := func() *pb.SnapshotPageT {
		t.Helper()
		r, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: create.Name})
		require.NoError(t, err)
		return r.Page
	}
	good := serviceState()
	for _, kind := range []aclfb.ActionKind{aclfb.ActionKindLog, aclfb.ActionKindCheckState, aclfb.ActionKindCreateState} {
		request := pb.Clone(policyRequest, pb.GetRootAsApplyServicePolicyRequest)
		request.Policy.Revision = "unsupported"
		request.Policy.Rules[0].Actions[0].Kind = kind
		_, err := pb.Call(ctx, client.ApplyServicePolicy, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err), kind)
		require.True(t, pb.Equal(good, serviceState()))
	}
	t.Log("LOG, CHECK_STATE and CREATE_STATE rejected; accepted policy unchanged")
	for _, slot := range []int{14, 15} {
		b := flatbuffers.NewBuilder(0)
		ref := policyRequest.Policy.PolicyRef.Pack(b)
		rev := b.CreateString("nested")
		parent := policyRequest.Service.Pack(b)
		expected := b.CreateByteVector(policyRequest.ExpectedToken)
		expectedPolicy := b.CreateByteVector(policyRequest.ExpectedPolicyToken)
		aclfb.RuleStartActionsVector(b, 1)
		aclfb.CreateAction(b, aclfb.ActionKindPass)
		actions := b.EndVector(1)
		b.StartObject(slot + 1)
		b.PrependUint32Slot(slot, 1, 0)
		aclfb.RuleAddActions(b, actions)
		aclfb.RuleAddKind(b, aclfb.RuleKindL2)
		unknown := b.EndObject()
		pb.PolicyBindingStartRulesVector(b, 1)
		b.PrependUOffsetT(unknown)
		rules := b.EndVector(1)
		pb.PolicyBindingStart(b)
		pb.PolicyBindingAddPolicyRef(b, ref)
		pb.PolicyBindingAddRevision(b, rev)
		pb.PolicyBindingAddRules(b, rules)
		policy := pb.PolicyBindingEnd(b)
		pb.ApplyServicePolicyRequestStart(b)
		pb.ApplyServicePolicyRequestAddService(b, parent)
		pb.ApplyServicePolicyRequestAddPolicy(b, policy)
		pb.ApplyServicePolicyRequestAddExpectedToken(b, expected)
		pb.ApplyServicePolicyRequestAddExpectedPolicyToken(b, expectedPolicy)
		b.Finish(pb.ApplyServicePolicyRequestEnd(b))
		_, err = client.ApplyServicePolicy(ctx, xgrpc.TakeFlatBuffer[pb.ApplyServicePolicyRequest](b))
		require.Equal(t, codes.Internal, status.Code(err))
		require.True(t, pb.Equal(good, serviceState()))
	}
	for _, rule := range []*aclfb.RuleT{
		{Kind: aclfb.RuleKindL4, SrcPortRanges: []*filterfb.PortRangeT{{From: 80, To: 80}}},
		{Kind: aclfb.RuleKindL4, DstPortRanges: []*filterfb.PortRangeT{{From: 80, To: 80}}},
		{Kind: aclfb.RuleKindL4, ProtoRanges: []*filterfb.ProtoRangeT{{From: 17 << 8, To: 17<<8 | 255}}},
		{Kind: aclfb.RuleKindL4, Fragment: &filterfb.FragmentT{Kind: filterfb.FragmentKindFrag}},
	} {
		request := pb.Clone(policyRequest, pb.GetRootAsApplyServicePolicyRequest)
		request.Policy.Revision = "ignored"
		rule.Actions = []*aclfb.ActionT{{Kind: aclfb.ActionKindDeny}}
		request.Policy.Rules = []*aclfb.RuleT{rule}
		_, err := pb.Call(ctx, client.ApplyServicePolicy, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.True(t, pb.Equal(good, serviceState()))
	}
	reserved := pb.Clone(policyRequest.Policy, pb.GetRootAsPolicyBinding)
	reserved.Revision = "missing:1"
	for _, invalid := range []*pb.PolicyBindingT{nil, {PolicyRef: create.PolicyRef, Revision: "empty"}, reserved} {
		request := pb.Clone(policyRequest, pb.GetRootAsApplyServicePolicyRequest)
		request.Policy = invalid
		_, err = pb.Call(ctx, client.ApplyServicePolicy, request)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.True(t, pb.Equal(good, serviceState()))
	}
	t.Log("missing Policy and empty rules at a fresh revision: InvalidArgument; accepted Service and policy unchanged")
	addVS(joining, 443)
	probe(t, 443, false)
	cfg.Services = checkedService(t, client, parentRef, bindings.Members...)
	pending, err := pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{Config: cfg, ExpectedToken: updated.Accepted.Token})
	require.NoError(t, err)
	probe(t, 443, false)
	admission, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: cfg.Name})
	require.NoError(t, err)
	admitAt, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{
		Config: cfg, ExpectedToken: pending.Accepted.Token, ExpectedPublication: admission.Page.TargetPublication, AdmitBeforeMs: new(admitAt + 10000),
	})
	require.NoError(t, err)
	probe(t, 443, true)
	t.Log("healthy joining VS :443 dropped under allow policy until explicit confirmation, then forwarded")

	// Drive both workers after a request, including the idle worker.
	recompute := func(t *testing.T) error {
		t.Helper()
		var result error
		synctest.Test(t, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- module.Publisher().RecomputeWLC(t.Context()) }()
			synctest.Wait()
			for worker := range 2 {
				_, err := dataplane.Round(worker, 0)
				require.NoError(t, err)
			}
			result = <-done
		})
		return result
	}
	t.Run("automatic growth preserves a live pin", func(t *testing.T) {
		publisher := module.Publisher()
		request := &pb.GetVirtualServiceRequestT{Name: joining.name}
		before, err := publisher.GetVirtualService(ctx, request)
		require.NoError(t, err)
		ref := &pb.ObjectRefT{Name: joining.name, Incarnation: before.Page.Accepted.Incarnation}
		// Collisions may exhaust overflow buckets before all slots are used.
		occupied := 1
		for port := uint16(20000); occupied < 48 && port < 21000; port++ {
			frame := nativeFrame(t, false, layers.IPProtocolUDP, joining.client, joining.vip, port, 443)
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			occupied += len(result.Output)
		}
		require.Equal(t, 48, occupied)
		publishReals(t, client, ref, 0)
		states := &pb.ListRealServerStatesRequestT{Vs: ref}
		previous, err := publisher.ListRealServerStates(ctx, states)
		require.NoError(t, err)
		// An unrelated publication is visible before workers adopt it.
		var pending error
		beforeSwitch <- func() { pending = publisher.GrowSessions(ctx) }
		require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, options))
		require.Equal(t, codes.Unavailable, status.Code(pending))
		stillAccepted, err := publisher.GetVirtualService(ctx, request)
		require.NoError(t, err)
		require.Equal(t, before, stillAccepted)

		refuseGrowth = true
		err = publisher.GrowSessions(ctx)
		refuseGrowth = false
		require.Equal(t, codes.Unavailable, status.Code(err))
		unchanged, err := publisher.GetVirtualService(ctx, request)
		require.NoError(t, err)
		require.Equal(t, before, unchanged)
		probe(t, 443, true)
		var during *pb.GetVirtualServiceStatusResponseT
		var rows *pb.ListRealServerStatesResponseT
		var statusErr, rowsErr error
		beforeSwitch <- func() {
			during, statusErr = publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: joining.name})
			rows, rowsErr = publisher.ListRealServerStates(ctx, states)
		}
		require.NoError(t, publisher.GrowSessions(ctx))
		require.NoError(t, statusErr)
		require.NoError(t, rowsErr)
		require.Equal(t, previous, rows)
		require.NotNil(t, during)
		runtime := during.Page.VsState
		require.EqualValues(t, 128, runtime.FrontSlots)
		require.EqualValues(t, 64, pb.Value(runtime.BackSlots))
		require.Contains(t, runtime.Readiness, &pb.ReadinessGroupT{
			Scope: pb.ReadinessScopePublication, Availability: pb.AvailabilityAvailable,
			Ready: new(false), Provenance: runtime.Publication,
		})
		after, err := publisher.GetVirtualService(ctx, request)
		require.NoError(t, err)
		require.Equal(t, during.Page.AcceptedToken, after.Page.Accepted.Token)
		require.Equal(t, ref.Incarnation, after.Page.Accepted.Incarnation)
		require.NotEqual(t, before.Page.Accepted.Token, after.Page.Accepted.Token)
		service, slots, reals, err := pb.DecodeVirtualState(before.Page.Chunk)
		require.NoError(t, err)
		require.EqualValues(t, 64, slots)
		expected, err := pb.EncodeVirtualState(service, 128, reals)
		require.NoError(t, err)
		require.Equal(t, expected, after.Page.Chunk)
		current, err := publisher.ListRealServerStates(ctx, states)
		require.NoError(t, err)
		require.Equal(t, previous, current)
		probe(t, 443, true)
		sessions, err := publisher.ListSessions(ctx, &pb.ListSessionsRequestT{Name: joining.name})
		require.NoError(t, err)
		require.Len(t, sessions.Page.Records, 49)
		promoted := sessions.Page.Records[0]
		require.Equal(t, pb.LayerRoleFront, promoted.LayerRole)
		require.EqualValues(t, 12345, pb.Value(promoted.Key.ClientPort))
		require.True(t, pb.Equal(previous.States[0].Real, promoted.Real))
		publishReals(t, client, ref, 1)
		// The first adaptive result publishes a selector, not new intent.
		control := module.NativeAgent().Instance.Cp
		generation := control.CpConfigGen.Load()
		require.NoError(t, recompute(t))
		require.NotSame(t, generation, control.CpConfigGen.Load())
		sampled, err := publisher.GetVirtualService(ctx, request)
		require.NoError(t, err)
		require.Equal(t, after, sampled)
		observed, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: joining.name})
		require.NoError(t, err)
		require.Equal(t, pb.WlcFreshnessFresh, observed.Page.VsState.Wlc.Freshness)
	})

	for idx, family := range families {
		ipv6 := idx != 0
		source, destination, outsideDestination := family.client, family.vip, family.outside
		objectName := fmt.Sprintf("vs-%x", sha256.Sum256([]byte(family.name)))
		read := func(cursor []byte, limit uint32) *pb.SessionPageT {
			t.Helper()
			result, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: family.name, Cursor: cursor, Limit: limit})
			require.NoError(t, err)
			require.NoError(t, result.Page.Validate())
			return result.Page
		}
		started, err := objectshm.WorkerMillis(dataplane.Instance())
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
		require.EqualValues(t, 12345, pb.Value(page.Records[0].Key.ClientPort))
		require.Equal(t, netip.MustParseAddr(family.real).AsSlice(), page.Records[0].Real.Key.DestinationAddress)
		require.GreaterOrEqual(t, page.Records[0].ExpiresAtMs, started+60000)
		require.LessOrEqual(t, page.Records[0].ExpiresAtMs, page.NowMs+60000)
		counts := nativeServiceCounts(t, instance, objectName)
		require.EqualValues(t, 1, counts["incoming"])
		realCounter := fmt.Sprintf("real/%x", page.Records[0].Real.Incarnation)
		require.EqualValues(t, 1, counts[realCounter])
		observed, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: family.name})
		require.NoError(t, err)
		require.Len(t, observed.Page.Groups, 2)
		forwarded := len(result.Output[0])
		for position, group := range observed.Page.Groups {
			require.Equal(t, pb.AvailabilityAvailable, group.Availability)
			require.Equal(t, observed.Page.VsState.Publication, group.Provenance)
			require.EqualValues(t, 1, pb.Value(group.Values[0].Packets))
			require.EqualValues(t, []int{len(admitted), forwarded}[position], pb.Value(group.Values[0].Bytes))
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
		require.True(t, pb.Equal(page.Records[0], unchanged.Records[0]))
		syn := nativeFrame(t, ipv6, layers.IPProtocolTCP, source, destination, 54321, 80)
		result, err = dataplane.Round(1, 0, syn)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		combined, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: family.name})
		require.NoError(t, err)
		require.Len(t, combined.Page.Groups, 2)
		require.Equal(t, observed.Page.Groups[1].AccumulationId, combined.Page.Groups[1].AccumulationId)
		require.EqualValues(t, 2, pb.Value(combined.Page.Groups[1].Values[0].Packets))
		forwarded += len(result.Output[0])
		require.EqualValues(t, forwarded, pb.Value(combined.Page.Groups[1].Values[0].Bytes))

		// The helper maps the file a second time. The real's counter
		// resolves in that mapping, and both flows keep passing and
		// counting through their pins once the ring no longer offers the
		// real.
		current, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: family.name})
		require.NoError(t, err)
		descriptor, _, _, err := pb.DecodeVirtualState(current.Page.Chunk)
		require.NoError(t, err)
		require.EqualValues(t, 1024, pb.Value(descriptor.MaxSessionSlots))
		publishReals(t, client, &pb.ObjectRefT{Name: family.name, Incarnation: current.Page.Accepted.Incarnation}, 0)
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
		descriptor.Metadata = "updated"
		descriptor.SessionTimeouts = &pb.SessionTimeoutsT{
			Tcp:            new(uint32(9000)),
			TcpSyn:         new(uint32(0)),
			TcpEstablished: new(uint32(321)),
			TcpTimeWait:    new(uint32(765)),
		}
		replaced, err := pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: descriptor, ExpectedToken: current.Page.Accepted.Token})
		require.NoError(t, err)
		second := read(first.NextCursor, 1)
		require.True(t, second.Complete)
		require.Len(t, second.Records, 1)
		require.EqualValues(t, 54321, pb.Value(second.Records[0].Key.ClientPort))
		require.Equal(t, previous.Records[0].ExpiresAtMs, second.Records[0].ExpiresAtMs)
		require.Equal(t, counts, nativeServiceCounts(t, instance, objectName))
		grown, err := pb.Call(ctx, client.ResizeVirtualServiceSessions, &pb.ResizeVirtualServiceSessionsRequestT{Name: family.name, ExpectedToken: replaced.Accepted.Token, NewSlots: new(uint32(65))})
		require.NoError(t, err)
		require.NotEqual(t, replaced.Accepted.Token, grown.Accepted.Token)
		_, err = pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: family.name, Cursor: first.NextCursor})
		require.Equal(t, codes.Aborted, status.Code(err))
		back := read(nil, 10)
		require.Len(t, back.Records, 2)
		require.Equal(t, pb.LayerRoleBack, back.Records[0].LayerRole)
		require.Equal(t, first.Records[0].LayerId, back.Records[0].LayerId)
		result, err = dataplane.Round(0, 0, admitted)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)

		promoted := read(nil, 10)
		require.Len(t, promoted.Records, 3)
		require.Equal(t, pb.LayerRoleFront, promoted.Records[0].LayerRole)
		require.True(t, pb.Equal(first.Records[0].Real, promoted.Records[0].Real))
		require.True(t, pb.Equal(back.Records[0], promoted.Records[1]))
		_, err = pb.Call(ctx, client.DeleteVirtualService, &pb.DeleteVirtualServiceRequestT{Name: family.name, ExpectedToken: grown.Accepted.Token})
		require.Equal(t, codes.FailedPrecondition, status.Code(err))

		publishReals(t, client, &pb.ObjectRefT{Name: family.name, Incarnation: grown.Accepted.Incarnation}, 1)
		// A separate flow keeps the earlier physical front and back copies out of the comparison.
		const clientPort = 45678
		deadline := func() uint64 {
			t.Helper()
			snapshot := read(nil, 10)
			require.True(t, snapshot.Complete)
			for _, record := range snapshot.Records {
				if pb.Value(record.Key.ClientPort) == clientPort {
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
			before, err := objectshm.WorkerMillis(dataplane.Instance())
			require.NoError(t, err)
			result, err := dataplane.Round(1, 0, buffer.Bytes())
			require.NoError(t, err)
			after, err := objectshm.WorkerMillis(dataplane.Instance())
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
		require.NoError(t, dataplane.SetTime(time.UnixMilli(int64(expires))))
		require.Zero(t, deadline())
		t.Logf("%s: SYN 0 replaced live FIN 765, established 321 expired without traffic", family.name)
	}
	// Both UDP pins survive the shared policy switch. The destination is 80, not 12345.
	any4 := []*commonfb.IPv4NetworkT{{Addr: &commonfb.IPv4AddressT{}, Mask: &commonfb.IPv4AddressT{}}}
	any6 := []*commonfb.IPv6NetworkT{{Addr: &commonfb.IPv6AddressT{}, Mask: &commonfb.IPv6AddressT{}}}
	ports := []*filterfb.PortRangeT{{From: 12345, To: 12345}}
	allPorts := []*filterfb.PortRangeT{{To: 65535}}
	rule := &aclfb.RuleT{
		Kind:     aclfb.RuleKindL4,
		Sources4: any4, Destinations4: any4, Sources6: any6, Destinations6: any6,
		Transports: []*aclfb.TransportT{{Protocol: &aclfb.ProtocolT{Type: aclfb.ProtocolUdp, Value: &aclfb.UdpT{}}}}, SrcPortRanges: ports, DstPortRanges: allPorts,
		Counter: "blocked", Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindCount}, {Kind: aclfb.ActionKindDeny}},
	}
	moduleBefore, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: "test"})
	require.NoError(t, err)
	policyRequest.Policy.Revision = "2"
	pass := &aclfb.RuleT{
		Kind:     aclfb.RuleKindL3,
		Sources4: any4, Destinations4: any4, Sources6: any6, Destinations6: any6,
		ProtoRanges: []*filterfb.ProtoRangeT{{To: 255}},
		Actions:     policyRequest.Policy.Rules[0].Actions,
	}
	synOnly := pb.Clone(rule, aclfb.GetRootAsRule)
	synOnly.SrcPortRanges = allPorts
	synOnly.Transports = []*aclfb.TransportT{{Protocol: &aclfb.ProtocolT{Type: aclfb.ProtocolTcp, Value: &aclfb.TcpT{Syn: new(true), Ack: new(false)}}}}
	synOnly.Actions = []*aclfb.ActionT{{Kind: aclfb.ActionKindDeny}}
	synOnly.Counter = ""
	policyRequest.Policy.Rules = []*aclfb.RuleT{rule, synOnly, pass}
	deny, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.NoError(t, err)
	published, err := pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "parent"})
	require.NoError(t, err)
	require.NotEmpty(t, published.Page.TargetPublication)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.Equal(t, codes.Aborted, status.Code(err))
	policyRequest.ExpectedPolicyToken = deny.PolicyToken
	pass.Fragment = &filterfb.FragmentT{Kind: filterfb.FragmentKindAny}
	same, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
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
		before, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: family.name})
		require.NoError(t, err)
		require.NotEmpty(t, before.Page.Records)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Len(t, result.Drop, 1)
		require.Empty(t, result.Output)
		after, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: family.name})
		require.NoError(t, err)
		require.True(t, pb.Equal(before.Page.Records[0], after.Page.Records[0]))
	}
	observed, err := pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "parent"})
	require.NoError(t, err)
	require.Equal(t, published.Page.TargetPublication, observed.Page.TargetPublication)
	t.Log("stale policy token aborted; normalized replay retained policy token and publication")
	require.NotEmpty(t, observed.Page.Groups)
	counter := observed.Page.Groups[0]
	require.Equal(t, deny.PolicyToken, counter.AccumulationId)
	require.Equal(t, "blocked", counter.Values[0].Metric)
	require.EqualValues(t, len(families), pb.Value(counter.Values[0].Packets))
	require.Positive(t, pb.Value(counter.Values[0].Bytes))
	rule.SrcPortRanges, rule.DstPortRanges = allPorts, ports
	replaced, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.NoError(t, err)
	require.NotEqual(t, deny.PolicyToken, replaced.PolicyToken)
	good = serviceState()
	_, err = pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.True(t, pb.Equal(good, serviceState()))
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
	protect := pb.Clone(policyRequest, pb.GetRootAsApplyServicePolicyRequest)
	protect.ExpectedPolicyToken = replaced.PolicyToken
	protect.Policy = &pb.PolicyBindingT{PolicyRef: create.PolicyRef, Revision: "missing:1", DenyAll: new(true)}
	blocked, err := pb.Call(ctx, client.ApplyServicePolicy, protect)
	require.NoError(t, err)
	require.Len(t, dropped, 1)
	require.True(t, <-dropped)

	policyRequest.ExpectedPolicyToken = blocked.PolicyToken
	policyRequest.Policy.Revision = "l2-first"
	policyRequest.Policy.Rules = []*aclfb.RuleT{
		{Kind: aclfb.RuleKindL2, Counter: "first", Actions: rule.Actions},
		pass,
	}
	firstMatch, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.NoError(t, err)
	for idx, family := range families {
		result, err := dataplane.Round(0, 0, nativeFrame(t, idx != 0, layers.IPProtocolUDP, family.client, family.vip, 12345, 80))
		require.NoError(t, err)
		require.Len(t, result.Drop, 1)
		require.Empty(t, result.Output)
	}
	firstPolicyStatus, err := pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "parent"})
	require.NoError(t, err)
	require.NotEmpty(t, firstPolicyStatus.Page.Groups)
	firstCounter := firstPolicyStatus.Page.Groups[0]
	require.Equal(t, firstMatch.PolicyToken, firstCounter.AccumulationId)
	require.Equal(t, "first", firstCounter.Values[0].Metric)
	require.EqualValues(t, len(families), pb.Value(firstCounter.Values[0].Packets))
	require.Positive(t, pb.Value(firstCounter.Values[0].Bytes))
	policyRequest.ExpectedPolicyToken = firstMatch.PolicyToken
	policyRequest.Policy = &pb.PolicyBindingT{PolicyRef: create.PolicyRef, Revision: "empty", DenyAll: new(true)}
	explicit, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
	require.NoError(t, err)
	require.NotEqual(t, replaced.PolicyToken, explicit.PolicyToken)
	reasons := func() map[string]uint64 {
		t.Helper()
		reply, err := pb.Call(ctx, client.GetModuleConfigStatus, &pb.GetModuleConfigStatusRequestT{Name: "test"})
		require.NoError(t, err)
		counts := map[string]uint64{}
		for _, group := range reply.Page.Groups {
			if string(group.SemanticId) == "module:reasons" {
				for _, value := range group.Values {
					counts[value.Metric] = pb.Value(value.Packets)
				}
			}
		}
		require.Contains(t, counts, "policy_denied")
		require.Contains(t, counts, "acquisition")
		return counts
	}
	beforeDeny := reasons()
	probe(t, 80, false)
	afterDeny := reasons()
	require.Equal(t, beforeDeny["acquisition"], afterDeny["acquisition"])
	require.EqualValues(t, 1, afterDeny["policy_denied"]-beforeDeny["policy_denied"])
	moduleAfter, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: "test"})
	require.NoError(t, err)
	require.True(t, pb.Equal(moduleBefore, moduleAfter))
	t.Log("explicit deny_all at the previously rejected empty revision accepted and enforced on a live pin")

	rule.DstPortRanges = []*filterfb.PortRangeT{{From: 80, To: 80}}
	rule.Counter = "wildcard"
	rule.Actions[1].Kind = aclfb.ActionKindPass
	policyRequest.ExpectedPolicyToken = explicit.PolicyToken
	policyRequest.Policy = &pb.PolicyBindingT{PolicyRef: create.PolicyRef, Rules: []*aclfb.RuleT{rule}}
	restricted := pb.Clone(rule, aclfb.GetRootAsRule)
	restricted.SrcPortRanges = ports
	policyRequest.Policy.Revision = "restricted-pass"
	policyRequest.Policy.Rules = []*aclfb.RuleT{restricted}
	bound, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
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
	policyRequest.Policy.Rules = []*aclfb.RuleT{rule}
	for _, revision := range []string{"count-pass", "count-only"} {
		policyRequest.Policy.Revision = revision
		if revision == "count-only" {
			rule.Actions = rule.Actions[:1]
		}
		bound, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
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
		status, err := pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "parent"})
		require.NoError(t, err)
		require.NotEmpty(t, status.Page.Groups)
		group := status.Page.Groups[0]
		require.Equal(t, bound.PolicyToken, group.AccumulationId)
		require.NotEmpty(t, group.Values)
		require.Equal(t, "wildcard", group.Values[0].Metric)
		require.EqualValues(t, 2*len(families), pb.Value(group.Values[0].Packets))
		require.EqualValues(t, bytesSeen, pb.Value(group.Values[0].Bytes))
		t.Logf("%s: IPv4/IPv6 UDP 23456 and 54321 -> :80, no source constraint, %d packets, %d bytes", revision, pb.Value(group.Values[0].Packets), bytesSeen)
	}

	specific := pb.Clone(rule, aclfb.GetRootAsRule)
	specific.Counter = "specific"
	specific.SrcPortRanges = ports
	policyRequest.Policy.Revision = "paged"
	policyRequest.Policy.Rules = []*aclfb.RuleT{specific, rule}
	paged, err := pb.Call(ctx, client.ApplyServicePolicy, policyRequest)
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
	request := &pb.GetServiceStatusRequestT{Name: "parent", Limit: 1}
	for idx, metric := range []string{"specific", "wildcard"} {
		page, err := pb.Call(ctx, client.GetServiceStatus, request)
		require.NoError(t, err)
		require.Len(t, page.Page.Groups, 1)
		group := page.Page.Groups[0]
		require.Equal(t, paged.PolicyToken, group.AccumulationId)
		require.Equal(t, []byte("acl:"+metric), group.SemanticId)
		require.Len(t, group.Values, 1)
		require.Equal(t, metric, group.Values[0].Metric)
		require.EqualValues(t, idx+1, pb.Value(group.Values[0].Packets))
		require.EqualValues(t, (idx+1)*lengths[idx], pb.Value(group.Values[0].Bytes))
		if idx == 0 {
			request.Cursor = page.Page.End.NextCursor
			require.NotEmpty(t, request.Cursor)
		}
	}

	t.Run("takeover rejects WLC installation after growth", func(t *testing.T) {
		owner := module.NativeAgent()
		current, err := module.Publisher().GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: joining.name})
		require.NoError(t, err)
		ref := &pb.ObjectRefT{Name: joining.name, Incarnation: current.Page.Accepted.Incarnation}
		publishReals(t, client, ref, 0)
		generation := owner.Instance.Cp.CpConfigGen.Load()
		var replacement *agent.Agent
		beforeInstall = func() error {
			var err error
			replacement, err = agent.Attach(owner.Instance, "l3b", 1<<20)
			return err
		}
		require.Error(t, recompute(t))
		require.NotNil(t, replacement)
		require.Same(t, generation, owner.Instance.Cp.CpConfigGen.Load())
	})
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
func checkedService(t *testing.T, backend any, parent *pb.ObjectRefT, refs ...*pb.ObjectRefT) *pb.ServiceListT {
	t.Helper()
	links := &pb.ServiceListT{}
	if len(refs) == 0 {
		return links
	}
	req := &pb.ListVirtualServicesRequestT{Parent: parent}
	var members []*pb.ObjectRefT
	var revision []byte
	for {
		var r *pb.ListVirtualServicesResponseT
		var err error
		switch c := backend.(type) {
		case *pb.L3bServiceClient:
			r, err = pb.Call(t.Context(), c.ListVirtualServices, req)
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
		require.True(t, slices.ContainsFunc(members, func(got *pb.ObjectRefT) bool { return pb.Equal(got, ref) }))
	}
	links = &pb.ServiceListT{Members: []*pb.ServiceBindingT{{Service: parent, MembershipRevision: revision}}}
	return links
}
