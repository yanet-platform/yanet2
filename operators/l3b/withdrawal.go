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

func ResumeRouteController(id WithdrawalID, until time.Duration) *RouteController {
	return &RouteController{id: id, until: until}
}

func (m *RouteController) LastTick() time.Duration   { return m.last }
func (m *RouteController) LeaseUntil() time.Duration { return m.until }
func (m *RouteController) WithdrawalPending() bool   { return m.pending }

func (m *RouteController) NextReady(generation uint64, issued, until time.Duration) *RouteReady {
	if m.sequence == ^uint64(0) {
		return nil
	}
	return &RouteReady{WithdrawalID: m.id, Generation: generation, Sequence: m.sequence + 1, Issued: issued, Until: until}
}

// Serialize input and bounded delivery per VIP. Supply a trusted current owner,
// a monotonic clock and a tick at expiry. Send success is not confirmation.
func (m *RouteController) Step(in RouteInput, send func(RouteCommand) error) error {
	if m.id.VIP == "" || in.Owner == 0 || in.Owner < m.id.Owner {
		return nil
	}
	takeover := in.Owner > m.id.Owner
	if in.Now < m.last {
		in.Now = m.last
		in.Emergency = true
		in.Confirmed = nil
	}
	m.last = in.Now
	if takeover {
		m.id = WithdrawalID{VIP: m.id.VIP, Owner: in.Owner}
		m.sequence = 0
		m.pending = false
	}
	block := false
	if in.Generation != 0 && in.Generation >= m.generation {
		switch {
		case in.Planned || in.BlockPublished:
			m.generation = in.Generation
			m.admitted = false
			block = in.BlockPublished
		case in.Admitted && (in.Generation > m.generation || m.admitted && m.admissionOwner != in.Owner):
			m.generation = in.Generation
			m.admitted = true
			m.admissionOwner = in.Owner
			m.barrier = in.Now
		}
	}
	if in.Emergency {
		m.barrier = in.Now
	}
	if takeover || (m.until != 0 && (in.Emergency || block || in.Now >= m.until)) {
		if err := m.startWithdrawal(); err != nil {
			return err
		}
	}
	if m.pending {
		if m.sent && in.Confirmed != nil && *in.Confirmed == m.id {
			m.pending = false
			m.barrier = in.Now
			return nil
		}
		err := send(RouteCommand{WithdrawalID: m.id, Action: "withdraw"})
		m.sent = m.sent || err == nil
		return err
	}
	r := in.Ready
	if m.id.Serial == ^uint64(0) {
		return errOwnerExhausted
	}
	if in.Emergency || !m.admitted || r == nil || r.WithdrawalID != m.id ||
		r.Generation != m.generation || r.Sequence <= m.sequence || r.Issued <= m.barrier ||
		r.Issued > in.Now || in.Now >= r.Until {
		return nil
	}
	action := "announce"
	if m.until != 0 {
		action = "renew"
	}
	if err := send(RouteCommand{m.id, action, r.Sequence, r.Until}); err != nil {
		// An error can follow partial delivery. Fence that attempt on the next tick.
		if failure := m.startWithdrawal(); failure != nil {
			return errors.Join(err, failure)
		}
		return err
	}
	m.until = r.Until
	m.sequence = r.Sequence
	return nil
}

func (m *RouteController) startWithdrawal() error {
	if m.id.Serial == ^uint64(0) {
		return errOwnerExhausted
	}
	m.id.Serial++
	m.pending = true
	m.sent = false
	m.until = 0
	return nil
}
