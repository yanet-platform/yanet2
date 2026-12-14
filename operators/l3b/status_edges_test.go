package l3boperator_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type interruptedRead struct {
	*servingClient
	changeIntent func()
}

func (m interruptedRead) GetVirtualServiceStatus(ctx context.Context, req *pb.GetVirtualServiceStatusRequest, opts ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	r, err := m.servingClient.GetVirtualServiceStatus(ctx, req, opts...)
	if err != nil || len(req.Cursor) == 0 {
		return r, err
	}
	switch m.fault {
	case "other VS":
		r.Page.Vs = &pb.ObjectRef{Name: "other", Incarnation: req.Incarnation}
	case "recreated VS":
		r.Page.Vs = &pb.ObjectRef{Name: req.Name, Incarnation: []byte("new")}
	case "missing deadline":
		r.Page.Reals[0].DeadlineMs = nil
	case "connection lost":
		return nil, status.Error(codes.Unavailable, "O16 interrupted")
	case "new intent":
		m.changeIntent()
	}
	return r, nil
}

func (m interruptedRead) GetModuleConfigStatus(ctx context.Context, req *pb.GetModuleConfigStatusRequest, opts ...grpc.CallOption) (*pb.GetModuleConfigStatusResponse, error) {
	r, err := m.servingClient.GetModuleConfigStatus(ctx, req, opts...)
	if err != nil || m.modules != 4 {
		return r, err
	}
	switch m.fault {
	case "replacement worker":
		r.Page.Workers[0].WorkerId = []byte("replacement")
	case "missing worker":
		r.Page.Workers = nil
	case "worker publication missing":
		r.Page.Workers[0].Publication = nil
	case "final read timeout":
		return nil, status.Error(codes.DeadlineExceeded, "O17 interrupted")
	}
	return r, nil
}

func TestServingInterruptedRead(t *testing.T) {
	for _, fault := range []string{"other VS", "recreated VS", "missing deadline", "replacement worker", "missing worker", "worker publication missing", "connection lost", "final read timeout"} {
		t.Run(fault, func(t *testing.T) {
			target := servingFixture()
			client := interruptedRead{servingClient: &servingClient{t: t, target: target, fault: fault}}
			until, err := op.CheckServing(t.Context(), client, target, func() uint64 { return 41 })
			require.Zero(t, until)
			switch fault {
			case "connection lost":
				require.Equal(t, codes.Unavailable, status.Code(err))
			case "final read timeout":
				require.Equal(t, codes.DeadlineExceeded, status.Code(err))
			default:
				require.ErrorIs(t, err, op.ErrIncomplete)
			}
		})
	}
}

func TestIntentChangesDuringRead(t *testing.T) {
	target := servingFixture()
	id := op.WithdrawalID{"192.0.2.7/32", 1, 1}
	c := op.NewRouteController(id.VIP)
	var log []op.RouteCommand
	send := func(cmd op.RouteCommand) error {
		log = append(log, cmd)
		return nil
	}
	require.NoError(t, c.Step(op.RouteInput{Now: 1, Owner: 1, Generation: 1, Admitted: true}, send))
	require.NoError(t, c.Step(op.RouteInput{Now: 2, Owner: 1, Confirmed: &id}, send))
	client := interruptedRead{
		servingClient: &servingClient{t: t, target: target, fault: "new intent"},
		changeIntent: func() {
			require.NoError(t, c.Step(op.RouteInput{Now: 4, Owner: 1, Generation: 2, Planned: true}, send))
			require.NoError(t, c.Step(op.RouteInput{Now: 5, Owner: 1, Generation: 3, Admitted: true}, send))
		},
	}
	until, err := op.CheckServing(t.Context(), client, target, func() uint64 { return 6 })
	require.NoError(t, err)
	require.EqualValues(t, 42, until)
	// An unchanged CP publication does not certify the new intent.
	r := op.RouteReady{id, 1, 1, 6, 10}
	require.NoError(t, c.Step(op.RouteInput{Now: 6, Owner: 1, Ready: &r}, send))
	require.Equal(t, []op.RouteCommand{{WithdrawalID: id, Action: "withdraw"}}, log)
}

// Regression target: a clock rollback must not turn old evidence into a renewal.
func TestRouteTimeRegression(t *testing.T) {
	id := op.WithdrawalID{"192.0.2.7/32", 1, 1}
	c := op.NewRouteController(id.VIP)
	var log []op.RouteCommand
	send := func(cmd op.RouteCommand) error {
		log = append(log, cmd)
		return nil
	}
	for _, in := range []op.RouteInput{
		{Now: 1, Owner: 1, Generation: 1, Admitted: true},
		{Now: 2, Owner: 1, Confirmed: &id},
		{Now: 8, Owner: 1, Ready: &op.RouteReady{id, 1, 1, 8, 12}},
	} {
		require.NoError(t, c.Step(in, send))
	}
	require.Len(t, log, 2)
	require.Equal(t, "announce", log[1].Action)
	require.NoError(t, c.Step(op.RouteInput{Now: 5, Owner: 1, Ready: &op.RouteReady{id, 1, 2, 5, 7}}, send))
	require.Len(t, log, 3)
	for _, cmd := range log[2:] {
		require.Equal(t, "withdraw", cmd.Action)
	}
}
