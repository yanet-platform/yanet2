//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"context"
	"crypto/tls"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_Gateway_L3BOffPageReadiness verifies that the first page follows the
// only eligible real on the second page through expiry, renewal and takeover.
func Test_Gateway_L3BOffPageReadiness(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	check := l3b.HealthCheck{Address: "192.0.2.2", ID: "http", Retries: new(uint8(0)), MaxAgeMs: 1500}
	assignment := l3b.HealthAssignment{
		ID: "edge-checks", Username: "route-operator", VS: "edge", Revision: "r1",
		ClockDomain: domain, LeaseMs: 30_000, Checks: []l3b.HealthCheck{check},
	}
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.Policy.ListMaxScanSteps = new(uint32(1))
	config.Policy.ReadMaxResponseBytes = new(uint32(4096))
	config.Health = []l3b.HealthAssignment{assignment}
	authority := tlscert.NewCA(t)
	certificate := authority.IssueClient(t, assignment.Username).Certificate
	attach := func(initial bool) pb.L3BServiceClient {
		t.Helper()
		delivery := cpconfig.WithDelivery(dataplane.Deliver)
		module, err := l3b.NewL3BModule(config, l3b.WithIdentityResolver(bundle.L3BIdentity), l3b.WithUpdateOptions(delivery))
		require.NoError(t, err)
		if initial {
			require.NoError(t, dataplane.UseAllocatorMapping(module.NativeAgent().Instance))
			require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
		}
		settings := gateway.DefaultConfig()
		settings.Auth = newX509AuthConfig(t, authority)
		address := startX509Gateway(t, authority, settings, gateway.WithBuiltinService(module))
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: authority.Pool(), Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
		})))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, connection.Close()) })
		return pb.NewL3BServiceClient(connection)
	}
	client := attach(true)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	service := &pb.VirtualService{
		Name:            assignment.VS,
		Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
		Key:             &pb.VsKey{Vip: []byte{192, 0, 2, 20}},
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
		MaxSessionSlots: new(uint32(1024)),
		Reals: &pb.RealList{Members: []*pb.Real{
			{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}},
			{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}}},
		}},
	}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	read := func(cursor []byte, ready bool) *pb.VsStatusPage {
		t.Helper()
		response, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{
			Name: ref.Name, Incarnation: ref.Incarnation, Limit: 1, Cursor: cursor,
		})
		require.NoError(t, err)
		require.LessOrEqual(t, proto.Size(response), 4096)
		page := response.Page
		require.True(t, proto.Equal(ref, page.Vs))
		require.True(t, proto.Equal(service.Parent, page.Parent))
		require.Len(t, page.Reals, 1)
		require.Equal(t, len(cursor) != 0, page.End.Complete)
		require.Equal(t, page.End.Complete, len(page.End.NextCursor) == 0)
		require.NotEmpty(t, page.VsState.Publication)
		require.Equal(t, page.VsState.Publication, page.Reals[0].Publication)
		for _, scope := range []pb.ReadinessScope{pb.ReadinessScope_READINESS_SCOPE_SELECTION, pb.ReadinessScope_READINESS_SCOPE_SERVING} {
			found := false
			for _, group := range page.VsState.Readiness {
				if group.Scope == scope {
					require.False(t, found)
					found = true
					require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
					require.Equal(t, page.VsState.Publication, group.Provenance)
					require.Equal(t, &ready, group.Ready, scope.String())
				}
			}
			require.True(t, found, scope.String())
		}
		return page
	}
	initial := read(nil, false)
	real := read(initial.End.NextCursor, false).Reals[0].Real
	require.True(t, proto.Equal(service.Reals.Members[1].Key, real.Key))
	enabled, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
		Name: ref.Name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetState{{Real: real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	before := read(nil, false)
	require.Equal(t, enabled.Accepted.Token, before.AcceptedToken)
	activation := before.VsState.HealthActivationId
	require.NotEmpty(t, activation)
	stream, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: activation})
	require.NoError(t, err)
	header := &pb.HealthContext{
		AssignmentId: []byte(assignment.ID), ActivationId: activation, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte(assignment.Revision),
	}
	now := func() uint64 {
		t.Helper()
		value, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return value
	}
	probe := func(id string) *pb.CheckerEvidence {
		started := now()
		return &pb.CheckerEvidence{Vs: ref, Real: real, CheckerId: []byte(check.ID), ProbeId: []byte(id),
			Success: new(true), ProbeStartedMs: started, ProbeCompletedMs: started}
	}
	// A cursor issued before health publication must still observe live state.
	verify := func(first *pb.VsStatusPage, cursor []byte, deadline uint64) {
		t.Helper()
		require.True(t, proto.Equal(initial.Reals[0].Real, first.Reals[0].Real))
		require.False(t, first.Reals[0].AdminEnabled)
		require.Equal(t, new(false), first.Reals[0].EffectiveEnabled)
		require.Equal(t, new(uint32(0)), first.Reals[0].SelectorWeight)
		last := read(cursor, deadline != 0)
		require.Equal(t, first.AcceptedToken, last.AcceptedToken)
		require.Equal(t, first.VsState.HealthActivationId, last.VsState.HealthActivationId)
		row := last.Reals[0]
		require.True(t, proto.Equal(real, row.Real))
		require.True(t, row.AdminEnabled)
		require.Equal(t, new(deadline != 0), row.HealthEligible)
		require.Equal(t, new(deadline != 0), row.EffectiveEnabled)
		require.Equal(t, deadline != 0, row.GetSelectorWeight() > 0)
		require.Equal(t, deadline, row.GetDeadlineMs())
	}
	firstProbe := probe("first")
	_, err = client.SubmitHealthView(ctx, &pb.SubmitHealthViewRequest{Context: header, Checks: []*pb.CheckerEvidence{firstProbe}})
	require.NoError(t, err)
	deadline := firstProbe.ProbeStartedMs + uint64(check.MaxAgeMs)
	active := read(nil, true)
	require.Equal(t, before.AcceptedToken, active.AcceptedToken)
	verify(active, before.End.NextCursor, deadline)
	if current := now(); current < deadline {
		time.Sleep(time.Duration(deadline-current) * time.Millisecond)
	}
	require.GreaterOrEqual(t, now(), deadline)
	expired := read(nil, false)
	require.Equal(t, active.AcceptedToken, expired.AcceptedToken)
	require.Equal(t, active.VsState.Publication, expired.VsState.Publication)
	verify(expired, active.End.NextCursor, 0)
	header.Seq = 2
	secondProbe := probe("second")
	_, err = client.SubmitHealthDelta(ctx, &pb.SubmitHealthDeltaRequest{Context: header, Checks: []*pb.CheckerEvidence{secondProbe}})
	require.NoError(t, err)
	deadline = secondProbe.ProbeStartedMs + uint64(check.MaxAgeMs)
	renewed := read(nil, true)
	require.Equal(t, before.AcceptedToken, renewed.AcceptedToken)
	verify(renewed, expired.End.NextCursor, deadline)

	// The successor must not inherit evidence even while the old probe is fresh.
	previous := client
	client = attach(false)
	response, err := previous.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, response)
	response, err = client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Cursor: renewed.End.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Nil(t, response)
	recovered := read(nil, false)
	require.NotEmpty(t, recovered.AcceptedToken)
	require.NotEqual(t, renewed.AcceptedToken, recovered.AcceptedToken)
	require.NotEmpty(t, recovered.VsState.HealthActivationId)
	require.NotEqual(t, activation, recovered.VsState.HealthActivationId)
	verify(recovered, recovered.End.NextCursor, 0)
	require.Less(t, now(), deadline, "probe expired before takeover was observed")
}
