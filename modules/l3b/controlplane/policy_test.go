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
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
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

func Test_Config_HealthIntegers(t *testing.T) {
	var cfg struct {
		Health []l3b.HealthAssignment `yaml:"health"`
		Policy l3b.PolicyConfig       `yaml:"policy"`
	}
	require.NoError(t, xcfg.Decode([]byte(`health:
  - &defaults {lease_ms: &lease 200}
  - {<<: *defaults, checks: [{max_age_ms: *lease}]}
policy: {list_max_records: *lease, session_timeouts: {tcp: *lease}}`), &cfg))
	require.EqualValues(t, 200, cfg.Health[1].LeaseMs)
	require.EqualValues(t, 200, cfg.Health[1].Checks[0].MaxAgeMs)
	require.Equal(t, new(uint32(200)), cfg.Policy.SessionTimeouts.TCP)
	for _, field := range []string{"unknown: 1", "lease_ms: 2.5", "checks: [{port: 80.5}]", "checks: [{port: 80}]", "checks: [{address: 192.0.2.1}]", "checks: [{all_reals: true}]"} {
		require.Error(t, xcfg.Decode([]byte("health: [{<<: {"+field+"}}]"), &cfg))
	}
	for _, field := range []string{"lease_ms: 2.5", "checks: [{retries: 1.5}]", "checks: [{max_age_ms: 20.5}]", "checks: [{attempt_timeout_ms: 2.5}]"} {
		err := xcfg.Decode([]byte("instance_id: 0\nhealth: [{"+field+"}]"), l3b.DefaultConfig())
		require.ErrorContains(t, err, "expected integer field", field)
	}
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
	current, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
	require.NoError(t, err)
	_, err = client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: current.Page.Accepted.Token})
	require.NoError(t, err)
	require.Equal(t, retiring, readPolicyExport(t, client, name))
}

func readPolicyExport(t *testing.T, client pb.L3BServiceClient, name string) []byte {
	ctx := t.Context()
	t.Helper()
	var body, cursor []byte
	for range 4 {
		response, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name, Cursor: cursor})
		require.NoError(t, err)
		require.LessOrEqual(t, proto.Size(response), 4096)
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

