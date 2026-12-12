package operator

import (
	"context"
	"errors"
	"sync"
	"time"
)

// WithFinalizer adds finalization after all local work has stopped.
//
// The callback receives caller values without caller cancellation or deadline.
// The timeout bounds that context; the callback must honor its cancellation.
// Its error is joined with the run error. A positive timeout and non-nil callback
// are required and checked before startup. Enabled instances are single-use;
// cancel and join the run before local close, which is idempotent.
func WithFinalizer(timeout time.Duration, callback func(context.Context) error) Option {
	return func(o *options) {
		o.Finalizer = &operatorFinalizer{timeout: timeout, callback: callback}
	}
}

// guards the opted-in lifecycle and owns its independent finalization budget
type operatorFinalizer struct {
	mu       sync.Mutex
	started  bool
	active   bool
	closed   bool
	closeErr error
	timeout  time.Duration
	callback func(context.Context) error
}

// Start validates finalization settings and admits one run, rejecting reuse or
// a closed lifecycle.
func (m *operatorFinalizer) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.timeout <= 0 || m.callback == nil {
		return errors.New("finalizer requires a positive timeout and a callback")
	}
	if m.started || m.closed {
		return errors.New("operator with finalizer is single-use")
	}
	m.started, m.active = true, true
	return nil
}

// Finish invokes finalization with an independent timeout and ends the run.
func (m *operatorFinalizer) Finish(ctx context.Context) error {
	defer m.finish()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.timeout)
	defer cancel()

	return m.callback(ctx)
}

func (m *operatorFinalizer) finish() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.active = false
}

// Close releases local resources at most once and rejects active-run calls.
func (m *operatorFinalizer) Close(closeLocal func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active {
		return errors.New("cannot close an active operator; cancel and join run first")
	}
	if !m.closed {
		m.closed = true
		m.closeErr = closeLocal()
	}
	return m.closeErr
}
