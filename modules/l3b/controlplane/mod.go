// Package l3b implements the L3B module.
package l3b

import (
	"context"
	"errors"
	"math/bits"
	"time"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Option configures the L3BModule constructor.
type Option func(*moduleOptions)

type moduleOptions struct {
	Base          []modulebase.Option
	UpdateOptions []cpconfig.UpdateOption
	NewV2Backend  func(*agent.Agent, ...cpconfig.UpdateOption) BackendV2
	Identity      IdentityResolver
	Err           error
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

// WithIdentityResolver supplies the authenticated gateway context to health calls.
func WithIdentityResolver(resolve IdentityResolver) Option {
	return func(o *moduleOptions) { o.Identity = resolve }
}

// WithV2Backend constructs the sole v2 writer on the module's own attachment.
func WithV2Backend(factory func(*agent.Agent, ...cpconfig.UpdateOption) BackendV2, identity IdentityResolver) Option {
	return func(options *moduleOptions) {
		if factory == nil {
			options.Err = errors.New("l3b v2 requires a backend factory")
			return
		}
		options.NewV2Backend = factory
		options.Identity = identity
	}
}

// L3BModule exposes one generation of the L3B API.
type L3BModule struct {
	*modulebase.Base
	stop context.CancelFunc
	done chan struct{}
}

// Close joins maintenance before the native mapping is released.
func (m *L3BModule) Close() error {
	if m.stop != nil {
		m.stop()
		<-m.done
	}
	return m.Base.Close()
}

func NewL3BModule(config *Config, options ...Option) (*L3BModule, error) {
	steps, err := mssLimits(config.SetMSS)
	if err != nil {
		return nil, err
	}
	policy, err := config.Policy.Resolve()
	if err != nil {
		return nil, err
	}
	interval := 20 * time.Millisecond
	if value := config.Policy.WLCRecomputeIntervalMs; value != nil {
		if *value < 10 || *value > 20 {
			return nil, errors.New("wlc_recompute_interval_ms must be 10..20")
		}
		interval = time.Duration(*value) * time.Millisecond
	}
	opts := &moduleOptions{}
	for _, option := range options {
		option(opts)
	}
	if opts.Err != nil {
		return nil, opts.Err
	}
	prepared := newPublisher(nil, nil, nil)
	if opts.NewV2Backend == nil {
		if wait := config.Policy.AdmissionWaitMs; wait != nil && *wait == 0 {
			return nil, errors.New("admission_wait_ms must be positive")
		}
		initial, ceiling := uint32(layout.L3sIndexSize), uint32(0)
		if slots := config.Policy.SessionDefaultSlots; slots != nil {
			initial = *slots
		}
		if initial == 0 || initial > statemap.MaxIndexSize {
			return nil, errors.New("invalid L3B session_default_slots")
		}
		if slots := config.Policy.MaxSessionSlots; slots != nil {
			ceiling = *slots
			if ceiling < max(16, uint32(1)<<bits.Len32(initial-1)) || ceiling > statemap.MaxIndexSize {
				return nil, errors.New("invalid L3B deployment ceiling")
			}
		}
		health, err := configureHealth(config.Health)
		if err != nil {
			return nil, err
		}
		opts.NewV2Backend = prepared.Factory(health, config.Policy.AdmissionWaitMs, initial, ceiling)
	}
	// The native attachment rechecks the pinned generation before takeover.
	opts.Base = append(opts.Base, modulebase.WithAttachCheck(func(generation *zone.Generation) error {
		if err := steps.Check(generation); err != nil {
			return err
		}
		if err := policy.CheckRetainedPolicy(generation); err != nil {
			return err
		}
		return prepared.IndexGeneration(generation)
	}, prepared.RetirementSettled))
	base, err := modulebase.NewNativeBase(config.AttachConfig, "l3b", config.Endpoint.Unwrap(), opts.Base...)
	if err != nil {
		return nil, err
	}
	backend := opts.NewV2Backend(base.NativeAgent(), opts.UpdateOptions...)
	if backend == nil {
		return nil, errors.Join(errors.New("l3b v2 requires a backend"), base.Close())
	}
	if publisher, ok := backend.(*ModulePublisher); ok {
		if err := publisher.FinishGrowth(); err != nil {
			return nil, errors.Join(err, base.Close())
		}
	}
	if err := steps.Install(base.NativeAgent(), opts.UpdateOptions); err != nil {
		return nil, errors.Join(err, base.Close())
	}
	if publisher, ok := backend.(*ModulePublisher); ok {
		publisher.SetPolicy(policy)
	}
	service := NewServiceV2(backend, opts.Identity)
	base.AddService(service.ServicesNames()[0], service.RegisterService)
	module := &L3BModule{Base: base}
	if publisher, ok := backend.(*ModulePublisher); ok && !base.NativeAgent().Instance.Dp.ExternalWorkerRounds {
		module.StartMaintenance(publisher, interval)
	}
	return module, nil
}

func (m *pendingPublisher) Factory(health map[string]*healthStream, wait *uint32, initial, ceiling uint32) func(*agent.Agent, ...cpconfig.UpdateOption) BackendV2 {
	m.health = health
	return func(owner *agent.Agent, updates ...cpconfig.UpdateOption) BackendV2 {
		if m.owner != nil {
			return nil
		}
		m.owner, m.options = owner, updates
		if wait != nil {
			m.admissionWait = time.Duration(*wait) * time.Millisecond
		}
		m.sessionDefault, m.sessionCeiling = initial, ceiling
		return m.ModulePublisher
	}
}

func (m *ModulePublisher) SetPolicy(policy operationPolicy) { m.policy = policy }

func (m *L3BModule) StartMaintenance(publisher *ModulePublisher, interval time.Duration) {
	ctx, stop := context.WithCancel(context.Background())
	m.stop, m.done = stop, make(chan struct{})
	go func() {
		defer close(m.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		load := time.NewTicker(interval)
		defer load.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case tick := <-load.C:
				if time.Since(tick) < interval {
					if err := publisher.RecomputeWLC(ctx); err != nil {
						m.Base.Log().Debug("wlc round deferred", zap.Error(err))
					}
				}
			case <-ticker.C:
				if err := publisher.ReclaimSessions(ctx); err != nil {
					m.Base.Log().Debug("session maintenance deferred", zap.Error(err))
				}
			}
		}
	}()
}