func checkActiveExport(t *testing.T, config *l3b.Config, dataplane *nativetest.Dataplane) (pb.L3BServiceClient, string, []byte) {
	t.Helper()
	connection, publisher := startConfiguredGateway(t, config, dataplane)
	client := pb.NewL3BServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		require.EqualValues(t, 30000, grant.ValidForMs)
		return grant.Permit
	}
	var err error
	var parent *pb.CreateServiceResponse
	for _, name := range []string{"a", "b", "parent"} {
		parent, err = client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: permit(pb.Kind_KIND_SERVICE, name)})
		require.NoError(t, err)
		_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
		require.NoError(t, err)
	}
	page, err := client.ListServices(ctx, &pb.ListServicesRequest{})
	require.NoError(t, err)
	require.Len(t, page.Page.Members, 1)
	page, err = client.ListServices(ctx, &pb.ListServicesRequest{Cursor: page.Page.NextCursor, Limit: 1234})
	require.NoError(t, err)
	require.Len(t, page.Page.Members, 2)
	require.True(t, page.Page.Complete)
	_, err = client.ListServices(ctx, &pb.ListServicesRequest{Limit: 1235})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(128))
	service.SessionTimeouts = &pb.SessionTimeouts{TcpTimeWait: new(uint32(3))}
	for idx := range 16 {
		service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, byte(idx + 2)}}, Metadata: new(strings.Repeat("a", 255))})
	}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name)})
	require.NoError(t, err)
	read := func(client pb.L3BServiceClient) []byte {
		t.Helper()
		return readPolicyExport(t, client, service.Name)
	}
	body := read(client)
	snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
	require.NoError(t, err)
	continuation := snapshot.Page.NextCursor
	direct := &pb.GetVirtualServiceRequest{Name: service.Name, Cursor: continuation}
	part, err := publisher.GetVirtualService(ctx, direct)
	require.NoError(t, err)
	require.NotEmpty(t, part.Page.Chunk)
	part.Page.Chunk[0] ^= 1
	again, err := publisher.GetVirtualService(ctx, direct)
	require.NoError(t, err)
	require.Equal(t, body[again.Page.Offset:], again.Page.Chunk)
	require.NotEmpty(t, continuation)
	require.LessOrEqual(t, len(continuation), 1024)
	refused := func(reader pb.L3BServiceClient, name string, cursor []byte, want codes.Code) {
		t.Helper()
		result, err := reader.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name, Cursor: cursor})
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
	wrong, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: service.Name, Cursor: continuation})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Nil(t, wrong)
	stored, _, _, err := pb.DecodeVirtualServiceExport(body)
	require.NoError(t, err)
	require.Equal(t, new(uint32(0)), stored.SessionTimeouts.TcpSyn)
	require.EqualValues(t, 7, stored.SessionTimeouts.GetTcpEstablished())
	require.EqualValues(t, 3, stored.SessionTimeouts.GetTcpTimeWait())
	request := &pb.UpdateVirtualServiceRequest{Vs: proto.CloneOf(service), ExpectedToken: created.Accepted.Token}
	request.Vs.SessionTimeouts.Tcp = new(uint32(7))
	request.Vs.SessionTimeouts.TcpSyn = new(uint32(0))
	equal, err := client.UpdateVirtualService(ctx, request)
	require.NoError(t, err)
	require.True(t, proto.Equal(created.Accepted, equal.Accepted))
	for idx := range 16 {
		request.Vs.Reals.Members = append(request.Vs.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, byte(idx + 32)}}, Metadata: new(strings.Repeat("b", 255))})
	}
	_, err = client.UpdateVirtualService(ctx, request)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Equal(t, body, read(client))
	other := proto.CloneOf(service)
	other.Name = "other"
	other.Key.Vip[3]++
	other.Reals = &pb.RealList{Members: other.Reals.GetMembers()[:1]}
	second, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: other, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, other.Name)})
	require.NoError(t, err)
	refused(client, other.Name, continuation, codes.Aborted)
	bindings := &pb.BindingList{Members: []*pb.ObjectRef{{Name: service.Name, Incarnation: created.Accepted.Incarnation}, {Name: other.Name, Incarnation: second.Accepted.Incarnation}, {Name: "third", Incarnation: []byte{1}}}}
	create := &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "edge", Services: serviceLinks(bindings.Members)}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "edge")}
	_, err = client.CreateModuleConfig(ctx, create)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	replacement := proto.CloneOf(create.Config)
	create.Config.Services = checkedService(t, client, service.Parent, bindings.Members[:2]...)
	module, err := client.CreateModuleConfig(ctx, create)
	require.NoError(t, err)
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: replacement, ExpectedToken: module.Accepted.Token})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	retained, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "edge"})
	require.NoError(t, err)
	require.True(t, proto.Equal(module.Accepted, retained.Page.Accepted))
	config.Policy.ModuleMaxBindings = new(uint32(2))
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	current, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "parent"})
	require.NoError(t, err)
	require.True(t, proto.Equal(parent.Accepted, current.Page.Accepted))
	for _, entry := range generation.Objects() {
		if entry.Type == "l3b_session_table" {
			table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
			table.Table.Head.Load().KeyCursor = 3
		}
	}
	first, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name})
	require.NoError(t, err)
	require.Empty(t, first.Page.Records)
	require.NotEmpty(t, first.Page.NextCursor)
	last, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Cursor: first.Page.NextCursor})
	require.NoError(t, err)
	require.True(t, last.Page.Complete)
	require.Equal(t, body, read(client))
	request.Vs = service
	replay, err := client.UpdateVirtualService(ctx, request)
	require.NoError(t, err)
	require.True(t, proto.Equal(created.Accepted, replay.Accepted))
	active, slots, states, err := pb.DecodeVirtualServiceExport(body)
	require.NoError(t, err)
	active.Retiring = true
	retiring, err := pb.EncodeVirtualServiceExport(active, slots, states)
	require.NoError(t, err)
	config.Policy.ConfigMaxExportBytes = new(uint32(len(retiring)))
	config.Policy.SessionTimeouts.TCP = new(uint32(123))
	query := &pb.GetServiceStatusRequest{Name: "parent"}
	before, err := client.GetServiceStatus(ctx, query)
	require.NoError(t, err)
	require.NotEmpty(t, before.Page.Cohort)
	continued, err := client.GetVirtualService(ctx, direct)
	require.NoError(t, err)
	require.True(t, proto.Equal(again, continued))
	damaged := append([]byte(nil), continuation...)
	damaged[len(damaged)-1] ^= 1
	refused(client, service.Name, damaged, codes.InvalidArgument)
	require.Equal(t, body, read(client))
	after, err := client.GetServiceStatus(ctx, query)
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
	ref := &pb.PolicyRef{Source: "test", Key: "allow"}
	deny := &pb.PolicyBinding{PolicyRef: ref, Revision: "missing:18446744073709551615", DenyAll: new(true)}
	body, err := pb.EncodeServiceExport(&pb.ServiceState{Name: "parent", PolicyRef: ref, Policy: deny, PolicyToken: make([]byte, 32)})
	require.NoError(t, err)
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Policy.ConfigMaxExportBytes = new(uint32(len(body)))
	conn, _ := startConfiguredGateway(t, config, dp)
	client := pb.NewL3BServiceClient(conn)
	ctx := t.Context()
	grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "parent"})
	require.NoError(t, err)
	longer := &pb.PolicyRef{Source: ref.Source, Key: ref.Key + "x"}
	create := &pb.CreateServiceRequest{Name: "parent", PolicyRef: longer, Permit: grant.Permit}
	_, err = client.CreateService(ctx, create)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	create.PolicyRef = ref
	parent, err := client.CreateService(ctx, create)
	require.NoError(t, err)
	apply := &pb.ApplyServicePolicyRequest{
		Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token,
		Policy: &pb.PolicyBinding{PolicyRef: ref, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}},
	}
	pass, err := client.ApplyServicePolicy(ctx, apply)
	require.NoError(t, err)
	_, err = client.UpdateService(ctx, &pb.UpdateServiceRequest{Name: "parent", ExpectedToken: parent.Accepted.Token, PolicyRef: longer})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	apply.Policy, apply.ExpectedPolicyToken = deny, pass.PolicyToken
	blocked, err := client.ApplyServicePolicy(ctx, apply)
	require.NoError(t, err)
	require.NotEqual(t, pass.PolicyToken, blocked.PolicyToken)
	current, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "parent"})
	require.NoError(t, err)
	require.EqualValues(t, len(body), current.Page.TotalBytes)
	state, err := pb.DecodeServiceState(current.Page.Chunk)
	require.NoError(t, err)
	require.True(t, proto.Equal(deny, state.Policy))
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
	client := pb.NewL3BServiceClient(connection)
	ctx := t.Context()
	ref := &pb.PolicyRef{Source: "test", Key: "shared"}
	create := func(name string) *pb.ApplyServicePolicyRequest {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
		require.NoError(t, err)
		parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: grant.Permit, PolicyRef: ref})
		require.NoError(t, err)
		return &pb.ApplyServicePolicyRequest{
			Service:       &pb.ObjectRef{Name: name, Incarnation: parent.Accepted.Incarnation},
			ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: ref, Revision: "1"},
		}
	}
	a, b := create("a"), create("b")
	rule := &aclpb.Rule{
		Kind:          aclpb.RuleKind_RULE_KIND_L4,
		Sources4:      []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}},
		Destinations4: []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}},
		SrcPortRanges: []*filterpb.PortRange{{To: 65535}},
		Transports:    []*aclpb.Transport{{Protocol: &aclpb.Transport_Udp{Udp: &aclpb.Udp{}}}},
		Actions:       []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}},
	}
	for idx := uint32(1); idx < 1600; idx += 2 {
		rule.DstPortRanges = append(rule.DstPortRanges, &filterpb.PortRange{From: idx, To: idx})
	}
	a.Policy.Rules = []*aclpb.Rule{rule}
	applied, err := client.ApplyServicePolicy(ctx, a)
	require.NoError(t, err)
	b.Policy.DenyAll = new(true)
	before, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "b"})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, b)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	after, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "b"})
	require.NoError(t, err)
	require.True(t, proto.Equal(before, after))

	first, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "a"})
	require.NoError(t, err)
	require.NotEmpty(t, first.Page.NextCursor)
	workers, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "a", Limit: 1})
	require.NoError(t, err)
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
	a.ExpectedPolicyToken = applied.PolicyToken
	a.Policy.Revision = "2"
	rule.DstPortRanges[0] = &filterpb.PortRange{From: 2, To: 2}
	second, err := client.ApplyServicePolicy(ctx, a)
	require.NoError(t, err)
	require.Positive(t, atomic.LoadUint64(&active.CpObject.Entity.ConfigItem.Refcnt))
	require.Equal(t, applied.PolicyToken, active.PolicyToken[:])
	_, err = client.ApplyServicePolicy(ctx, b)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	current, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "a"})
	require.NoError(t, err)
	require.True(t, proto.Equal(first.Page.Accepted, current.Page.Accepted))
	require.Equal(t, first.Page.TotalBytes, current.Page.TotalBytes)
	_, err = client.GetService(ctx, &pb.GetServiceRequest{Name: "a", Cursor: first.Page.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	_, err = client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "a", Limit: 1, Cursor: cursor})
	require.Equal(t, codes.Aborted, status.Code(err))

	retained, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer retained.Release()
	_, err = client.ApplyServicePolicy(ctx, b)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	generation.Release()
	a.ExpectedPolicyToken = second.PolicyToken
	a.Policy.Revision = "3"
	third, err := client.ApplyServicePolicy(ctx, a)
	require.NoError(t, err)
	b.Policy.Revision = "2"
	_, err = client.ApplyServicePolicy(ctx, b)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	// Overlap a packet in the inherited root with one using the new classifier.
	older, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer older.Release()
	a.ExpectedPolicyToken, a.Policy.Revision = third.PolicyToken, "4"
	fourth, err := client.ApplyServicePolicy(ctx, a)
	require.NoError(t, err)
	b.Policy.Revision = "3"
	_, err = client.ApplyServicePolicy(ctx, b)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	newer, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer newer.Release()
	require.NotSame(t, older.Gen, newer.Gen)
	older.Release()
	a.ExpectedPolicyToken, a.Policy.Revision = fourth.PolicyToken, "5"
	_, err = client.ApplyServicePolicy(ctx, a)
	require.NoError(t, err)
	accepted, err := client.ApplyServicePolicy(ctx, b)
	require.NoError(t, err, "the newer reader must not retain revision 3")
	b.ExpectedPolicyToken = accepted.PolicyToken
	b.Policy.Revision = "4"
	_, err = client.ApplyServicePolicy(ctx, b)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
