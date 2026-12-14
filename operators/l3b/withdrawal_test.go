package l3boperator_test

import (
	"errors"
	"testing"
	"time"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

func TestRouteControllerBoundaries(t *testing.T) {
	const vip = "192.0.2.7/32"
	w1 := op.WithdrawalID{vip, 1, 1}
	w2 := op.WithdrawalID{vip, 1, 2}
	w3 := op.WithdrawalID{vip, 2, 1}
	ready := func(id op.WithdrawalID, generation uint64, at time.Duration) *op.RouteReady {
		return &op.RouteReady{id, generation, uint64(at), at, 20}
	}
	failed := errors.New("delivery failed")
	type event struct {
		in   op.RouteInput
		want string
		id   op.WithdrawalID
		err  error
	}
	for name, events := range map[string][]event{
		"lease expires before block publication": {
			{op.RouteInput{Now: 20, Generation: 2, Planned: true}, "withdraw", w2, nil},
			{op.RouteInput{Now: 21, Generation: 2, BlockPublished: true, Confirmed: &w1}, "withdraw", w2, nil},
			{in: op.RouteInput{Now: 22, Confirmed: &w2}},
		},
		"lease expiry wins over fresh admission": {
			{op.RouteInput{Now: 20, Generation: 2, Admitted: true, Ready: &op.RouteReady{w1, 2, 20, 20, 40}}, "withdraw", w2, nil},
			{op.RouteInput{Now: 21, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{op.RouteInput{Now: 22, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{in: op.RouteInput{Now: 23, Owner: 2, Confirmed: &w3}},
			{in: op.RouteInput{Now: 24, Owner: 2, Ready: &op.RouteReady{w3, 2, 24, 23, 40}}},
			{op.RouteInput{Now: 25, Owner: 2, Ready: &op.RouteReady{w3, 2, 25, 25, 40}}, "announce", w3, nil},
		},
		"emergency and matching confirmation": {
			{op.RouteInput{Now: 4, Emergency: true, Confirmed: &w1}, "withdraw", w2, nil},
			{in: op.RouteInput{Now: 5, Emergency: true, Confirmed: &w2, Ready: ready(w2, 1, 5)}},
			{in: op.RouteInput{Now: 6, Emergency: true}},
			{in: op.RouteInput{Now: 7, Ready: ready(w2, 1, 6)}},
			{op.RouteInput{Now: 8, Ready: ready(w2, 1, 8)}, "announce", w2, nil},
		},
		"duplicate plan and sticky block": {
			{in: op.RouteInput{Now: 4, Generation: 2, Planned: true}},
			{in: op.RouteInput{Now: 5, Generation: 2, Planned: true, Ready: ready(w1, 1, 5)}},
			{op.RouteInput{Now: 6, Generation: 2, BlockPublished: true}, "withdraw", w2, nil},
			{in: op.RouteInput{Now: 7, Generation: 2, Planned: true, Confirmed: &w2}},
			{in: op.RouteInput{Now: 8, Generation: 2, BlockPublished: true}},
			{in: op.RouteInput{Now: 9, Generation: 2, Admitted: true, Ready: ready(w2, 2, 9)}},
			{in: op.RouteInput{Now: 10, Generation: 3, Admitted: true}},
			{in: op.RouteInput{Now: 11, Ready: ready(w2, 2, 11)}},
			{op.RouteInput{Now: 12, Generation: 2, Planned: true, Ready: ready(w2, 3, 12)}, "announce", w2, nil},
		},
		"delivery error and failed withdrawal": {
			{op.RouteInput{Now: 4, Ready: ready(w1, 1, 4)}, "renew", w1, failed},
			{op.RouteInput{Now: 5, Ready: ready(w1, 1, 5)}, "withdraw", w2, failed},
			{op.RouteInput{Now: 6, Confirmed: &w2}, "withdraw", w2, nil},
			{in: op.RouteInput{Now: 7, Confirmed: &w2}},
			{op.RouteInput{Now: 8, Ready: ready(w2, 1, 8)}, "announce", w2, failed},
			{op.RouteInput{Now: 9, Ready: ready(w2, 1, 9)}, "withdraw", op.WithdrawalID{vip, 1, 3}, nil},
		},
		"owner changes with pending withdrawal": {
			{op.RouteInput{Now: 4, Emergency: true}, "withdraw", w2, nil},
			{op.RouteInput{Now: 5, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{in: op.RouteInput{Now: 6, Owner: 1, Confirmed: &w3}},
			{op.RouteInput{Now: 7, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{in: op.RouteInput{Now: 8, Owner: 2, Confirmed: &w3}},
			{in: op.RouteInput{Now: 9, Owner: 2, Ready: ready(w2, 1, 9)}},
			{op.RouteInput{Now: 10, Owner: 2, Ready: ready(w3, 1, 10)}, "announce", w3, nil},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := op.NewRouteController(vip)
			start := []event{
				{op.RouteInput{Now: 1, Generation: 1, Admitted: true}, "withdraw", w1, nil},
				{in: op.RouteInput{Now: 2, Confirmed: &w1}},
				{op.RouteInput{Now: 3, Ready: ready(w1, 1, 3)}, "announce", w1, nil},
			}
			for _, e := range append(start, events...) {
				if e.in.Owner == 0 {
					e.in.Owner = 1
				}
				var got op.RouteCommand
				err := c.Step(e.in, func(cmd op.RouteCommand) error {
					if got.Action != "" {
						t.Fatal("multiple outputs in one step")
					}
					got = cmd
					return e.err
				})
				if got.Action != e.want || got.WithdrawalID != e.id || err != e.err {
					t.Fatalf("time %v: got %+v, %v, want %+v", e.in.Now, got, err, e)
				}
			}
		})
	}
}
