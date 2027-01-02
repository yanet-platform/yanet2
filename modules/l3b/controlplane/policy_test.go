package l3b_test

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

// Test_Config_Policy verifies that zero durations survive YAML decoding
// while unknown keys, non-integers and unusable budgets fail.
func Test_Config_Policy(t *testing.T) {
	decode := func(policy string) (*l3b.Config, error) {
		config := l3b.DefaultConfig()
		return config, xcfg.Decode([]byte("instance_id: 0\npolicy: "+policy), config)
	}
	for _, policy := range []string{
		"{}", "{session_timeouts: null}", "{session_timeouts: {tcp: null}}",
		"{session_default_slots: 1, max_session_slots: 16}",
		"{session_default_slots: 17, max_session_slots: 32}",
		"{session_default_slots: 1073741824, max_session_slots: 1073741824}",
	} {
		_, err := decode(policy)
		require.NoError(t, err)
	}
	for _, policy := range []string{
		"{admission_wait_ms: 0}", "{wlc_recompute_interval_ms: 21}", "{session_default_slots: 0}",
		"{max_session_slots: 0}", "{session_default_slots: 1, max_session_slots: 8}",
		"{session_default_slots: 17, max_session_slots: 16}",
		"{session_default_slots: 17, max_session_slots: 31}",
		"{session_default_slots: 17, max_session_slots: 33}",
		"{session_default_slots: 1073741825}", "{max_session_slots: 2147483648}",
		"{unknown: 4}", "{unknown: null}", "{session_timeouts: {tcp_syn_ack: 0}}", "{session_timeouts: {tcp: 3.5}}", "{session_timeouts: {tcp: -1}}", "{session_timeouts: {tcp: 4294967296}}", "{list_default_records: 2, list_max_records: 1}", "{list_max_scan_steps: 0}", "{module_max_bindings: 0}", "{config_max_export_bytes: 0}", "{read_max_response_bytes: 1}", "{create_permit_lifetime_ms: 0}",
	} {
		_, err := decode(policy)
		require.Error(t, err, policy)
	}
	_, err := decode("{status_max_counter_cells: 0}")
	require.Error(t, err)
	config, err := decode("{status_max_counter_cells: 2, session_timeouts: {tcp: 0, tcp_syn: 4294967295}}")
	require.NoError(t, err)
	require.Equal(t, new(uint32(2)), config.Policy.StatusMaxCounterCells)
	require.Equal(t, new(uint32(0)), config.Policy.SessionTimeouts.TCP)
	require.Equal(t, new(^uint32(0)), config.Policy.SessionTimeouts.Syn)
}

// Test_L3BModule_Policy verifies that reads remain complete under small
// budgets and that a successor cannot activate incompatible export limits.
func Test_L3BModule_Policy(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(8 * datasize.MB)
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Policy = l3b.PolicyConfig{
		ListDefaultRecords: new(uint32(1)), ListMaxRecords: new(uint32(1234)), ListMaxScanSteps: new(uint32(2)),
		ReadMaxResponseBytes: new(uint32(4096)), ConfigMaxExportBytes: new(uint32(8192)), ModuleMaxBindings: new(uint32(2)),
		CreatePermitLifetimeMs: new(uint32(30000)),
		SessionTimeouts:        &l3b.TCPTimeoutConfig{TCP: new(uint32(7)), Syn: new(uint32(0)), TimeWait: new(uint32(99))},
	}
	client, name, retiring := checkActiveExport(t, config, dataplane)
	ctx := t.Context()
	current, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.RetireVirtualService, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: current.Page.Accepted.Token})
	require.NoError(t, err)
	require.Equal(t, retiring, readPolicyExport(t, client, name))
}

