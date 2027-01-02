// Package l3b implements the L3B module.
package l3b

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
)

// Option configures the L3BModule constructor.
type Option func(*moduleOptions)

type moduleOptions struct {
	Base          []modulebase.Option
	UpdateOptions []cpconfig.UpdateOption
}

// WithLog sets the logger for the L3B module.
func WithLog(log *zap.Logger) Option {
	return func(o *moduleOptions) {
		o.Base = append(o.Base, modulebase.WithLog(log))
	}
}

// WithReadyDeadline bounds the wait for all dataplane instances to be ready.
func WithReadyDeadline(deadline time.Time) Option {
	return func(o *moduleOptions) {
		o.Base = append(o.Base, modulebase.WithReadyDeadline(deadline))
	}
}

// WithUpdateOptions configures publication to externally driven workers.
//
// A dataplane with workers of its own needs no delivery option.
func WithUpdateOptions(updates ...cpconfig.UpdateOption) Option {
	return func(o *moduleOptions) {
		o.UpdateOptions = updates
	}
}

// L3BModule exposes one generation of the L3B API.
type L3BModule struct {
	*modulebase.Base
	publisher *ModulePublisher
	stop      func()
}

// Publisher borrows the native writer serving this module's RPCs.
// The caller must finish all direct calls before Close.
func (m *L3BModule) Publisher() *ModulePublisher { return m.publisher }

// Close joins maintenance before the native mapping is released.
func (m *L3BModule) Close() error {
	m.stop()
	return m.Base.Close()
}

func NewL3BModule(config *Config, options ...Option) (*L3BModule, error) {
	attachment, err := Attach(config, options...)
	if err != nil {
		return nil, err
	}
	return attachment.Start()
}

// Attachment owns a registered writer until Start or Close consumes it.
// Neither operation may race with the other.
type Attachment struct {
	*moduleStartup
}

type moduleStartup struct {
	base      *modulebase.Base
	publisher *ModulePublisher
	steps     mssSettings
}

// Attach registers the L3B writer on fresh storage.
func Attach(config *Config, options ...Option) (*Attachment, error) {
	steps, err := mssLimits(config.SetMSS)
	if err != nil {
		return nil, err
	}
	policy, err := config.Policy.Resolve()
	if err != nil {
		return nil, err
	}
	opts := &moduleOptions{}
	for _, option := range options {
		option(opts)
	}
	ctx := cpconfig.LockContext(opts.UpdateOptions)
	base, err := modulebase.NewNativeBaseContext(ctx, config.AttachConfig, "l3b", config.Endpoint.Unwrap(), opts.Base...)
	if err != nil {
		return nil, err
	}
	m := newPublisher(base.NativeAgent(), policy, opts.UpdateOptions)
	return &Attachment{&moduleStartup{base: base, publisher: m, steps: steps}}, nil
}

// Close abandons startup and releases the mapping.
func (m *Attachment) Close() error {
	if base := m.takeBase(); base != nil {
		return base.Close()
	}
	return nil
}

func (m *Attachment) takeBase() *modulebase.Base {
	if m.moduleStartup == nil {
		return nil
	}
	base := m.base
	m.base = nil
	return base
}

// Start hands the mapping to the service on success and releases it on failure.
func (m *Attachment) Start() (*L3BModule, error) {
	base := m.takeBase()
	if base == nil {
		return nil, errors.New("L3B attachment already consumed")
	}
	return startModule(m.publisher, base, m.steps)
}

func startModule(m *ModulePublisher, base *modulebase.Base, steps mssSettings) (*L3BModule, error) {
	if err := steps.Install(m.owner, m.options); err != nil {
		return nil, errors.Join(err, base.Close())
	}
	service := NewServiceV2(m)
	base.AddService(service.ServicesNames()[0], service.RegisterService)
	var stopMaintenance func()
	if !m.owner.Instance.Dp.ExternalWorkerRounds {
		stopMaintenance = m.startMaintenance(base)
	}
	stop := func() {
		if stopMaintenance != nil {
			stopMaintenance()
		}
		m.unavailable.Store(true)
	}
	return &L3BModule{Base: base, publisher: m, stop: stop}, nil
}

func (m *ModulePublisher) startMaintenance(base *modulebase.Base) func() {
	ctx, stop := context.WithCancel(context.Background())
	var maintenance sync.WaitGroup
	// A claimed WLC slot may complete late. Keep reclamation independent.
	run := func(period time.Duration, task func(context.Context) error, message string) {
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case tick := <-ticker.C:
				if time.Since(tick) < period {
					if err := task(ctx); err != nil {
						base.Log().Debug(message, zap.Error(err))
					}
				}
			}
		}
	}
	maintenance.Go(func() { run(m.policy.WLCInterval, m.RecomputeWLC, "wlc round deferred") })
	// Reclaim before each batch, even when the previous batch timed out.
	maintenance.Go(func() {
		run(time.Second, func(ctx context.Context) error {
			err := m.ReclaimSessions(ctx)
			if ctx.Err() != nil {
				return err
			}
			return errors.Join(err, m.growSessions(ctx, m.policy.AdmissionWait))
		}, "session maintenance deferred")
	})
	return func() {
		stop()
		maintenance.Wait()
	}
}
