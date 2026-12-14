package l3boperator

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
)

type snapshotSwitch struct{ change func() }

func (s snapshotSwitch) Read([]byte) (int, error) {
	s.change()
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
		got, err := ReadServicesSnapshot(r, int64(len(a)), 4096, 1)
		require.NoError(t, err)
		require.EqualValues(t, 1, got.Version)
		require.NotEqual(t, current, a, "do not publish the completed but superseded read")
	}
}

func TestRouteSnapshotABA(t *testing.T) {
	first := WithdrawalID{"192.0.2.7/32", 1, 1}
	second := WithdrawalID{first.VIP, 1, 2}
	c := NewRouteController(first.VIP)
	var log []RouteCommand
	step := func(in RouteInput) {
		t.Helper()
		in.Owner = 1
		require.NoError(t, c.Step(in, func(cmd RouteCommand) error {
			log = append(log, cmd)
			return nil
		}))
	}
	step(RouteInput{Now: 1, Generation: 1, Admitted: true})
	step(RouteInput{Now: 2, Confirmed: &first})
	step(RouteInput{Now: 3, Ready: &RouteReady{first, 1, 1, 3, 10}})
	step(RouteInput{Now: 4, Generation: 2, Planned: true})
	step(RouteInput{Now: 5, Generation: 2, BlockPublished: true})
	step(RouteInput{Now: 6, Generation: 3, Admitted: true, Confirmed: &first})
	step(RouteInput{Now: 7, Confirmed: &second})
	step(RouteInput{Now: 8, Ready: &RouteReady{second, 3, 9, 6, 20}})
	step(RouteInput{Now: 9, Ready: &RouteReady{second, 1, 10, 9, 20}})
	step(RouteInput{Now: 10, Generation: 2, BlockPublished: true})
	step(RouteInput{Now: 11, Ready: &RouteReady{second, 3, 2, 11, 20}})
	require.Equal(t, []RouteCommand{
		{WithdrawalID: first, Action: "withdraw"},
		{first, "announce", 1, 10},
		{WithdrawalID: second, Action: "withdraw"},
		{WithdrawalID: second, Action: "withdraw"},
		{second, "announce", 2, 20},
	}, log)
}

func TestRouteUnavailableRPCAtExpiry(t *testing.T) {
	id := WithdrawalID{"192.0.2.7/32", 1, 1}
	c := NewRouteController(id.VIP)
	var log []RouteCommand
	send := func(cmd RouteCommand) error {
		log = append(log, cmd)
		return nil
	}
	require.NoError(t, c.Step(RouteInput{Owner: 1, Now: 1, Generation: 1, Admitted: true}, send))
	require.NoError(t, c.Step(RouteInput{Owner: 1, Now: 2, Confirmed: &id}, send))
	require.NoError(t, c.Step(RouteInput{Owner: 1, Now: 3, Ready: &RouteReady{id, 1, 1, 3, 5}}, send))
	_, err := ReadServingTarget(t.Context(), unavailableProjection{}, VIPService{
		VIP: netip.MustParseAddr("192.0.2.7"), Module: "m", VirtualServices: []string{"vs"},
	})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, c.Step(RouteInput{Owner: 1, Now: 4}, send))
	require.Len(t, log, 2)
	require.NoError(t, c.Step(RouteInput{Owner: 1, Now: 5}, send))
	require.Len(t, log, 3)
	require.Equal(t, RouteCommand{WithdrawalID: WithdrawalID{id.VIP, 1, 2}, Action: "withdraw"}, log[2])
}

type unavailableProjection struct{ pb.L3BServiceClient }

func (unavailableProjection) GetModuleConfig(context.Context, *pb.GetModuleConfigRequest, ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	return nil, status.Error(codes.Unavailable, "no module readback")
}

func TestRouteSerialExhaustion(t *testing.T) {
	c := NewRouteController("192.0.2.7/32")
	c.id.Owner, c.id.Serial, c.until = 1, ^uint64(0), 5
	var log []RouteCommand
	err := c.Step(RouteInput{Owner: 1, Now: 5}, func(cmd RouteCommand) error {
		log = append(log, cmd)
		return nil
	})
	require.Empty(t, log, "never reuse a withdrawal ID in the exhausted epoch")
	require.Error(t, err)
}