func readPolicyExport(t *testing.T, client *pb.L3bServiceClient, name string) []byte {
	ctx := t.Context()
	t.Helper()
	var body, cursor []byte
	for range 4 {
		response, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name, Cursor: cursor})
		require.NoError(t, err)
		require.LessOrEqual(t, pb.Size(response), 4096)
		require.EqualValues(t, len(body), response.Page.Offset)
		body = append(body, response.Page.Chunk...)
		if response.Page.Complete {
			require.EqualValues(t, len(body), response.Page.TotalBytes)
			require.Greater(t, len(body), 4096)
			return body
		}
		cursor = response.Page.NextCursor
	}
	t.Fatal("incomplete export")
	return nil
}

func checkActiveExport(t *testing.T, config *l3b.Config, dataplane *nativetest.Dataplane) (*pb.L3bServiceClient, string, []byte) {
	t.Helper()
	connection, publisher := startConfiguredGateway(t, config, dataplane)
	client := pb.NewL3bServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		require.EqualValues(t, 30000, grant.ValidForMs)
		return grant.Permit
	}
	var err error
	var parent *pb.CreateServiceResponseT
	for _, name := range []string{"a", "b", "parent"} {
		parent, err = pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.KindService, name)})
		require.NoError(t, err)
		_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
		require.NoError(t, err)
	}
	page, err := pb.Call(ctx, client.ListServices, &pb.ListServicesRequestT{})
	require.NoError(t, err)
	require.Len(t, page.Page.Members, 1)
	page, err = pb.Call(ctx, client.ListServices, &pb.ListServicesRequestT{Cursor: page.Page.NextCursor, Limit: 1234})
	require.NoError(t, err)
	require.Len(t, page.Page.Members, 2)
	require.True(t, page.Page.Complete)
	_, err = pb.Call(ctx, client.ListServices, &pb.ListServicesRequestT{Limit: 1235})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
	service, _, _, err := pb.DecodeVirtualState(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(128))
	service.SessionTimeouts = &pb.SessionTimeoutsT{TcpTimeWait: new(uint32(3))}
	for idx := range 16 {
		service.Reals.Members = append(service.Reals.Members, &pb.RealT{Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, byte(idx + 2)}}, Metadata: strings.Repeat("a", 255)})
	}
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: service, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.KindVirtualService, service.Name)})
	require.NoError(t, err)
	read := func(client *pb.L3bServiceClient) []byte {
		t.Helper()
		return readPolicyExport(t, client, service.Name)
	}
	body := read(client)
	snapshot, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: service.Name})
	require.NoError(t, err)
	continuation := snapshot.Page.NextCursor
	direct := &pb.GetVirtualServiceRequestT{Name: service.Name, Cursor: continuation}
	part, err := publisher.GetVirtualService(ctx, direct)
	require.NoError(t, err)
	require.NotEmpty(t, part.Page.Chunk)
	part.Page.Chunk[0] ^= 1
	again, err := publisher.GetVirtualService(ctx, direct)
	require.NoError(t, err)
	require.Equal(t, body[again.Page.Offset:], again.Page.Chunk)
	require.NotEmpty(t, continuation)
	require.LessOrEqual(t, len(continuation), 1024)
	refused := func(reader *pb.L3bServiceClient, name string, cursor []byte, want codes.Code) {
		t.Helper()
		result, err := pb.Call(ctx, reader.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: name, Cursor: cursor})
		require.Equal(t, want, status.Code(err), "%v", err)
		require.Nil(t, result)
	}
	for idx := range continuation {
		damaged := append([]byte(nil), continuation...)
		damaged[idx] ^= 1
		refused(client, service.Name, damaged, codes.InvalidArgument)
	}
	refused(client, service.Name, make([]byte, 1025), codes.InvalidArgument)
	refused(client, "missing", continuation, codes.Aborted)
	refused(client, "missing", nil, codes.NotFound)
	wrong, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: service.Name, Cursor: continuation})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, wrong)
	stored, _, _, err := pb.DecodeVirtualState(body)
	require.NoError(t, err)
	require.Equal(t, new(uint32(0)), stored.SessionTimeouts.TcpSyn)
	require.EqualValues(t, 7, pb.Value(stored.SessionTimeouts.TcpEstablished))
	require.EqualValues(t, 3, pb.Value(stored.SessionTimeouts.TcpTimeWait))
	request := &pb.UpdateVirtualServiceRequestT{Vs: pb.Clone(service, pb.GetRootAsVirtualService), ExpectedToken: created.Accepted.Token}
	request.Vs.SessionTimeouts.Tcp = new(uint32(7))
	request.Vs.SessionTimeouts.TcpSyn = new(uint32(0))
	equal, err := pb.Call(ctx, client.UpdateVirtualService, request)
	require.NoError(t, err)
	require.True(t, pb.Equal(created.Accepted, equal.Accepted))
	for idx := range 16 {
		request.Vs.Reals.Members = append(request.Vs.Reals.Members, &pb.RealT{Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, byte(idx + 32)}}, Metadata: strings.Repeat("b", 255)})
	}
	_, err = pb.Call(ctx, client.UpdateVirtualService, request)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, body, read(client))
	other := pb.Clone(service, pb.GetRootAsVirtualService)
	other.Name = "other"
	other.Key.Vip[3]++
	other.Reals = &pb.RealListT{Members: other.Reals.Members[:1]}
	second, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{Vs: other, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.KindVirtualService, other.Name)})
	require.NoError(t, err)
	refused(client, other.Name, continuation, codes.Aborted)
	bindings := &pb.BindingListT{Members: []*pb.ObjectRefT{{Name: service.Name, Incarnation: created.Accepted.Incarnation}, {Name: other.Name, Incarnation: second.Accepted.Incarnation}, {Name: "third", Incarnation: []byte{1}}}}
	create := &pb.CreateModuleConfigRequestT{Config: &pb.ModuleConfigT{Name: "edge", Services: serviceLinks(bindings.Members)}, Permit: permit(pb.KindModuleConfig, "edge")}
	_, err = pb.Call(ctx, client.CreateModuleConfig, create)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	replacement := pb.Clone(create.Config, pb.GetRootAsModuleConfig)
	create.Config.Services = checkedService(t, client, service.Parent, bindings.Members[:2]...)
	module, err := pb.Call(ctx, client.CreateModuleConfig, create)
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.UpdateModuleConfig, &pb.UpdateModuleConfigRequestT{Config: replacement, ExpectedToken: module.Accepted.Token})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	retained, err := pb.Call(ctx, client.GetModuleConfig, &pb.GetModuleConfigRequestT{Name: "edge"})
	require.NoError(t, err)
	require.True(t, pb.Equal(module.Accepted, retained.Page.Accepted))
	config.Policy.ModuleMaxBindings = new(uint32(2))
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	current, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "parent"})
	require.NoError(t, err)
	require.True(t, pb.Equal(parent.Accepted, current.Page.Accepted))
	for _, entry := range generation.Objects() {
		if entry.Type == "l3b_session_table" {
			table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
			table.Table.Head.Load().KeyCursor = 3
		}
	}
	first, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: service.Name})
	require.NoError(t, err)
	require.Empty(t, first.Page.Records)
	require.NotEmpty(t, first.Page.NextCursor)
	last, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: service.Name, Cursor: first.Page.NextCursor})
	require.NoError(t, err)
	require.True(t, last.Page.Complete)
	require.Equal(t, body, read(client))
	request.Vs = service
	replay, err := pb.Call(ctx, client.UpdateVirtualService, request)
	require.NoError(t, err)
	require.True(t, pb.Equal(created.Accepted, replay.Accepted))
	active, slots, states, err := pb.DecodeVirtualState(body)
	require.NoError(t, err)
	active.Retiring = true
	retiring, err := pb.EncodeVirtualState(active, slots, states)
	require.NoError(t, err)
	config.Policy.ConfigMaxExportBytes = new(uint32(len(retiring)))
	config.Policy.SessionTimeouts.TCP = new(uint32(123))
	query := &pb.GetServiceStatusRequestT{Name: "parent"}
	before, err := pb.Call(ctx, client.GetServiceStatus, query)
	require.NoError(t, err)
	require.NotEmpty(t, before.Page.Cohort)
	continued, err := pb.Call(ctx, client.GetVirtualService, direct)
	require.NoError(t, err)
	require.True(t, pb.Equal(again, continued))
	damaged := append([]byte(nil), continuation...)
	damaged[len(damaged)-1] ^= 1
	refused(client, service.Name, damaged, codes.InvalidArgument)
	require.Equal(t, body, read(client))
	after, err := pb.Call(ctx, client.GetServiceStatus, query)
	require.NoError(t, err)
	require.Equal(t, before.Page.AcceptedToken, after.Page.AcceptedToken)
	require.Equal(t, before.Page.Cohort, after.Page.Cohort)
	require.Equal(t, before.Page.Workers[0].WorkerId, after.Page.Workers[0].WorkerId)
	return client, service.Name, retiring
}

