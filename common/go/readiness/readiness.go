package readiness

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
)

// readinessWatchBuffer is the per-subscriber channel capacity.
const readinessWatchBuffer = 16

// errSlowConsumer is returned by Watch when a subscriber's buffer overflows.
var errSlowConsumer = errors.New("readiness watch subscriber too slow")

// scopeState holds the mutable readiness state for one scope.
type scopeState struct {
	name                        string
	state                       readinessfb.State
	reason                      *readinessfb.ReasonT
	observedAt                  time.Time
	lastTransitionTime          time.Time
	expectedObservationInterval time.Duration
}

// Name returns the scope's name.
func (m *scopeState) Name() string {
	return m.name
}

// State returns the scope's current state.
func (m *scopeState) State() readinessfb.State {
	return m.state
}

// Snapshot captures one observation before releasing the tracker lock.
func (m *scopeState) Snapshot() *readinessfb.ScopeT {
	var reasons []*readinessfb.ReasonT
	if m.reason != nil {
		reasons = []*readinessfb.ReasonT{m.reason}
	}
	scope := &readinessfb.ScopeT{
		Name:    m.name,
		State:   m.state,
		Reasons: reasons,
	}
	if !m.observedAt.IsZero() {
		scope.ObservedAt = commonfb.NewTimestamp(m.observedAt)
		scope.LastTransitionTime = commonfb.NewTimestamp(m.lastTransitionTime)
	}
	if m.expectedObservationInterval > 0 {
		scope.ExpectedObservationInterval = readinessfb.NewDuration(m.expectedObservationInterval)
	}
	return scope
}

// Touch advances observedAt to now without changing state, reason, or
// lastTransitionTime.
func (m *scopeState) Touch(now time.Time) {
	m.observedAt = now
}

// Apply writes next and reason onto the scope, advancing timestamps.
//
// observedAt always advances to now. lastTransitionTime advances only when
// the scope has never been observed before or when the state value changes.
// It reports the state the scope held prior to the call, and whether the
// call actually changed state or reason.
func (m *scopeState) Apply(
	next readinessfb.State,
	reason *readinessfb.ReasonT,
	now time.Time,
) (prevState readinessfb.State, changed bool) {
	prevState = m.state
	prevReason := m.reason
	if m.observedAt.IsZero() || m.state != next {
		m.lastTransitionTime = now
	}
	m.state = next
	m.reason = reason
	m.observedAt = now
	changed = prevState != next || !reasonEqual(prevReason, reason)
	return prevState, changed
}

// subscriber holds state for one active Watch call.
type subscriber struct {
	// filter is the set of scope names this subscriber wants. Empty means all.
	filter  map[string]struct{}
	ch      chan *readinessfb.ReadyResponseT
	dropped chan struct{}
}

// Matches reports whether the subscriber wants updates for the named scope.
//
// An empty filter matches every scope.
func (m *subscriber) Matches(name string) bool {
	if len(m.filter) == 0 {
		return true
	}
	_, ok := m.filter[name]
	return ok
}

// Send delivers resp to the subscriber without blocking.
//
// It reports false when the subscriber's buffer is full. The caller is
// responsible for dropping the subscriber in that case.
func (m *subscriber) Send(resp *readinessfb.ReadyResponseT) bool {
	select {
	case m.ch <- resp:
		return true
	default:
		return false
	}
}

// Drop closes the subscriber's dropped channel, signalling Watch to return
// errSlowConsumer.
func (m *subscriber) Drop() {
	close(m.dropped)
}

// Dropped returns the channel that is closed when the subscriber is dropped
// for being too slow.
func (m *subscriber) Dropped() <-chan struct{} {
	return m.dropped
}

// Events returns the channel of readiness updates delivered to the
// subscriber.
func (m *subscriber) Events() <-chan *readinessfb.ReadyResponseT {
	return m.ch
}

// Tracker tracks readiness state across named scopes.
//
// Each scope is an independent readiness dimension (e.g. "neighbours", "rib",
// or a gateway ID). State transitions and observation timestamps are
// maintained independently per scope.
type Tracker struct {
	mu           sync.Mutex
	scopes       map[string]*scopeState
	subscribers  map[*subscriber]struct{}
	latchOnDrain bool
	drained      bool
	log          *zap.Logger
}

// Option configures NewTracker.
type Option func(*options)

type options struct {
	Log          *zap.Logger
	LatchOnDrain bool
}

func newOptions() *options {
	return &options{
		Log: zap.NewNop(),
	}
}

// WithLog sets the logger used by the Tracker.
//
// The caller is responsible for pre-tagging the logger with any
// operator or context attributes (e.g. via log.With(zap.String("operator",
// "route"))). The tracker itself adds only the scope field on each transition.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// WithDrainLatch enables the drain latch.
//
// When active, once Drain has been called any subsequent Set or Observe calls
// on the tracker are no-ops. This prevents a late Ready signal from flipping a
// drained tracker back to READY.
func WithDrainLatch() Option {
	return func(o *options) {
		o.LatchOnDrain = true
	}
}

