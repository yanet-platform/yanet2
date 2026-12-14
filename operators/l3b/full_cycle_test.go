package l3boperator_test

import (
	"context"
	"io"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type snapshotSwitch struct{ change func() }

func (m snapshotSwitch) Read([]byte) (int, error) {
	m.change()
	return 0, io.EOF
}

func TestFullSnapshotChangesAtEOF(t *testing.T) {
	const a = "version: 1\nservices: [{vip: 192.0.2.7, module: m, virtual_services: [vs]}]\n"
	for _, replacement := range []string{
		"version: 2\nservices: []\n",
		strings.Replace(a, "version: 1", "version: 3", 1),
		strings.Replace(a, "[vs]", "[xy]", 1),
	} {
		current := a
		r := io.MultiReader(strings.NewReader(a), snapshotSwitch{func() { current = replacement }})
		got, err := op.ReadServicesSnapshot(r, int64(len(a)), 4096, 1)
		require.NoError(t, err)
		require.EqualValues(t, 1, got.Version)
		require.NotEqual(t, current, a, "do not publish the completed but superseded read")
	}
}

func TestRouteSnapshotABA(t *testing.T) {
	first := op.WithdrawalID{"192.0.2.7/32", 1, 1}
	second := op.WithdrawalID{first.VIP, 1, 2}
	c := op.NewRouteController(first.VIP)
	var log []op.RouteCommand
	step := func(in op.RouteInput) {
		t.Helper()
		in.Owner = 1
		require.NoError(t, c.Step(in, func(cmd op.RouteCommand) error {
			log = append(log, cmd)
			return nil
		}))
	}
	step(op.RouteInput{Now: 1, Generation: 1, Admitted: true})
	step(op.RouteInput{Now: 2, Confirmed: &first})
	step(op.RouteInput{Now: 3, Ready: &op.RouteReady{first, 1, 1, 3, 10}})
	step(op.RouteInput{Now: 4, Generation: 2, Planned: true})
	step(op.RouteInput{Now: 5, Generation: 2, BlockPublished: true})
	step(op.RouteInput{Now: 6, Generation: 3, Admitted: true, Confirmed: &first})
	step(op.RouteInput{Now: 7, Confirmed: &second})
	step(op.RouteInput{Now: 8, Ready: &op.RouteReady{second, 3, 9, 6, 20}})
	step(op.RouteInput{Now: 9, Ready: &op.RouteReady{second, 1, 10, 9, 20}})
	step(op.RouteInput{Now: 10, Generation: 2, BlockPublished: true})
	step(op.RouteInput{Now: 11, Ready: &op.RouteReady{second, 3, 2, 11, 20}})
	require.Equal(t, []op.RouteCommand{
		{WithdrawalID: first, Action: "withdraw"},
		{first, "announce", 1, 10},
		{WithdrawalID: second, Action: "withdraw"},
		{WithdrawalID: second, Action: "withdraw"},
		{second, "announce", 2, 20},
	}, log)
}

func TestRouteUnavailableRPCAtExpiry(t *testing.T) {
	id := op.WithdrawalID{"192.0.2.7/32", 1, 1}
	c := op.NewRouteController(id.VIP)
	var log []op.RouteCommand
	send := func(cmd op.RouteCommand) error {
		log = append(log, cmd)
		return nil
	}
	require.NoError(t, c.Step(op.RouteInput{Owner: 1, Now: 1, Generation: 1, Admitted: true}, send))
	require.NoError(t, c.Step(op.RouteInput{Owner: 1, Now: 2, Confirmed: &id}, send))
	require.NoError(t, c.Step(op.RouteInput{Owner: 1, Now: 3, Ready: &op.RouteReady{id, 1, 1, 3, 5}}, send))
	_, err := op.ReadServingTarget(t.Context(), unavailableProjection{}, op.VIPService{
		VIP: netip.MustParseAddr("192.0.2.7"), Module: "m", VirtualServices: []string{"vs"},
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, c.Step(op.RouteInput{Owner: 1, Now: 4}, send))
	require.Len(t, log, 2)
	require.NoError(t, c.Step(op.RouteInput{Owner: 1, Now: 5}, send))
	require.Len(t, log, 3)
	require.Equal(t, op.RouteCommand{WithdrawalID: op.WithdrawalID{id.VIP, 1, 2}, Action: "withdraw"}, log[2])
}

type unavailableProjection struct{ pb.L3BServiceClient }

func (unavailableProjection) GetModuleConfig(context.Context, *pb.GetModuleConfigRequest, ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	return nil, status.Error(codes.Unavailable, "no module readback")
}

func TestRouteSerialExhaustion(t *testing.T) {
	c := op.ResumeRouteController(op.WithdrawalID{VIP: "192.0.2.7/32", Owner: 1, Serial: ^uint64(0)}, 5)
	var log []op.RouteCommand
	err := c.Step(op.RouteInput{Owner: 1, Now: 5}, func(cmd op.RouteCommand) error {
		log = append(log, cmd)
		return nil
	})
	require.Empty(t, log, "never reuse a withdrawal ID in the exhausted epoch")
	require.Error(t, err)
}
