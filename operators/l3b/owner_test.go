package l3boperator_test

import (
	"testing"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func TestRestartRejectsBufferedReady(t *testing.T) {
	const vip = "192.0.2.7/32"
	old, next := op.WithdrawalID{vip, 1, 1}, op.WithdrawalID{vip, 2, 1}
	c := op.NewRouteController(vip)
	step := func(in op.RouteInput, want op.RouteCommand) {
		t.Helper()
		var got []op.RouteCommand
		err := c.Step(in, func(cmd op.RouteCommand) error { got = append(got, cmd); return nil })
		if err != nil || len(got) > 1 || (len(got) == 0) != (want.Action == "") || len(got) == 1 && got[0] != want {
			t.Fatalf("%+v: got %v, %v, want %+v", in, got, err, want)
		}
	}
	none := op.RouteCommand{}
	step(op.RouteInput{Now: 1, Owner: 1, Generation: 7, Admitted: true}, op.RouteCommand{WithdrawalID: old, Action: "withdraw"})
	step(op.RouteInput{Now: 2, Owner: 1, Confirmed: &old}, none)
	buffered := op.RouteReady{old, 7, 10, 3, 20}
	step(op.RouteInput{Now: 3, Owner: 1, Ready: &buffered}, op.RouteCommand{old, "announce", 10, 20})
	c = op.NewRouteController(vip)
	step(op.RouteInput{Now: 4, Owner: 2}, op.RouteCommand{WithdrawalID: next, Action: "withdraw"})
	step(op.RouteInput{Now: 5, Owner: 2, Confirmed: &next}, none)
	step(op.RouteInput{Now: 6, Owner: 2, Generation: 7, Admitted: true}, none)
	step(op.RouteInput{Now: 7, Owner: 2, Ready: &buffered}, none)
	buffered.Issued = 8
	step(op.RouteInput{Now: 8, Owner: 2, Ready: &buffered}, none)
	step(op.RouteInput{Now: 9, Owner: 2, Ready: &op.RouteReady{next, 7, 1, 9, 21}}, op.RouteCommand{next, "announce", 1, 21})
}

func TestRouteOwnerDelayedReady(t *testing.T) {
	const vip = "192.0.2.7/32"
	old := op.WithdrawalID{vip, 1, 1}
	next := op.WithdrawalID{vip, 2, 1}
	for _, tc := range []struct {
		name string
		in   op.RouteInput
		want string
	}{
		{"old sender", op.RouteInput{Owner: 1, Now: 9, Ready: &op.RouteReady{old, 7, 99, 8, 20}}, ""},
		{"old withdrawal ID", op.RouteInput{Owner: 2, Now: 9, Ready: &op.RouteReady{old, 7, 99, 8, 20}}, ""},
		{"issued before confirmation", op.RouteInput{Owner: 2, Now: 9, Ready: &op.RouteReady{next, 7, 1, 5, 20}}, ""},
		{"issued at confirmation", op.RouteInput{Owner: 2, Now: 9, Ready: &op.RouteReady{next, 7, 1, 6, 20}}, ""},
		{"expired on arrival", op.RouteInput{Owner: 2, Now: 9, Ready: &op.RouteReady{next, 7, 1, 7, 9}}, ""},
		{"wrong generation", op.RouteInput{Owner: 2, Now: 9, Ready: &op.RouteReady{next, 6, 1, 7, 20}}, ""},
		{"fresh Ready with retained admission", op.RouteInput{Owner: 2, Now: 9, Ready: &op.RouteReady{next, 7, 1, 7, 20}}, "announce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := op.NewRouteController(vip)
			step := func(in op.RouteInput, want string) {
				t.Helper()
				var got op.RouteCommand
				err := c.Step(in, func(cmd op.RouteCommand) error {
					if got.Action != "" {
						t.Fatal("multiple commands")
					}
					got = cmd
					return nil
				})
				if err != nil || got.Action != want || (want != "" && got.Owner != in.Owner) {
					t.Fatalf("at %v: got %+v, %v, want %q", in.Now, got, err, want)
				}
			}
			step(op.RouteInput{Now: 1, Owner: 1, Generation: 7, Admitted: true}, "withdraw")
			step(op.RouteInput{Now: 2, Owner: 1, Confirmed: &old}, "")
			step(op.RouteInput{Now: 3, Owner: 1, Ready: &op.RouteReady{old, 7, 10, 3, 20}}, "announce")
			step(op.RouteInput{Now: 4, Owner: 2, Confirmed: &next}, "withdraw")
			step(op.RouteInput{Now: 5, Owner: 2, Confirmed: &old}, "withdraw")
			step(op.RouteInput{Now: 6, Owner: 2, Confirmed: &next}, "")
			step(tc.in, tc.want)
		})
	}
}

// Replaying admission must not turn a Ready issued before revalidation into a fresh decision.
func TestOwnerRevalidationBarrier(t *testing.T) {
	id := op.WithdrawalID{"192.0.2.7/32", 2, 1}
	c := op.NewRouteController(id.VIP)
	for _, in := range []op.RouteInput{
		{Now: 1, Owner: 1, Generation: 7, Admitted: true},
		{Now: 2, Owner: 2},
		{Now: 3, Owner: 2, Confirmed: &id},
		{Now: 5, Owner: 2, Generation: 7, Admitted: true},
		{Now: 6, Owner: 2, Ready: &op.RouteReady{id, 7, 1, 4, 20}},
	} {
		if err := c.Step(in, func(cmd op.RouteCommand) error {
			if cmd.Action != "withdraw" {
				t.Fatalf("accepted Ready older than the new owner's admission: %+v", cmd)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