// ScopeSpec declares one scope at tracker construction.
type ScopeSpec struct {
	Name string
	// ExpectedObservationInterval is the nominal freshness cadence.
	// A non-positive value disables staleness detection for the scope.
	ExpectedObservationInterval time.Duration
}

// NewTracker creates a Tracker pre-seeded with the supplied scopes, each
// starting at STATE_UNKNOWN.
func NewTracker(specs []ScopeSpec, options ...Option) *Tracker {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	scopes := map[string]*scopeState{}
	for _, spec := range specs {
		interval := max(spec.ExpectedObservationInterval, 0)
		scopes[spec.Name] = &scopeState{
			name:                        spec.Name,
			state:                       readinessfb.StateSTATE_UNKNOWN,
			expectedObservationInterval: interval,
		}
	}

	return &Tracker{
		scopes:       scopes,
		subscribers:  map[*subscriber]struct{}{},
		latchOnDrain: opts.LatchOnDrain,
		log:          opts.Log,
	}
}

// logTransition logs a state change for a scope at Info level when prev and
// next differ. The reason code and message are included when reason is non-nil.
func (m *Tracker) logTransition(name string, prev, next readinessfb.State, reason *readinessfb.ReasonT) {
	if prev == next {
		return
	}

	fields := []zap.Field{
		zap.String("scope", name),
		zap.String("from", prev.String()),
		zap.String("to", next.String()),
	}
	if reason != nil {
		fields = append(fields, zap.String("reason", reason.Code))
		if reason.Message != "" {
			fields = append(fields, zap.String("reason_message", reason.Message))
		}
	}
	m.log.Info("readiness scope transitioned", fields...)
}

func reasonEqual(a, b *readinessfb.ReasonT) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// snapshotLocked builds a ReadyResponse from the current state of all scopes
// matching filter. An empty filter returns all scopes. Caller must hold m.mu.
func (m *Tracker) snapshotLocked(filter map[string]struct{}) *readinessfb.ReadyResponseT {
	var out []*readinessfb.ScopeT
	for _, s := range m.scopes {
		if len(filter) > 0 {
			if _, ok := filter[s.Name()]; !ok {
				continue
			}
		}
		out = append(out, s.Snapshot())
	}
	return &readinessfb.ReadyResponseT{Scopes: out}
}

// notifySubscribersLocked fans out changed scopes to all registered subscribers.
//
// Each subscriber receives only the subset of changed scopes that match its
// filter. The send is non-blocking: a subscriber whose channel is full is
// dropped (its dropped channel is closed and it is removed from the registry).
// Caller must hold m.mu.
func (m *Tracker) notifySubscribersLocked(changed []*readinessfb.ScopeT) {
	if len(m.subscribers) == 0 || len(changed) == 0 {
		return
	}

	for sub := range m.subscribers {
		var matching []*readinessfb.ScopeT
		for _, sc := range changed {
			if sub.Matches(sc.Name) {
				matching = append(matching, sc)
			}
		}
		if len(matching) == 0 {
			continue
		}
		resp := &readinessfb.ReadyResponseT{Scopes: matching}
		if !sub.Send(resp) {
			sub.Drop()
			delete(m.subscribers, sub)
		}
	}
}

// subscribe registers a new subscriber and atomically captures the initial
// snapshot. It returns the subscriber and the snapshot to send as the first
// streamed message.
func (m *Tracker) subscribe(filter map[string]struct{}) (*subscriber, *readinessfb.ReadyResponseT) {
	m.mu.Lock()
	defer m.mu.Unlock()

	sub := &subscriber{
		filter:  filter,
		ch:      make(chan *readinessfb.ReadyResponseT, readinessWatchBuffer),
		dropped: make(chan struct{}),
	}
	m.subscribers[sub] = struct{}{}
	snapshot := m.snapshotLocked(filter)
	return sub, snapshot
}

// unsubscribe removes a subscriber from the registry. It is idempotent.
func (m *Tracker) unsubscribe(sub *subscriber) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.subscribers, sub)
}

// applyLocked applies next and reason to s, logs the transition, and
// notifies Watch subscribers.
//
// Subscribers are notified only when the apply actually changed state or
// reason. Must be called with m.mu held.
func (m *Tracker) applyLocked(s *scopeState, next readinessfb.State, reason *readinessfb.ReasonT) {
	prevState, changed := s.Apply(next, reason, time.Now())
	m.logTransition(s.Name(), prevState, next, reason)
	if changed {
		m.notifySubscribersLocked([]*readinessfb.ScopeT{s.Snapshot()})
	}
}

