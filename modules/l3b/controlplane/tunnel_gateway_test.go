//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func Test_L3B_TunnelFirstInsertFailure(t *testing.T) {
	for _, protocol := range []layers.IPProtocol{layers.IPProtocolTCP, layers.IPProtocolUDP} {
		t.Run(protocol.String(), func(t *testing.T) {
			dataplane, service, table := sessionPipeline(t, sessionConfig(), protocol)
			frame := nativeFrame(t, false, protocol, "10.0.0.1", "192.0.2.20", 12345, 80)
			front := table.Table.Head.Load()
			require.Zero(t, front.KeyCursor)
			func() {
				defer atomic.StoreUint32(&front.KeyCursor, 0)
				atomic.StoreUint32(&front.KeyCursor, front.IndexSize)
				result, err := dataplane.Round(0, 0, frame)
				require.NoError(t, err)
				require.Empty(t, result.Output)
				require.Len(t, result.Drop, 1)
				require.Equal(t, uint64(1), nativeServiceCounts(t, dataplane.Instance(), "pins")["session_insert"])
			}()
			require.NoError(t, service.UpdateRing([]uint32{1}))
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Equal(t, []byte{192, 0, 2, 2}, result.Output[0][30:34])
			require.EqualValues(t, 1, front.KeyCursor)
		})
	}
}

