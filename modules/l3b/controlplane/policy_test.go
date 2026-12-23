package l3b_test

import (
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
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
	for _, policy := range []string{"{}", "{session_timeouts: null}", "{session_timeouts: {tcp: null}}"} {
		_, err := decode(policy)
		require.NoError(t, err)
	}
	for _, policy := range []string{"{unknown: 4}", "{unknown: null}", "{session_timeouts: {tcp_syn_ack: 0}}", "{session_timeouts: {tcp: 3.5}}", "{session_timeouts: {tcp: -1}}", "{session_timeouts: {tcp: 4294967296}}", "{list_default_records: 2, list_max_records: 1}", "{list_max_scan_steps: 0}", "{module_max_bindings: 0}", "{config_max_export_bytes: 0}", "{read_max_response_bytes: 1}", "{create_permit_lifetime_ms: 0}"} {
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
	for _, field := range []string{"unknown: 1", "lease_ms: 2.5"} {
		require.Error(t, xcfg.Decode([]byte("health: [{<<: {"+field+"}}]"), &cfg))
	}
	for _, field := range []string{"lease_ms: 2.5", "checks: [{port: 80.5}]", "checks: [{retries: 1.5}]", "checks: [{max_age_ms: 20.5}]", "checks: [{attempt_timeout_ms: 2.5}]"} {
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
	var publisher *l3b.ModulePublisher
	factory := func(owner *agent.Agent, options ...cpconfig.UpdateOption) l3b.BackendV2 {
		require.NoError(t, dataplane.UseAllocatorMapping(owner.Instance))
		require.NoError(t, cpconfig.UpdateModules(owner.Instance, nil, options...))
		publisher = l3b.NewModulePublisher(owner, options...)
		return publisher
	}
	connection := startConfiguredGateway(t, config, pb.L3BService_ServiceDesc.ServiceName,
		l3b.WithV2Backend(factory), l3b.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver)),
	)
	client := pb.NewL3BServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		require.EqualValues(t, 30000, grant.ValidForMs)
		return grant.Permit
	}
	var parent *pb.CreateServiceResponse
	for _, name := range []string{"a", "b", "parent"} {
		parent, err = client.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit(pb.Kind_KIND_SERVICE, name)})
		require.NoError(t, err)
	}
	page, err := client.ListServices(ctx, &pb.ListServicesRequest{})
	require.NoError(t, err)
	require.Len(t, page.Page.Members, 1)
	page, err = client.ListServices(ctx, &pb.ListServicesRequest{Cursor: page.Page.End.NextCursor, Limit: 1234})
	require.NoError(t, err)
	require.Len(t, page.Page.Members, 2)
	require.True(t, page.Page.End.Complete)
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
	inventory, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION}})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.Nil(t, inventory)
	requestReals := &pb.ListRealsRequest{Scope: &pb.ListScope{Service: service.Parent}, Limit: 1234, Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION, pb.Include_INCLUDE_RUNTIME}}
	count := 0
	for count < len(service.Reals.Members) {
		realPage, err := client.ListReals(ctx, requestReals)
		require.NoError(t, err)
		require.Len(t, realPage.Rows, 2)
		require.LessOrEqual(t, proto.Size(realPage), 4096)
		count += len(realPage.Rows)
		require.Equal(t, count == len(service.Reals.Members), realPage.End.Complete)
		requestReals.Cursor = realPage.End.NextCursor
	}
	_, err = client.ListReals(ctx, &pb.ListRealsRequest{Limit: 1235})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	read := func(client pb.L3BServiceClient) []byte {
		t.Helper()
		var body, cursor []byte
		for range 4 {
			response, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name, Cursor: cursor})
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
	other.Name = strings.Repeat("x", 240)
	other.Key.Vip[3]++
	other.Reals.Members = nil
	for i := range 30 {
		other.Reals.Members = append(other.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, byte(i + 1)}}})
	}
	second, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: other, InitialSessionSlots: new(uint32(64)), Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, other.Name)})
	require.NoError(t, err)
	refused(client, other.Name, continuation, codes.Aborted)
	bindings := &pb.BindingList{Members: []*pb.ObjectRef{{Name: service.Name, Incarnation: created.Accepted.Incarnation}, {Name: other.Name, Incarnation: second.Accepted.Incarnation}, {Name: "third", Incarnation: []byte{1}}}}
	create := &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "edge", Bindings: bindings}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "edge")}
	_, err = client.CreateModuleConfig(ctx, create)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	replacement := proto.CloneOf(create.Config)
	bindings.Members = bindings.Members[:2]
	module, err := client.CreateModuleConfig(ctx, create)
	require.NoError(t, err)
	_, err = client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: replacement, ExpectedToken: module.Accepted.Token})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))

	// The long VS name is charged once per staged request, but only once in the export.
	readOther := func() ([]pb.AcceptedRealState, []byte) {
		t.Helper()
		snapshot, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: other.Name})
		require.NoError(t, err)
		require.True(t, snapshot.Page.Complete)
		_, _, rows, err := pb.DecodeVirtualServiceExport(snapshot.Page.Chunk)
		require.NoError(t, err)
		return rows, snapshot.Page.Accepted.Token
	}
	queued, token := readOther()
	pending := &pb.StageRealRequest{
		Module: "edge", ModuleIncarnation: module.Accepted.Incarnation,
		Name: other.Name, ExpectedToken: token, Target: &pb.SetState{Enabled: new(true)},
	}
	accepted := 0
	for _, row := range queued {
		pending.Target.Real = row.Real
		_, err = client.StageReal(ctx, pending)
		if err != nil {
			require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
			break
		}
		accepted++
	}
	require.Positive(t, accepted)
	require.Less(t, accepted, len(queued))
	_, err = client.FlushReals(ctx, &pb.FlushRealsRequest{})
	require.NoError(t, err)
	flushed, token := readOther()
	require.Len(t, flushed, len(queued))
	for i, row := range flushed {
		require.Equal(t, i < accepted, row.AdminEnabled != nil && *row.AdminEnabled)
	}
	pending.ExpectedToken = token
	_, err = client.StageReal(ctx, pending)
	require.NoError(t, err)

	config.Policy.ModuleMaxBindings = new(uint32(1))
	_, err = l3b.NewL3BModule(config)
	require.ErrorContains(t, err, "module binding budget exceeded")
	retained, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "edge"})
	require.NoError(t, err)
	require.True(t, proto.Equal(module.Accepted, retained.Page.Accepted))
	config.Policy.ModuleMaxBindings = new(uint32(2))
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	for _, entry := range generation.Objects() {
		if !strings.HasPrefix(entry.Name, "group-") {
			continue
		}
		record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		saved := record.MutationToken
		record.MutationToken = [32]byte{}
		failed, attachErr := l3b.NewL3BModule(config)
		record.MutationToken = saved
		require.ErrorContains(t, attachErr, "incomplete inventory")
		require.Nil(t, failed)
		current, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "parent"})
		require.NoError(t, err)
		require.True(t, proto.Equal(parent.Accepted, current.Page.Accepted))
		break
	}
	for _, entry := range generation.Objects() {
		if entry.Type == "l3b_session_table" {
			table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
			table.Table.Head.Load().KeyCursor = 3
		}
	}
	first, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name})
	require.NoError(t, err)
	require.Equal(t, *config.Policy.ListMaxScanSteps, first.Page.ScanBudget)
	require.Empty(t, first.Page.Batches[0].Records)
	require.NotEmpty(t, first.Page.End.NextCursor)
	last, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Cursor: first.Page.End.NextCursor})
	require.NoError(t, err)
	require.Equal(t, *config.Policy.ListMaxScanSteps, last.Page.ScanBudget)
	require.True(t, last.Page.End.Complete)
	config.Policy.ConfigMaxExportBytes = new(uint32(len(body) - 1))
	failed, err := l3b.NewL3BModule(config)
	require.ErrorContains(t, err, "incompatible with export budget")
	require.Nil(t, failed)
	require.Equal(t, body, read(client))
	request.Vs = service
	replay, err := client.UpdateVirtualService(ctx, request)
	require.NoError(t, err)
	require.True(t, proto.Equal(created.Accepted, replay.Accepted))
	config.Policy.ConfigMaxExportBytes = new(uint32(len(body)))
	config.Policy.SessionTimeouts.TCP = new(uint32(123))
	query := &pb.GetServiceStatusRequest{Name: "parent"}
	before, err := client.GetServiceStatus(ctx, query)
	require.NoError(t, err)
	require.NotEmpty(t, before.Page.Cohort)
	successor := startConfiguredGateway(t, config, pb.L3BService_ServiceDesc.ServiceName)
	next := pb.NewL3BServiceClient(successor)
	refused(next, service.Name, continuation, codes.Aborted)
	damaged := append([]byte(nil), continuation...)
	damaged[len(damaged)-1] ^= 1
	refused(next, service.Name, damaged, codes.InvalidArgument)
	require.Equal(t, body, read(next))
	_, _, states, err := pb.DecodeVirtualServiceExport(body)
	require.NoError(t, err)
	currentVS, err := next.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
	require.NoError(t, err)
	stage := &pb.StageRealRequest{
		Module: "edge", ModuleIncarnation: module.Accepted.Incarnation,
		Name: service.Name, ExpectedToken: currentVS.Page.Accepted.Token,
		Target: &pb.SetState{Real: states[0].Real, Enabled: new(true)},
		Weight: new(uint32(128)),
	}
	_, err = next.StageReal(ctx, stage)
	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	_, err = next.FlushReals(ctx, &pb.FlushRealsRequest{})
	require.NoError(t, err)
	require.Equal(t, body, read(next))
	after, err := next.GetServiceStatus(ctx, query)
	require.NoError(t, err)
	require.NotEqual(t, before.Page.AcceptedToken, after.Page.AcceptedToken)
	require.Equal(t, before.Page.Cohort, after.Page.Cohort)
	require.Equal(t, before.Page.Workers[0].WorkerId, after.Page.Workers[0].WorkerId)
}
