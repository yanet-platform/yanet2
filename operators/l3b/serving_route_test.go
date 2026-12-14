package l3boperator_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func TestServingToRouteOutput(t *testing.T) {
	const vip = "192.0.2.7/32"
	const ms = time.Millisecond
	w1 := op.WithdrawalID{vip, 1, 1}
	w2 := op.WithdrawalID{vip, 1, 2}
	w3 := op.WithdrawalID{vip, 1, 3}
	target := servingFixture()
	c := op.NewRouteController(vip)
	var log []op.RouteCommand
	step := func(at uint64, in op.RouteInput) {
		t.Helper()
		in.Owner = 1
		in.Now = time.Duration(at) * ms
		require.NoError(t, c.Step(in, func(cmd op.RouteCommand) error {
			log = append(log, cmd)
			return nil
		}))
	}
	poll := func(at uint64, id op.WithdrawalID, generation uint64, fault string) {
		t.Helper()
		client := &servingClient{t: t, target: target, fault: fault}
		deadline, err := op.CheckServing(t.Context(), client, target, func() uint64 { return at })
		if fault != "valid" {
			require.ErrorIs(t, err, op.ErrIncomplete)
			step(at, op.RouteInput{})
			return
		}
		require.NoError(t, err)
		require.Equal(t, 4, client.modules)
		require.Equal(t, 2, client.virtual)
		step(at, op.RouteInput{Ready: &op.RouteReady{
			WithdrawalID: id,
			Generation:   generation,
			Sequence:     at,
			Issued:       time.Duration(at) * ms,
			Until:        time.Duration(min(at+5, deadline)) * ms,
		}})
	}
	step(1, op.RouteInput{Generation: 1, Admitted: true})
	step(2, op.RouteInput{Confirmed: &w1})
	poll(3, w1, 1, "valid")
	poll(4, w1, 1, "valid")
	poll(5, w1, 1, "mixed VS")
	poll(6, w1, 1, "mixed module")
	poll(8, w1, 1, "new cohort")
	require.Len(t, log, 3)
	poll(9, w1, 1, "missing end")
	require.Equal(t, op.RouteCommand{WithdrawalID: w2, Action: "withdraw"}, log[3])
	poll(10, w2, 1, "valid") // Delivery did not confirm withdrawal.
	step(11, op.RouteInput{Confirmed: &w2})
	poll(12, w2, 1, "missing real")
	poll(13, w2, 1, "valid")
	step(14, op.RouteInput{Generation: 2, Planned: true})
	poll(15, w2, 1, "valid")
	require.Len(t, log, 6)
	step(16, op.RouteInput{Generation: 2, BlockPublished: true})
	step(17, op.RouteInput{Confirmed: &w3})
	poll(18, w3, 2, "valid")
	target.Publication = []byte("readmitted")
	step(19, op.RouteInput{Generation: 3, Admitted: true})
	poll(20, w3, 1, "valid")
	poll(21, w3, 3, "valid")
	require.Equal(t, []op.RouteCommand{
		{WithdrawalID: w1, Action: "withdraw"},
		{w1, "announce", 3, 8 * ms},
		{w1, "renew", 4, 9 * ms},
		{WithdrawalID: w2, Action: "withdraw"},
		{WithdrawalID: w2, Action: "withdraw"},
		{w2, "announce", 13, 18 * ms},
		{WithdrawalID: w3, Action: "withdraw"},
		{w3, "announce", 21, 26 * ms},
	}, log)
}
