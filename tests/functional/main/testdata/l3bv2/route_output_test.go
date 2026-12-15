package guest_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func checkRouteOutput(t *testing.T, ctx context.Context, conn *grpc.ClientConn, planned bool) {
	t.Helper()
	client := pb.NewL3BServiceClient(conn)
	const vip = "198.51.100.10/32"
	w1 := op.WithdrawalID{VIP: vip, Owner: 1, Serial: 1}
	w2 := op.WithdrawalID{VIP: vip, Owner: 1, Serial: 2}
	controller := op.NewRouteController(vip)
	var log []op.RouteCommand
	clock := func() uint64 {
		now, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		return now
	}
	now := func() time.Duration { return time.Duration(clock()) * time.Millisecond }
	step := func(in op.RouteInput) {
		t.Helper()
		in.Owner = 1
		in.Now = now()
		require.NoError(t, controller.Step(in, func(cmd op.RouteCommand) error {
			log = append(log, cmd)
			return nil
		}))
	}
	step(op.RouteInput{Generation: 1, Admitted: true})
	require.Equal(t, []op.RouteCommand{{WithdrawalID: w1, Action: "withdraw"}}, log)
	step(op.RouteInput{Confirmed: &w1})
	barrier := now()
	var target op.ServingTarget
	var deadline uint64
	// WLC may publish between reads. All retries share one deadline.
	cycle, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		select {
		case <-cycle.Done():
			t.Fatal(cycle.Err())
		case <-time.After(20 * time.Millisecond):
		}
		m, err := client.GetModuleConfigStatus(cycle, &pb.GetModuleConfigStatusRequest{Name: "l3b_0"})
		require.NoError(t, err)
		v, err := client.GetVirtualServiceStatus(cycle, &pb.GetVirtualServiceStatusRequest{Name: "l3b-svc"})
		require.NoError(t, err)
		p := v.GetPage()
		require.True(t, p.GetEnd().GetComplete())
		require.Len(t, p.Reals, 1)
		target = op.ServingTarget{
			Module:      m.Page.Object,
			ModuleToken: m.Page.AcceptedToken,
			Publication: m.Page.TargetPublication,
			Services: []op.ServingVS{{
				Ref:        p.Vs,
				Parent:     p.Parent,
				Token:      p.AcceptedToken,
				Activation: p.VsState.HealthActivationId,
				Scheduler:  pb.Scheduler_SCHEDULER_WLC,
				Reals:      []*pb.RealRef{p.Reals[0].Real},
			}},
		}
		deadline, err = op.CheckServing(cycle, client, target, clock)
		if err == nil {
			break
		}
	}
	issued := now()
	require.NoError(t, cycle.Err())
	require.Greater(t, issued, barrier)
	ready := &op.RouteReady{
		WithdrawalID: w1,
		Generation:   1,
		Sequence:     1,
		Issued:       issued,
		Until:        time.Duration(deadline) * time.Millisecond,
	}
	require.Greater(t, ready.Until, issued)
	step(op.RouteInput{Ready: ready})
	require.Len(t, log, 2)
	if planned {
		step(op.RouteInput{Generation: 2, Planned: true})
		require.Len(t, log, 2)
		checkVIPExclusion(t, ctx, client, false)
		require.Less(t, now(), ready.Until, "expiry would mask planned withdrawal")
		step(op.RouteInput{Generation: 2, BlockPublished: true})
	} else {
		require.NoError(t, conn.Close())
		until, err := op.CheckServing(ctx, client, target, clock)
		require.NoError(t, ctx.Err())
		require.Contains(t, []codes.Code{codes.Canceled, codes.Unavailable}, status.Code(err))
		require.Zero(t, until)
		require.Less(t, now(), ready.Until, "expiry would mask connection loss")
		step(op.RouteInput{Emergency: err != nil})
	}
	step(op.RouteInput{Ready: ready})
	step(op.RouteInput{Confirmed: &w2})
	step(op.RouteInput{Ready: ready})
	require.Equal(t, []op.RouteCommand{
		{WithdrawalID: w1, Action: "withdraw"},
		{WithdrawalID: w1, Action: "announce", Ready: 1, Until: ready.Until},
		{WithdrawalID: w2, Action: "withdraw"},
		{WithdrawalID: w2, Action: "withdraw"},
	}, log)
}
