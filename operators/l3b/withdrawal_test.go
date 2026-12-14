package l3boperator

import (
	"errors"
	"testing"
	"time"
)

func TestRouteControllerBoundaries(t *testing.T) {
	const vip = "192.0.2.7/32"
	w1 := WithdrawalID{vip, 1, 1}
	w2 := WithdrawalID{vip, 1, 2}
	w3 := WithdrawalID{vip, 2, 1}
	ready := func(id WithdrawalID, generation uint64, at time.Duration) *RouteReady {
		return &RouteReady{id, generation, uint64(at), at, 20}
	}
	failed := errors.New("delivery failed")
	type event struct {
		in   RouteInput
		want string
		id   WithdrawalID
		err  error
	}
	for name, events := range map[string][]event{
		"lease expires before block publication": {
			{RouteInput{Now: 20, Generation: 2, Planned: true}, "withdraw", w2, nil},
			{RouteInput{Now: 21, Generation: 2, BlockPublished: true, Confirmed: &w1}, "withdraw", w2, nil},
			{in: RouteInput{Now: 22, Confirmed: &w2}},
		},
		"lease expiry wins over fresh admission": {
			{RouteInput{Now: 20, Generation: 2, Admitted: true, Ready: &RouteReady{w1, 2, 20, 20, 40}}, "withdraw", w2, nil},
			{RouteInput{Now: 21, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{RouteInput{Now: 22, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{in: RouteInput{Now: 23, Owner: 2, Confirmed: &w3}},
			{in: RouteInput{Now: 24, Owner: 2, Ready: &RouteReady{w3, 2, 24, 23, 40}}},
			{RouteInput{Now: 25, Owner: 2, Ready: &RouteReady{w3, 2, 25, 25, 40}}, "announce", w3, nil},
		},
		"emergency and matching confirmation": {
			{RouteInput{Now: 4, Emergency: true, Confirmed: &w1}, "withdraw", w2, nil},
			{in: RouteInput{Now: 5, Emergency: true, Confirmed: &w2, Ready: ready(w2, 1, 5)}},
			{in: RouteInput{Now: 6, Emergency: true}},
			{in: RouteInput{Now: 7, Ready: ready(w2, 1, 6)}},
			{RouteInput{Now: 8, Ready: ready(w2, 1, 8)}, "announce", w2, nil},
		},
		"duplicate plan and sticky block": {
			{in: RouteInput{Now: 4, Generation: 2, Planned: true}},
			{in: RouteInput{Now: 5, Generation: 2, Planned: true, Ready: ready(w1, 1, 5)}},
			{RouteInput{Now: 6, Generation: 2, BlockPublished: true}, "withdraw", w2, nil},
			{in: RouteInput{Now: 7, Generation: 2, Planned: true, Confirmed: &w2}},
			{in: RouteInput{Now: 8, Generation: 2, BlockPublished: true}},
			{in: RouteInput{Now: 9, Generation: 2, Admitted: true, Ready: ready(w2, 2, 9)}},
			{in: RouteInput{Now: 10, Generation: 3, Admitted: true}},
			{in: RouteInput{Now: 11, Ready: ready(w2, 2, 11)}},
			{RouteInput{Now: 12, Generation: 2, Planned: true, Ready: ready(w2, 3, 12)}, "announce", w2, nil},
		},
		"delivery error and failed withdrawal": {
			{RouteInput{Now: 4, Ready: ready(w1, 1, 4)}, "renew", w1, failed},
			{RouteInput{Now: 5, Ready: ready(w1, 1, 5)}, "withdraw", w2, failed},
			{RouteInput{Now: 6, Confirmed: &w2}, "withdraw", w2, nil},
			{in: RouteInput{Now: 7, Confirmed: &w2}},
			{RouteInput{Now: 8, Ready: ready(w2, 1, 8)}, "announce", w2, failed},
			{RouteInput{Now: 9, Ready: ready(w2, 1, 9)}, "withdraw", WithdrawalID{vip, 1, 3}, nil},
		},
		"owner changes with pending withdrawal": {
			{RouteInput{Now: 4, Emergency: true}, "withdraw", w2, nil},
			{RouteInput{Now: 5, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{in: RouteInput{Now: 6, Owner: 1, Confirmed: &w3}},
			{RouteInput{Now: 7, Owner: 2, Confirmed: &w2}, "withdraw", w3, nil},
			{in: RouteInput{Now: 8, Owner: 2, Confirmed: &w3}},
			{in: RouteInput{Now: 9, Owner: 2, Ready: ready(w2, 1, 9)}},
			{RouteInput{Now: 10, Owner: 2, Ready: ready(w3, 1, 10)}, "announce", w3, nil},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := NewRouteController(vip)
			start := []event{
				{RouteInput{Now: 1, Generation: 1, Admitted: true}, "withdraw", w1, nil},
				{in: RouteInput{Now: 2, Confirmed: &w1}},
				{RouteInput{Now: 3, Ready: ready(w1, 1, 3)}, "announce", w1, nil},
			}
			for _, e := range append(start, events...) {
				if e.in.Owner == 0 {
					e.in.Owner = 1
				}
				var got RouteCommand
				err := c.Step(e.in, func(cmd RouteCommand) error {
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