func Test_L3B_TunnelGatewayPin(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	assignment := l3b.HealthAssignment{ID: "checks", VS: "edge", ClockDomain: domain, Revision: "r1", LeaseMs: 30000}
	service := &pb.VirtualService{
		Name: assignment.VS, Key: &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Protocol: pb.Transport_TRANSPORT_TCP.Enum(), Port: new(uint32(80))},
		Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), Encapsulation: pb.Encapsulation_ENCAPSULATION_GRE.Enum(),
		SourceBaseIpv4: []byte{192, 0, 2, 30}, MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{},
	}
	for _, address := range []net.IP{{192, 0, 2, 1}, {192, 0, 2, 2}} {
		service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: address}})
		assignment.Checks = append(assignment.Checks, l3b.HealthCheck{Address: address.String(), ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 20000})
	}
	assignment.Checks[0].Retries = new(uint8(1))
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Health = []l3b.HealthAssignment{assignment}
	factory := func(owner *agent.Agent, options ...cpconfig.UpdateOption) l3b.BackendV2 {
		require.NoError(t, dataplane.UseAllocatorMapping(owner.Instance))
		require.NoError(t, cpconfig.UpdateModules(owner.Instance, nil, options...))
		publisher, err := l3b.NewHealthPublisher(owner, config.Health, options...)
		require.NoError(t, err)
		return publisher
	}
	connection := startConfiguredGateway(t, config, pb.L3BService_ServiceDesc.ServiceName,
		l3b.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver)),
		l3b.WithV2Backend(factory))
	client := pb.NewL3BServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	service.Parent = &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	state, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: service.Name})
	require.NoError(t, err)
	require.Len(t, state.Page.Reals, 2)
	first, second := state.Page.Reals[0].Real, state.Page.Reals[1].Real
	if !proto.Equal(first.Key, service.Reals.Members[0].Key) {
		first, second = second, first
	}
	token := created.Accepted.Token
	enable := func(real *pb.RealRef) {
		t.Helper()
		reply, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: service.Name, ExpectedToken: token, Targets: []*pb.SetState{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		token = reply.Accepted.Token
	}
	enable(first)
	open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: state.Page.VsState.HealthActivationId}
	stream, err := client.OpenHealthStream(ctx, open)
	require.NoError(t, err)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{
		AssignmentId: open.AssignmentId, ActivationId: open.ActivationId,
		StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte(assignment.Revision),
	}}
	for idx, real := range []*pb.RealRef{first, second} {
		view.Checks = append(view.Checks, &pb.CheckerEvidence{
			Vs: ref, Real: real, CheckerId: []byte("probe"), ProbeId: []byte{byte(idx + 1)},
			Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now,
		})
	}
	_, err = client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{ref}}}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	modules, err := client.ListModuleConfigs(ctx, &pb.ListModuleConfigsRequest{Include: []pb.Include{pb.Include_INCLUDE_CONFIGURATION}})
	require.NoError(t, err)
	require.Len(t, modules.Page.Members, 1)
	module := modules.Page.Members[0]
	require.Equal(t, "test", module.Name)
	require.Len(t, module.Configuration.GetModule().Services, 1)
	require.True(t, proto.Equal(service.Parent, module.Configuration.GetModule().Services[0]))
	announcements, err := client.ListServices(ctx, &pb.ListServicesRequest{Include: []pb.Include{pb.Include_INCLUDE_ANNOUNCEMENT}})
	require.NoError(t, err)
	require.Len(t, announcements.Page.Members, 1)
	observation := announcements.Page.Members[0].Observations
	require.Nil(t, observation.ActiveReals)
	require.Len(t, observation.VipStatus, 1)
	vip := observation.VipStatus[0]
	require.Equal(t, service.Key.Vip, vip.Vip)
	require.Nil(t, vip.Ready)
	require.Nil(t, vip.Announced)
	require.NotEmpty(t, vip.AnnouncementUnavailableReason)
	nativePipeline(t, dataplane)
	send := func(port uint16, real *pb.RealRef) []byte {
		t.Helper()
		frame := nativeFrame(t, false, layers.IPProtocolTCP, "10.0.0.1", "192.0.2.20", port, 80)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		output := result.Output[0]
		require.Len(t, output, len(frame)+24)
		require.Equal(t, real.Key.DestinationAddress, output[30:34])
		require.Equal(t, []byte{0, 0, 8, 0}, output[34:38])
		require.Equal(t, frame[14:], output[38:])
		return output
	}
	original := send(12345, first)
	enable(second)
	require.Equal(t, original, send(12345, first))
	weighted, err := client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{
		Name: service.Name, ExpectedToken: token, Targets: []*pb.SetWeight{{Real: first, Weight: new(uint32(0))}},
	})
	require.NoError(t, err)
	token = weighted.Accepted.Token
	inventory, err := client.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: ref}, Include: []pb.Include{pb.Include_INCLUDE_RUNTIME}})
	require.NoError(t, err)
	require.Len(t, inventory.Rows, 2)
	for _, row := range inventory.Rows {
		require.True(t, row.Runtime.GetAdminEnabled())
		require.True(t, row.Runtime.GetHealthEligible())
		require.True(t, row.Runtime.GetEffectiveEnabled())
		require.NotNil(t, row.Runtime.SchedulerEligible)
		require.Equal(t, proto.Equal(second, row.Real), *row.Runtime.SchedulerEligible)
		if proto.Equal(first, row.Real) {
			require.Equal(t, new(uint32(0)), row.Runtime.SelectorWeight)
		}
	}
	require.Equal(t, original, send(12345, first))
	send(12346, second)
	for _, fault := range []string{"stale token", "unknown mode", "unknown GRE extension", "invalid source"} {
		t.Run(fault, func(t *testing.T) {
			candidate := proto.CloneOf(service)
			candidate.Reals.Members = []*pb.Real{{Key: second.Key}}
			expectedToken, want := token, codes.InvalidArgument
			switch fault {
			case "stale token":
				expectedToken, want = created.Accepted.Token, codes.Aborted
			case "unknown mode":
				candidate.Encapsulation = pb.Encapsulation(999).Enum()
			case "unknown GRE extension":
				field := protowire.AppendTag(nil, 1000, protowire.BytesType)
				candidate.ProtoReflect().SetUnknown(protowire.AppendString(field, "gre_key=42"))
			case "invalid source":
				candidate.SourceBaseIpv4 = make([]byte, 4)
			}
			_, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: candidate, ExpectedToken: expectedToken})
			require.Equal(t, want, status.Code(err), err)
			current, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
			require.NoError(t, err)
			require.Equal(t, token, current.Page.Accepted.Token)
			_, _, states, err := pb.DecodeVirtualServiceExport(current.Page.Chunk)
			require.NoError(t, err)
			require.Len(t, states, 2)
			require.Equal(t, original, send(12345, first))
			sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Limit: 10})
			require.NoError(t, err)
			require.Len(t, sessions.Page.Batches[0].Records, 2)
			for _, record := range sessions.Page.Batches[0].Records {
				if record.Key.GetClientPort() == 12345 {
					require.True(t, proto.Equal(first, record.Real))
					return
				}
			}
			t.Fatal("original pin missing")
		})
	}
	readiness := func(ready *bool, count *uint32) *pb.Observations {
		t.Helper()
		groups, err := client.ListServices(ctx, &pb.ListServicesRequest{Include: []pb.Include{pb.Include_INCLUDE_READINESS}})
		require.NoError(t, err)
		require.Len(t, groups.Page.Members, 1)
		evidence := groups.Page.Members[0].Observations
		require.Len(t, evidence.VipStatus, 1)
		require.Equal(t, ready, evidence.VipStatus[0].Ready)
		require.Equal(t, count, evidence.ReadyVips)
		return evidence
	}
	healthy := readiness(new(true), new(uint32(1)))
	require.Equal(t, new(uint32(2)), healthy.HealthyReals)
	require.Equal(t, new(uint32(1)), healthy.ActiveReals)

	header := proto.CloneOf(view.Context)
	header.Seq++
	now, err = objectshm.MonotonicMillis()
	require.NoError(t, err)
	failed := proto.CloneOf(view).Checks
	for idx, check := range failed {
		check.ProbeId = []byte{byte(idx + 3)}
		check.Success = new(false)
		check.ProbeStartedMs, check.ProbeCompletedMs = now, now
	}
	_, err = client.SubmitHealthDelta(ctx, &pb.SubmitHealthDeltaRequest{Context: header, Checks: failed})
	require.NoError(t, err)
	partial := readiness(nil, nil)
	require.Nil(t, partial.HealthyReals)
	require.Nil(t, partial.ActiveReals)
	inventory, err = client.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: ref}, Include: []pb.Include{pb.Include_INCLUDE_RUNTIME}})
	require.NoError(t, err)
	require.Len(t, inventory.Rows, 2)
	for _, row := range inventory.Rows {
		if proto.Equal(first, row.Real) {
			require.Equal(t, new(true), row.Runtime.HealthEligible)
			continue
		}
		require.True(t, proto.Equal(second, row.Real))
		require.Nil(t, row.Runtime.HealthEligible)
		require.Nil(t, row.Runtime.EffectiveEnabled)
		require.Nil(t, row.Runtime.DeadlineMs)
		require.True(t, slices.ContainsFunc(row.Observations.Unavailable, func(gap *pb.ObservationGap) bool {
			return gap.Field == "runtime.health_eligible"
		}))
	}

	header.Seq += 2
	_, err = client.HeartbeatHealth(ctx, &pb.HeartbeatHealthRequest{Context: header})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	unknown := readiness(nil, nil)
	require.Contains(t, unknown.VipStatus[0].ReadinessReasons, service.Name+": no active reals (evidence unavailable)")
	for _, include := range [][]pb.Include{
		{pb.Include_INCLUDE_READINESS},
		{pb.Include_INCLUDE_READINESS, pb.Include_INCLUDE_RUNTIME},
	} {
		readyRows, err := client.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: ref}, Include: include})
		require.NoError(t, err)
		require.Len(t, readyRows.Rows, 2)
		for _, row := range readyRows.Rows {
			require.Nil(t, row.Configuration)
			require.NotNil(t, row.Runtime)
			require.Equal(t, pb.PolicyState_POLICY_STATE_UNKNOWN, row.Observations.Policy)
			require.True(t, slices.ContainsFunc(row.Observations.Unavailable, func(gap *pb.ObservationGap) bool {
				return gap.Field == "runtime.health_eligible" && gap.Projection == include[len(include)-1]
			}))
		}
	}
	stale, err := client.ListReals(ctx, &pb.ListRealsRequest{Scope: &pb.ListScope{Vs: ref}, Include: []pb.Include{pb.Include_INCLUDE_RUNTIME}})
	require.NoError(t, err)
	require.Len(t, stale.Rows, 2)
	for _, row := range stale.Rows {
		require.Nil(t, row.Runtime.HealthEligible)
		require.Nil(t, row.Runtime.EffectiveEnabled)
		require.Nil(t, row.Runtime.DeadlineMs)
		if proto.Equal(second, row.Real) {
			require.Nil(t, row.Runtime.SelectorWeight)
		}
	}
	sibling := proto.CloneOf(service)
	sibling.Name = "sibling"
	sibling.Key.Port = new(uint32(81))
	sibling.Scheduler = pb.Scheduler_SCHEDULER_WLC.Enum()
	_, err = client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: sibling, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, sibling.Name), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	readiness(new(false), new(uint32(0)))
	services, err := client.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: service.Parent, Include: []pb.Include{pb.Include_INCLUDE_READINESS}})
	require.NoError(t, err)
	require.Len(t, services.Page.Members, 2)
	require.Equal(t, new(uint32(0)), services.Page.Members[1].Observations.ActiveReals)
}

func Test_L3B_TunnelUnsupportedDocuments(t *testing.T) {
	require.NoError(t, protojson.Unmarshal([]byte(`{"encapsulation":"ENCAPSULATION_GRE"}`), &pb.VirtualService{}))
	for _, document := range []string{
		`{"encapsulation":"ENCAPSULATION_NAT"}`,
		`{"encapsulation":"ENCAPSULATION_GRE","gre_key":42}`,
		`{"encapsulation":"ENCAPSULATION_GRE","gre_checksum":true}`,
		`{"encapsulation":"ENCAPSULATION_GRE","gre_sequence":1}`,
	} {
		require.Error(t, protojson.Unmarshal([]byte(document), &pb.VirtualService{}), document)
	}
}
