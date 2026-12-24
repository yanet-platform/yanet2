package guest_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	l3boperator "github.com/yanet-platform/yanet2/operators/l3b"
)

func checkTrafficServing(t *testing.T, ctx context.Context, client pb.L3BServiceClient, p *pb.VsStatusPage, mode pb.Scheduler, want bool) {
	t.Helper()
	require.True(t, p.GetEnd().GetComplete())
	require.Len(t, p.Reals, 1)
	require.Equal(t, "l3b-svc", p.GetVs().GetName())
	require.Equal(t, mode, p.GetVsState().GetWlc().GetMode())
	require.NotEmpty(t, p.VsState.HealthActivationId)
	require.Equal(t, &want, p.Reals[0].EffectiveEnabled)
	if mode == pb.Scheduler_SCHEDULER_WLC && want {
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, p.VsState.Wlc.Freshness)
		require.NotEmpty(t, p.VsState.Wlc.ConfirmationId)
	}
	m, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "l3b_0"})
	require.NoError(t, err)
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, m.GetPage().GetAdoption())
	require.Equal(t, p.VsState.Publication, m.Page.TargetPublication)
	target := l3boperator.ServingTarget{
		Module:      m.Page.Object,
		ModuleToken: m.Page.AcceptedToken,
		Publication: m.Page.TargetPublication,
		Services: []l3boperator.ServingVS{{
			Ref:        p.Vs,
			Parent:     p.Parent,
			Token:      p.AcceptedToken,
			Activation: p.VsState.HealthActivationId,
			Scheduler:  mode,
			Reals:      []*pb.RealRef{p.Reals[0].Real},
		}},
	}
	now := func() uint64 {
		ms, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return ms
	}
	until, err := l3boperator.CheckServing(ctx, client, target, now)
	if want {
		require.NoError(t, err)
		require.Equal(t, p.Reals[0].GetDeadlineMs(), until)
		require.Greater(t, until, now())
		return
	}
	require.Error(t, err)
	_, rpcFailure := status.FromError(err)
	require.False(t, rpcFailure, "transport error cannot prove withdrawal: %v", err)
	require.Zero(t, until)
	// An unrelated publication change must not count as a successful negative case.
	last, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "l3b_0"})
	require.NoError(t, err)
	require.Equal(t, target.Publication, last.GetPage().GetTargetPublication())
	require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, last.GetPage().GetAdoption())
}
