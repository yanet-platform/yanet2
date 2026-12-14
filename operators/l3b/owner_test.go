package l3boperator

import "testing"

func TestRestartRejectsBufferedReady(t *testing.T) {
	const vip = "192.0.2.7/32"
	old, next := WithdrawalID{vip, 1, 1}, WithdrawalID{vip, 2, 1}
	c := NewRouteController(vip)
	step := func(in RouteInput, want RouteCommand) {
		t.Helper()
		var got []RouteCommand
		err := c.Step(in, func(cmd RouteCommand) error { got = append(got, cmd); return nil })
		if err != nil || len(got) > 1 || (len(got) == 0) != (want.Action == "") || len(got) == 1 && got[0] != want {
			t.Fatalf("%+v: got %v, %v, want %+v", in, got, err, want)
		}
	}
	none := RouteCommand{}
	step(RouteInput{Now: 1, Owner: 1, Generation: 7, Admitted: true}, RouteCommand{WithdrawalID: old, Action: "withdraw"})
	step(RouteInput{Now: 2, Owner: 1, Confirmed: &old}, none)
	buffered := RouteReady{old, 7, 10, 3, 20}
	step(RouteInput{Now: 3, Owner: 1, Ready: &buffered}, RouteCommand{old, "announce", 10, 20})
	c = NewRouteController(vip)
	step(RouteInput{Now: 4, Owner: 2}, RouteCommand{WithdrawalID: next, Action: "withdraw"})
	step(RouteInput{Now: 5, Owner: 2, Confirmed: &next}, none)
	step(RouteInput{Now: 6, Owner: 2, Generation: 7, Admitted: true}, none)
	step(RouteInput{Now: 7, Owner: 2, Ready: &buffered}, none)
	buffered.Issued = 8
	step(RouteInput{Now: 8, Owner: 2, Ready: &buffered}, none)
	step(RouteInput{Now: 9, Owner: 2, Ready: &RouteReady{next, 7, 1, 9, 21}}, RouteCommand{next, "announce", 1, 21})
}

func TestRouteOwnerDelayedReady(t *testing.T) {
	const vip = "192.0.2.7/32"
	old := WithdrawalID{vip, 1, 1}
	next := WithdrawalID{vip, 2, 1}
	for _, tc := range []struct {
		name string
		in   RouteInput
		want string
	}{
		{"old sender", RouteInput{Owner: 1, Now: 9, Ready: &RouteReady{old, 7, 99, 8, 20}}, ""},
		{"old withdrawal ID", RouteInput{Owner: 2, Now: 9, Ready: &RouteReady{old, 7, 99, 8, 20}}, ""},
		{"issued before confirmation", RouteInput{Owner: 2, Now: 9, Ready: &RouteReady{next, 7, 1, 5, 20}}, ""},
		{"issued at confirmation", RouteInput{Owner: 2, Now: 9, Ready: &RouteReady{next, 7, 1, 6, 20}}, ""},
		{"expired on arrival", RouteInput{Owner: 2, Now: 9, Ready: &RouteReady{next, 7, 1, 7, 9}}, ""},
		{"wrong generation", RouteInput{Owner: 2, Now: 9, Ready: &RouteReady{next, 6, 1, 7, 20}}, ""},
		{"fresh Ready with retained admission", RouteInput{Owner: 2, Now: 9, Ready: &RouteReady{next, 7, 1, 7, 20}}, "announce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewRouteController(vip)
			step := func(in RouteInput, want string) {
				t.Helper()
				var got RouteCommand
				err := c.Step(in, func(cmd RouteCommand) error {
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
			step(RouteInput{Now: 1, Owner: 1, Generation: 7, Admitted: true}, "withdraw")
			step(RouteInput{Now: 2, Owner: 1, Confirmed: &old}, "")
			step(RouteInput{Now: 3, Owner: 1, Ready: &RouteReady{old, 7, 10, 3, 20}}, "announce")
			step(RouteInput{Now: 4, Owner: 2, Confirmed: &next}, "withdraw")
			step(RouteInput{Now: 5, Owner: 2, Confirmed: &old}, "withdraw")
			step(RouteInput{Now: 6, Owner: 2, Confirmed: &next}, "")
			step(tc.in, tc.want)
		})
	}
}

// Replaying admission must not turn a Ready issued before revalidation into a fresh decision.
func TestOwnerRevalidationBarrier(t *testing.T) {
	id := WithdrawalID{"192.0.2.7/32", 2, 1}
	c := NewRouteController(id.VIP)
	for _, in := range []RouteInput{
		{Now: 1, Owner: 1, Generation: 7, Admitted: true},
		{Now: 2, Owner: 2},
		{Now: 3, Owner: 2, Confirmed: &id},
		{Now: 5, Owner: 2, Generation: 7, Admitted: true},
		{Now: 6, Owner: 2, Ready: &RouteReady{id, 7, 1, 4, 20}},
	} {
		if err := c.Step(in, func(cmd RouteCommand) error {
			if cmd.Action != "withdraw" {
				t.Fatalf("accepted Ready older than the new owner's admission: %+v", cmd)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
