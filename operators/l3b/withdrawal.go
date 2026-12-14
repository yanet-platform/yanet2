package l3boperator

import (
	"errors"
	"time"
)

var errOwnerExhausted = errors.New("withdrawal serial exhausted: new owner required")

type WithdrawalID struct {
	VIP    string
	Owner  uint64
	Serial uint64
}

type RouteCommand struct {
	WithdrawalID
	Action string
	Ready  uint64
	Until  time.Duration
}

type RouteReady struct {
	WithdrawalID
	Generation uint64
	Sequence   uint64
	Issued     time.Duration
	Until      time.Duration
}

type RouteInput struct {
	Now            time.Duration
	Owner          uint64
	Generation     uint64
	Planned        bool
	BlockPublished bool
	Admitted       bool // A validated inclusion with local prerequisites and worker adoption.
	Emergency      bool
	Confirmed      *WithdrawalID
	Ready          *RouteReady
}

type RouteController struct {
	last           time.Duration
	id             WithdrawalID
	generation     uint64
	admitted       bool
	admissionOwner uint64
	pending        bool
	sent           bool
	barrier        time.Duration
	until          time.Duration
	sequence       uint64
}

func NewRouteController(vip string) *RouteController {
	return &RouteController{id: WithdrawalID{VIP: vip}}
}

// Serialize input and bounded delivery per VIP. Supply a trusted current owner,
// a monotonic clock and a tick at expiry. Send success is not confirmation.
func (c *RouteController) Step(in RouteInput, send func(RouteCommand) error) error {
	if c.id.VIP == "" || in.Owner == 0 || in.Owner < c.id.Owner {
		return nil
	}
	takeover := in.Owner > c.id.Owner
	if in.Now < c.last {
		in.Now = c.last
		in.Emergency = true
		in.Confirmed = nil
	}
	c.last = in.Now
	if takeover {
		c.id = WithdrawalID{VIP: c.id.VIP, Owner: in.Owner}
		c.sequence = 0
		c.pending = false
	}
	block := false
	if in.Generation != 0 && in.Generation >= c.generation {
		switch {
		case in.Planned || in.BlockPublished:
			c.generation = in.Generation
			c.admitted = false
			block = in.BlockPublished
		case in.Admitted && (in.Generation > c.generation || c.admitted && c.admissionOwner != in.Owner):
			c.generation = in.Generation
			c.admitted = true
			c.admissionOwner = in.Owner
			c.barrier = in.Now
		}
	}
	if in.Emergency {
		c.barrier = in.Now
	}
	if takeover || (c.until != 0 && (in.Emergency || block || in.Now >= c.until)) {
		if err := c.startWithdrawal(); err != nil {
			return err
		}
	}
	if c.pending {
		if c.sent && in.Confirmed != nil && *in.Confirmed == c.id {
			c.pending = false
			c.barrier = in.Now
			return nil
		}
		err := send(RouteCommand{WithdrawalID: c.id, Action: "withdraw"})
		c.sent = c.sent || err == nil
		return err
	}
	r := in.Ready
	if c.id.Serial == ^uint64(0) {
		return errOwnerExhausted
	}
	if in.Emergency || !c.admitted || r == nil || r.WithdrawalID != c.id ||
		r.Generation != c.generation || r.Sequence <= c.sequence || r.Issued <= c.barrier ||
		r.Issued > in.Now || in.Now >= r.Until {
		return nil
	}
	action := "announce"
	if c.until != 0 {
		action = "renew"
	}
	if err := send(RouteCommand{c.id, action, r.Sequence, r.Until}); err != nil {
		// An error can follow partial delivery. Fence that attempt on the next tick.
		if failure := c.startWithdrawal(); failure != nil {
			return errors.Join(err, failure)
		}
		return err
	}
	c.until = r.Until
	c.sequence = r.Sequence
	return nil
}

func (c *RouteController) startWithdrawal() error {
	if c.id.Serial == ^uint64(0) {
		return errOwnerExhausted
	}
	c.id.Serial++
	c.pending = true
	c.sent = false
	c.until = 0
	return nil
}
