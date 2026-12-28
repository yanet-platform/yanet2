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

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_Gateway_L3BOffPageReadiness verifies that the first page follows the
// only eligible real on the second page through expiry and renewal.
func Test_Gateway_L3BOffPageReadiness(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.Policy.ListMaxScanSteps = new(uint32(1))
	config.Policy.ReadMaxResponseBytes = new(uint32(4096))
	authority := tlscert.NewCA(t)
	certificate := authority.IssueClient(t, "route-operator").Certificate
	attach := func() *pb.L3bServiceClient {
		t.Helper()
		delivery := cpconfig.WithDelivery(dataplane.Deliver)
		module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery))
		require.NoError(t, err)
		dataplane.BindModule(t, module)
		service := struct{ gateway.Service }{module}
		require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
		settings := gateway.DefaultConfig()
		settings.Auth = newX509AuthConfig(t, authority)
		address := startX509Gateway(t, authority, settings, gateway.WithService(service))
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs: authority.Pool(), Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
		})))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, connection.Close()) })
		return registeredL3BClient(t, connection)
	}
	client := attach()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	service := &pb.VirtualServiceT{
		Name:            "edge",
		Parent:          &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation},
		Key:             &pb.VsKeyT{Vip: []byte{192, 0, 2, 20}},
		SourceBaseIpv4:  []byte{192, 0, 2, 30},
		Scheduler:       new(pb.SchedulerHash),
		MaxSessionSlots: new(uint32(1024)),
		Reals: &pb.RealListT{Members: []*pb.RealT{
			{AssignmentId: make([]byte, 32), Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 1}}},
			{AssignmentId: make([]byte, 32), Key: &pb.RealKeyT{DestinationAddress: []byte{192, 0, 2, 2}}},
		}},
	}
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: permit(pb.KindVirtualService, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	read := func(cursor []byte, ready bool) *pb.VsStatusPageT {
		t.Helper()
		response, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{
			Name: ref.Name, Incarnation: ref.Incarnation, Limit: 1, Cursor: cursor,
		})
		require.NoError(t, err)
		require.LessOrEqual(t, pb.Size(response), 4096)
		page := response.Page
		require.True(t, pb.Equal(ref, page.Vs))
		require.True(t, pb.Equal(service.Parent, page.Parent))
		require.Len(t, page.Reals, 1)
		require.Equal(t, len(cursor) != 0, page.End.Complete)
		require.Equal(t, page.End.Complete, len(page.End.NextCursor) == 0)
		require.NotEmpty(t, page.VsState.Publication)
		require.Equal(t, page.VsState.Publication, page.Reals[0].Publication)
		for _, scope := range []pb.ReadinessScope{pb.ReadinessScopeSelection, pb.ReadinessScopeServing, pb.ReadinessScopeSession} {
			found := false
			for _, group := range page.VsState.Readiness {
				if group.Scope == scope {
					require.False(t, found)
					found = true
					require.Equal(t, pb.AvailabilityAvailable, group.Availability)
					require.Equal(t, page.VsState.Publication, group.Provenance)
					require.Equal(t, new(ready || scope == pb.ReadinessScopeSession), group.Ready, scope.String())
				}
			}
			require.True(t, found, scope.String())
		}
		return page
	}
	initial := read(nil, false)
	real := read(initial.End.NextCursor, false).Reals[0].Real
	require.True(t, pb.Equal(service.Reals.Members[1].Key, real.Key))
	enabled, err := pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
		Name: ref.Name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetStateT{{Real: real, Enabled: new(true)}},
	})
	require.NoError(t, err)
	stale := &pb.UpdateRealServerStateRequestT{
		Name: ref.Name, ExpectedToken: created.Accepted.Token, Targets: []*pb.SetStateT{{Real: real, Enabled: new(false)}},
	}
	_, err = pb.Call(ctx, client.UpdateRealServerState, stale)
	require.Equal(t, codes.Aborted, status.Code(err))
	stale.Targets = append(stale.Targets, &pb.SetStateT{Real: real, Enabled: new(true)})
	_, err = pb.Call(ctx, client.UpdateRealServerState, stale)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	before := read(nil, false)
	require.Equal(t, enabled.Accepted.Token, before.AcceptedToken)
	now := func() uint64 {
		t.Helper()
		value, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return value
	}
	// A cursor issued before health publication must still observe live state.
	verify := func(first *pb.VsStatusPageT, cursor []byte, deadline uint64) {
		t.Helper()
		require.True(t, pb.Equal(initial.Reals[0].Real, first.Reals[0].Real))
		require.False(t, first.Reals[0].AdminEnabled)
		require.Equal(t, new(false), first.Reals[0].EffectiveEnabled)
		require.Equal(t, new(uint32(0)), first.Reals[0].SelectorWeight)
		last := read(cursor, deadline != 0)
		require.Equal(t, first.AcceptedToken, last.AcceptedToken)
		row := last.Reals[0]
		require.True(t, pb.Equal(real, row.Real))
		require.True(t, row.AdminEnabled)
		require.Equal(t, new(deadline != 0), row.HealthEligible)
		require.Equal(t, new(deadline != 0), row.EffectiveEnabled)
		require.Equal(t, deadline != 0, pb.Value(row.SelectorWeight) > 0)
		require.Equal(t, deadline, pb.Value(row.DeadlineMs))
	}
	const workerStart = 4_000_000_000_000
	require.NoError(t, dataplane.SetTime(time.UnixMilli(workerStart)))
	deadline := now() + 1500
	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{0, deadline}, 1, 1))
	active := read(nil, true)
	require.Equal(t, before.AcceptedToken, active.AcceptedToken)
	verify(active, before.End.NextCursor, deadline)
	require.NoError(t, dataplane.SetTime(time.UnixMilli(workerStart+1500)))
	require.Less(t, now(), deadline)
	expired := read(nil, false)
	require.Equal(t, active.AcceptedToken, expired.AcceptedToken)
	require.Equal(t, active.VsState.Publication, expired.VsState.Publication)
	verify(expired, active.End.NextCursor, 0)
	deadline = now() + 3000
	applyBatch(t, client, gatewayBatch(t, client, ref, []uint64{0, deadline}, 1, 1))
	renewed := read(nil, true)
	require.Equal(t, before.AcceptedToken, renewed.AcceptedToken)
	verify(renewed, expired.End.NextCursor, deadline)

	require.NoError(t, dataplane.SetTime(time.UnixMilli(0)))
	unavailable := read(renewed.End.NextCursor, false).Reals[0]
	require.True(t, pb.Equal(real, unavailable.Real))
	require.Equal(t, pb.AvailabilityUnavailable, unavailable.Health)
	require.Nil(t, unavailable.HealthEligible)
	require.Nil(t, unavailable.EffectiveEnabled)
	require.Nil(t, unavailable.SelectorWeight)
	require.Nil(t, unavailable.DeadlineMs)
}