func Test_L3BModule_ProtectiveBudget(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dp := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	ref := &pb.PolicyRefT{Source: "test", Key: "allow"}
	deny := &pb.PolicyBindingT{PolicyRef: ref, Revision: "missing:18446744073709551615", DenyAll: new(true)}
	body, err := pb.EncodeServiceState(&pb.ServiceExportT{Name: "parent", PolicyRef: ref, Policy: deny, PolicyToken: make([]byte, 32)})
	require.NoError(t, err)
	allow := &pb.PolicyBindingT{PolicyRef: ref, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}
	allowed, err := pb.EncodeServiceState(&pb.ServiceExportT{Name: "parent", PolicyRef: ref, Policy: allow, PolicyToken: make([]byte, 32)})
	require.NoError(t, err)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Policy.ConfigMaxExportBytes = new(uint32(max(len(body), len(allowed))))
	conn, _ := startConfiguredGateway(t, config, dp)
	client := pb.NewL3bServiceClient(conn)
	ctx := t.Context()
	grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: "parent"})
	require.NoError(t, err)
	longer := &pb.PolicyRefT{Source: ref.Source, Key: ref.Key + strings.Repeat("x", 64)}
	create := &pb.CreateServiceRequestT{Name: "parent", PolicyRef: longer, Permit: grant.Permit}
	_, err = pb.Call(ctx, client.CreateService, create)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	create.PolicyRef = ref
	parent, err := pb.Call(ctx, client.CreateService, create)
	require.NoError(t, err)
	apply := &pb.ApplyServicePolicyRequestT{
		Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token,
		Policy: allow,
	}
	pass, err := pb.Call(ctx, client.ApplyServicePolicy, apply)
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.UpdateService, &pb.UpdateServiceRequestT{Name: "parent", ExpectedToken: parent.Accepted.Token, PolicyRef: longer})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	apply.Policy, apply.ExpectedPolicyToken = deny, pass.PolicyToken
	blocked, err := pb.Call(ctx, client.ApplyServicePolicy, apply)
	require.NoError(t, err)
	require.NotEqual(t, pass.PolicyToken, blocked.PolicyToken)
	current, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "parent"})
	require.NoError(t, err)
	require.EqualValues(t, len(body), current.Page.TotalBytes)
	state, err := pb.DecodeServiceState(current.Page.Chunk)
	require.NoError(t, err)
	require.True(t, pb.Equal(pb.Clone(deny, pb.GetRootAsPolicyBinding), state.Policy))
}