// observeOutcome derives the next state and reason for an apply attempt
// whose result is err, given the scope's current state.
//
// A nil err yields READY. A failure holds a previously-applied scope at
// DEGRADED and drops a never-applied scope to NOT_READY.
func observeOutcome(current readinessfb.State, err error) (readinessfb.State, *readinessfb.ReasonT) {
	if err == nil {
		return readinessfb.StateSTATE_READY, nil
	}
	reason := &readinessfb.ReasonT{Code: "APPLY_FAILED", Message: err.Error()}
	switch current {
	case readinessfb.StateSTATE_READY, readinessfb.StateSTATE_DEGRADED:
		return readinessfb.StateSTATE_DEGRADED, reason
	default:
		return readinessfb.StateSTATE_NOT_READY, reason
	}
}

// Observe records the outcome of one apply attempt for the named gateway.
//
// A failed apply holds the scope at DEGRADED when it was previously applied,
// and drops to NOT_READY only when it was never applied. observed_at always
// advances. last_transition_time changes only on a state transition.
func (m *Tracker) Observe(gatewayID string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.drained {
		return
	}

	s, ok := m.scopes[gatewayID]
	if !ok {
		return
	}

	next, reason := observeOutcome(s.State(), err)
	m.applyLocked(s, next, reason)
}

// Set transitions the named scope to the given state with no reason.
//
// It creates the scope if absent. last_transition_time is updated only when
// the state value changes.
func (m *Tracker) Set(scope string, state readinessfb.State) {
	m.set(scope, state, nil)
}

// SetWithReason transitions the named scope to the given state with the
// supplied reason.
//
// It creates the scope if absent. last_transition_time is updated only when
// the state value changes.
func (m *Tracker) SetWithReason(scope string, state readinessfb.State, reason *readinessfb.ReasonT) {
	m.set(scope, state, reason)
}

// set is the shared implementation for Set and SetWithReason.
func (m *Tracker) set(scope string, state readinessfb.State, reason *readinessfb.ReasonT) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.drained {
		return
	}

	s, ok := m.scopes[scope]
	if !ok {
		s = &scopeState{name: scope}
		m.scopes[scope] = s
	}

	m.applyLocked(s, state, reason)
}

// Touch advances observed_at for an existing scope without changing its state.
//
// It records that the underlying source was successfully re-evaluated, so
// freshness consumers can distinguish a live scope from one whose last event
// was long ago. Touch is a no-op for unknown scopes — it never creates a
// scope. state, reason, and lastTransitionTime are left unchanged.
func (m *Tracker) Touch(scope string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.scopes[scope]
	if !ok {
		return
	}

	s.Touch(time.Now())
}

// Drain marks every scope as STATE_NOT_READY with a SHUTTING_DOWN reason.
//
// last_transition_time is updated only for scopes that change state. When
// the Tracker was constructed with WithDrainLatch, subsequent Set and Observe
// calls become no-ops after Drain returns.
func (m *Tracker) Drain() {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	reason := &readinessfb.ReasonT{Code: "SHUTTING_DOWN"}

	var changedScopes []*readinessfb.ScopeT
	for _, s := range m.scopes {
		prevState, changed := s.Apply(readinessfb.StateSTATE_NOT_READY, reason, now)
		m.logTransition(s.Name(), prevState, readinessfb.StateSTATE_NOT_READY, reason)
		if changed {
			changedScopes = append(changedScopes, s.Snapshot())
		}
	}

	m.notifySubscribersLocked(changedScopes)

	if m.latchOnDrain {
		m.drained = true
	}
}

// Ready returns the selected scopes, or all scopes when no names are given.
func (m *Tracker) Ready(names ...string) *readinessfb.ReadyResponseT {
	m.mu.Lock()
	defer m.mu.Unlock()

	filter := map[string]struct{}{}
	for _, name := range names {
		filter[name] = struct{}{}
	}

	return m.snapshotLocked(filter)
}

// Watch streams readiness state changes to the caller via send.
//
// The first message carries the current state of every scope matching the
// request filter (same semantics as Ready). Each subsequent message carries
// only the scopes whose state or reason changed since the previous message.
// A pure observed_at refresh (Touch) never emits. A no-op mutation (same
// state and same reason) never emits.
//
// Watch returns nil on ctx cancellation, returns the send error on stream
// write failure, and returns errSlowConsumer if the subscriber's buffer
// overflows.
func (m *Tracker) Watch(
	ctx context.Context,
	names []string,
	send func(*readinessfb.ReadyResponseT) error,
) error {
	filter := map[string]struct{}{}
	for _, name := range names {
		filter[name] = struct{}{}
	}

	sub, snapshot := m.subscribe(filter)
	defer m.unsubscribe(sub)

	if err := send(snapshot); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sub.Dropped():
			return errSlowConsumer
		case resp, ok := <-sub.Events():
			if !ok {
				return errSlowConsumer
			}
			if err := send(resp); err != nil {
				return err
			}
		}
	}
}
