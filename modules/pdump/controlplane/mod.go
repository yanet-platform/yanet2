package pdump

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpf"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	ring "github.com/yanet-platform/yanet2/objects/ring/controlplane"
)

// Option configures the PdumpModule constructor.
type Option func(*moduleOptions)

// moduleOptions holds the optional parameters of the PdumpModule
// constructor.
type moduleOptions struct {
	Base          []modulebase.Option
	UpdateOptions []cpconfig.UpdateOption
}

// WithLog sets the logger for the pdump module.
func WithLog(log *zap.Logger) Option {
	return func(o *moduleOptions) {
		o.Base = append(o.Base, modulebase.WithLog(log))
	}
}

// WithReadyDeadline bounds the pdump module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return func(o *moduleOptions) {
		o.Base = append(o.Base, modulebase.WithReadyDeadline(deadline))
	}
}

// WithUpdateOptions passes the options to every publication and delete of
// the startup cleanup and of both services.
//
// A dataplane whose workers take their contexts themselves needs none.
func WithUpdateOptions(updates ...cpconfig.UpdateOption) Option {
	return func(o *moduleOptions) {
		o.UpdateOptions = updates
	}
}

// PdumpModule is a control-plane component of a packet dump module.
//
// It also hosts the ring service. That service owns the standalone named
// rings created through this agent and streams their records.
type PdumpModule struct {
	*modulebase.Base

	service *PdumpService
	rings   *ring.RingService
	log     *zap.Logger
}

// newModuleOptions applies the options.
func newModuleOptions(options []Option) *moduleOptions {
	opts := &moduleOptions{}
	for _, option := range options {
		option(opts)
	}
	return opts
}

// NewPdumpModule discards predecessor capture state before serving requests.
//
// The previous control plane must have stopped and startup must be the exclusive
// writer of the target names. Completed removals are not rolled back on error.
func NewPdumpModule(cfg *Config, options ...Option) (*PdumpModule, error) {
	opts := newModuleOptions(options)
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, moduleType, cfg.Endpoint.Unwrap(), opts.Base...)
	if err != nil {
		return nil, err
	}
	service, rings, err := newModule(base, base.NativeAgent(), cfg, opts)
	if err != nil {
		return nil, err
	}
	return &PdumpModule{
		Base:    base,
		service: service,
		rings:   rings,
		log:     base.Log(),
	}, nil
}

// moduleBase is what the module's construction needs from its base.
type moduleBase interface {
	Log() *zap.Logger
	AddService(name string, register func(*grpc.Server))
	Close() error
}

// newModule runs the startup cleanup as the owner, warns about the stale
// rings it kept, and adds the pdump and ring services to the base, both
// publishing with the update options.
//
// A failed cleanup closes the base and returns the cleanup's error.
func newModule(
	base moduleBase,
	owner *agent.Agent,
	cfg *Config,
	opts *moduleOptions,
) (*PdumpService, *ring.RingService, error) {
	retained, err := CleanupStale(owner, opts.UpdateOptions...)
	for _, ring := range retained {
		base.Log().Warn("retained stale ring with published consumers",
			zap.String("ring", ring.Name), zap.Error(ring.Err),
		)
	}
	if err != nil {
		return nil, nil, errors.Join(
			fmt.Errorf("failed to clean up stale pdump state: %w", err),
			base.Close(),
		)
	}

	ringService := ring.NewRingService(owner, ring.WithLog(base.Log()), ring.WithUpdateOptions(opts.UpdateOptions...))
	compiler := cbpf.NewCompiler(cbpf.WithLog(base.Log()), cbpf.WithDebugEBPF(cfg.DebugEBPF))

	service := NewPdumpService(
		NewBackend(owner, compiler, opts.UpdateOptions...),
		newRingOwner(ringService),
		WithPdumpServiceLog(base.Log()),
	)
	base.AddService(pdumpfb.PdumpService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		pdumpfb.RegisterPdumpServiceServer(server, service)
	},
	)
	base.AddService(ring.ServiceName, func(server *grpc.Server) {
		ringService.Register(server)
	},
	)
	return service, ringService, nil
}

// Run runs the module until the specified context is canceled.
// Implements the gateway.BackgroundService interface.
func (m *PdumpModule) Run(ctx context.Context) error {
	<-ctx.Done()
	m.log.Info("closing pdump service")
	m.rings.Shutdown()
	return nil
}