func Test_L3BModule_PolicyCursors(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplaneWorkers(t, 2)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(32 * datasize.MB)
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Policy.ReadMaxResponseBytes = new(uint32(4096))
	connection, _ := startConfiguredGateway(t, config, dataplane)
	client := pb.NewL3bServiceClient(connection)
	ctx := t.Context()
	ref := &pb.PolicyRefT{Source: "test", Key: "shared"}
	create := func(name string) *pb.ApplyServicePolicyRequestT {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(pb.KindService), Name: name})
		require.NoError(t, err)
		parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{Name: name, Permit: grant.Permit, PolicyRef: ref})
		require.NoError(t, err)
		return &pb.ApplyServicePolicyRequestT{
			Service:       &pb.ObjectRefT{Name: name, Incarnation: parent.Accepted.Incarnation},
			ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: ref, Revision: "1"},
		}
	}
	a, b := create("a"), create("b")
	rule := &aclfb.RuleT{
		Kind:          aclfb.RuleKindL4,
		Sources4:      []*commonfb.IPv4NetworkT{{Addr: &commonfb.IPv4AddressT{}, Mask: &commonfb.IPv4AddressT{}}},
		Destinations4: []*commonfb.IPv4NetworkT{{Addr: &commonfb.IPv4AddressT{}, Mask: &commonfb.IPv4AddressT{}}},
		SrcPortRanges: []*filterfb.PortRangeT{{To: 65535}},
		Transports:    []*aclfb.TransportT{{Protocol: &aclfb.ProtocolT{Type: aclfb.ProtocolUdp, Value: &aclfb.UdpT{}}}},
		Actions:       []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}},
	}
	for idx := uint32(1); idx < 1600; idx += 2 {
		rule.DstPortRanges = append(rule.DstPortRanges, &filterfb.PortRangeT{From: idx, To: idx})
	}
	a.Policy.Rules = []*aclfb.RuleT{rule}
	applied, err := pb.Call(ctx, client.ApplyServicePolicy, a)
	require.NoError(t, err)

	first, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "a"})
	require.NoError(t, err)
	require.NotEmpty(t, first.Page.NextCursor)
	workers, err := pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "a", Limit: 1})
	require.NoError(t, err)
	batch, err := pb.Call(ctx, client.BatchGetServicePolicies, &pb.BatchGetServicePoliciesRequestT{Names: []string{"b", "missing", "a"}})
	require.NoError(t, err)
	require.Len(t, batch.Services, 3)
	require.Equal(t, pb.PolicyKindUnbound, batch.Services[0].Kind)
	require.True(t, pb.Equal(ref, batch.Services[0].PolicyRef))
	require.NotNil(t, batch.Services[0].Accepted)
	require.Equal(t, b.Service.Incarnation, batch.Services[0].Accepted.Incarnation)
	require.Equal(t, b.ExpectedToken, batch.Services[0].Accepted.Token)
	require.Nil(t, batch.Services[1].Accepted)
	row := batch.Services[2]
	require.Equal(t, pb.PolicyKindRules, row.Kind)
	require.True(t, pb.Equal(ref, row.PolicyRef))
	require.Equal(t, applied.PolicyToken, row.PolicyToken)
	require.Equal(t, workers.Page.PolicyPublication, row.PolicyPublication)
	require.Equal(t, workers.Page.TargetPublication, batch.TargetPublication)
	require.Equal(t, workers.Page.Adoption, batch.Adoption)
	digest, err := a.Policy.Digest()
	require.NoError(t, err)
	require.Equal(t, digest[:], row.PolicyDigest)
	cursor := workers.Page.End.NextCursor
	require.NotEmpty(t, cursor)
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	var active *layout.L3bVirtualServiceObject
	for _, obj := range generation.Objects() {
		if strings.HasPrefix(obj.Name, "group-") {
			record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(obj.Type, obj.Name)))
			if record.PolicyToken != [32]byte{} {
				active = record
			}
		}
	}
	require.NotNil(t, active)
	defer generation.Release()
	b.Policy.DenyAll = new(true)
	before, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "b"})
	require.NoError(t, err)
	denied, err := pb.Call(ctx, client.ApplyServicePolicy, b)
	require.NoError(t, err)
	after, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "b"})
	require.NoError(t, err)
	require.True(t, pb.Equal(before.Page.Accepted, after.Page.Accepted))
	require.NotEqual(t, applied.PolicyToken, denied.PolicyToken)
	a.ExpectedPolicyToken = applied.PolicyToken
	a.Policy.Revision = "2"
	rule.DstPortRanges[0] = &filterfb.PortRangeT{From: 2, To: 2}
	second, err := pb.Call(ctx, client.ApplyServicePolicy, a)
	require.NoError(t, err)
	require.Positive(t, atomic.LoadUint64(&active.CpObject.Entity.ConfigItem.Refcnt))
	require.Equal(t, applied.PolicyToken, active.PolicyToken[:])
	_, err = pb.Call(ctx, client.ApplyServicePolicy, b)
	require.Equal(t, codes.Aborted, status.Code(err))
	current, err := pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "a"})
	require.NoError(t, err)
	require.True(t, pb.Equal(first.Page.Accepted, current.Page.Accepted))
	require.Equal(t, first.Page.TotalBytes, current.Page.TotalBytes)
	_, err = pb.Call(ctx, client.GetService, &pb.GetServiceRequestT{Name: "a", Cursor: first.Page.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = pb.Call(ctx, client.GetServiceStatus, &pb.GetServiceStatusRequestT{Name: "a", Limit: 1, Cursor: cursor})
	require.Equal(t, codes.Aborted, status.Code(err))

	retained, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer retained.Release()
	_, err = pb.Call(ctx, client.ApplyServicePolicy, b)
	require.Equal(t, codes.Aborted, status.Code(err))
	generation.Release()
	a.ExpectedPolicyToken = second.PolicyToken
	a.Policy.Revision = "3"
	third, err := pb.Call(ctx, client.ApplyServicePolicy, a)
	require.NoError(t, err)
	b.Policy.Revision = "2"
	_, err = pb.Call(ctx, client.ApplyServicePolicy, b)
	require.Equal(t, codes.Aborted, status.Code(err))

	// Overlap a packet in the inherited root with one using the new classifier.
	older, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer older.Release()
	a.ExpectedPolicyToken, a.Policy.Revision = third.PolicyToken, "4"
	fourth, err := pb.Call(ctx, client.ApplyServicePolicy, a)
	require.NoError(t, err)
	b.Policy.Revision = "3"
	_, err = pb.Call(ctx, client.ApplyServicePolicy, b)
	require.Equal(t, codes.Aborted, status.Code(err))
	newer, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer newer.Release()
	require.NotSame(t, older.Gen, newer.Gen)
	older.Release()
	a.ExpectedPolicyToken, a.Policy.Revision = fourth.PolicyToken, "5"
	_, err = pb.Call(ctx, client.ApplyServicePolicy, a)
	require.NoError(t, err)
	b.ExpectedPolicyToken = denied.PolicyToken
	accepted, err := pb.Call(ctx, client.ApplyServicePolicy, b)
	require.NoError(t, err)
	require.NotEqual(t, denied.PolicyToken, accepted.PolicyToken)
	b.ExpectedPolicyToken = accepted.PolicyToken
	for _, tc := range []struct {
		revision string
		kind     pb.PolicyKind
	}{
		{"4", pb.PolicyKindDenyAll},
		{"missing:1", pb.PolicyKindProtective},
	} {
		b.Policy.Revision = tc.revision
		updated, err := pb.Call(ctx, client.ApplyServicePolicy, b)
		require.NoError(t, err)
		require.NotEqual(t, b.ExpectedPolicyToken, updated.PolicyToken)
		statusBatch, err := pb.Call(ctx, client.BatchGetServicePolicies, &pb.BatchGetServicePoliciesRequestT{Names: []string{"b"}})
		require.NoError(t, err)
		require.Len(t, statusBatch.Services, 1)
		denial := statusBatch.Services[0]
		require.Equal(t, tc.kind, denial.Kind)
		require.Equal(t, tc.revision, denial.Revision)
		require.Equal(t, updated.PolicyToken, denial.PolicyToken)
		digest, err := b.Policy.Digest()
		require.NoError(t, err)
		require.Equal(t, digest[:], denial.PolicyDigest)
		b.ExpectedPolicyToken = updated.PolicyToken
	}
}
