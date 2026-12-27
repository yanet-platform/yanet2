package operator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// StaticCall applies an immutable request on any of the operator's gateway
// connections. Reconcile passes on different gateways can run concurrently.
type StaticCall func(context.Context, grpc.ClientConnInterface) error

// StaticTarget is one module config pushed to every gateway on each
// reconcile pass, or one function published after every config, or both.
type StaticTarget struct {
	// Name labels the target in logs and errors, the module config's name
	// for the module operators.
	Name string
	// Call applies the module config. A function-only target leaves it nil.
	Call StaticCall
	// Function is published after the configs, nil when the target owns
	// none.
	Function *ynfb.FunctionT
	// IgnorePdump leaves pdump modules on both sides out of the function
	// comparison.
	IgnorePdump bool
}

// StaticConfig is the part of an operator's configuration the static module
// operator consumes.
type StaticConfig struct {
	// Server is where the operator serves its readiness and metrics.
	Server GRPCServerConfig
	// Gateways lists the gateways every target is pushed to.
	Gateways []GatewayConfig
	// Register paces the registration heartbeat to the gateways.
	Register RegisterConfig
	// Reconcile paces the push and its retries.
	Reconcile ReconcileConfig
}

type staticOptions struct {
	Reload *staticReloadOptions
	// Log is the logger the operator and its parts share.
	Log *zap.Logger
}

type staticReloadOptions struct {
	Interval time.Duration
	Load     func() ([]StaticTarget, error)
}

func newStaticOptions() *staticOptions {
	return &staticOptions{
		Log: zap.NewNop(),
	}
}

// StaticOption configures NewStaticModuleOperator.
type StaticOption func(*staticOptions)

// WithStaticLog sets the logger for the static module operator.
func WithStaticLog(log *zap.Logger) StaticOption {
	return func(o *staticOptions) {
		o.Log = log
	}
}

// WithStaticReload polls a source independently of gateway reconciliation.
//
// A nil snapshot means no change. Failed loads or invalid targets preserve
// the previous desired state and are retried at the next positive interval.
func WithStaticReload(interval time.Duration, load func() ([]StaticTarget, error)) StaticOption {
	return func(o *staticOptions) {
		o.Reload = &staticReloadOptions{Interval: interval, Load: load}
	}
}

// NewStaticModuleOperator builds an operator that pushes targets to every
// gateway on each reconcile pass and reports readiness and metrics under name.
func NewStaticModuleOperator(
	name string,
	cfg StaticConfig,
	targets []StaticTarget,
	options ...StaticOption,
) (Runnable, error) {
	opts := newStaticOptions()
	for _, o := range options {
		o(opts)
	}
	log := opts.Log.With(zap.String("operator", name))

	if name == "" || strings.ContainsAny(name, "/ ") {
		return nil, fmt.Errorf("operator name %q must be a single word without slashes", name)
	}
	if len(cfg.Gateways) == 0 {
		return nil, errors.New("at least one gateway must be configured")
	}
	if opts.Reload != nil && (opts.Reload.Interval <= 0 || opts.Reload.Load == nil) {
		return nil, errors.New("reload requires a positive interval and a loader")
	}
	state, err := staticTargets(targets)
	if err != nil {
		return nil, err
	}

	tracker := readiness.NewTracker(
		staticScopes(cfg),
		readiness.WithDrainLatch(),
		readiness.WithLog(log),
	)
	gateways := make([]Target[[]preparedTarget], 0, len(cfg.Gateways))
	for _, gw := range cfg.Gateways {
		gatewayLog := log.With(zap.String("gateway", gw.Name))
		conn, err := DialGateway(gw, xgrpc.WithCertificateStoreLog(gatewayLog))
		if err != nil {
			for _, gateway := range gateways {
				_ = gateway.Actuator.Close()
			}
			return nil, err
		}
		gateways = append(gateways, Target[[]preparedTarget]{
			Name: gw.Name,
			Actuator: &staticGatewayActuator{
				name:      gw.Name,
				conn:      conn,
				functions: ynfb.NewFunctionServiceClient(conn),
				log:       gatewayLog,
			},
			Scope: staticScope(gw.Name),
		})
	}

	desired := NewLatest[[]preparedTarget]()
	desired.Publish(state)
	var workers []Runner
	if opts.Reload != nil {
		workers = append(workers, func(ctx context.Context) error {
			ticker := time.NewTicker(opts.Reload.Interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
				}
				targets, err := opts.Reload.Load()
				var prepared []preparedTarget
				if err == nil && targets != nil {
					prepared, err = staticTargets(targets)
				}
				if err != nil {
					log.Warn("failed to reload module configs", zap.Error(err))
					continue
				}
				if prepared != nil {
					desired.Publish(prepared)
					log.Info("reloaded module configs")
				}
			}
		})
	}

	return NewOperator(
		gateways,
		desired,
		WithGRPCServer(cfg.Server),
		WithReadiness(name, tracker),
		WithMetrics(MetricsConfig{
			Name:   name,
			Prefix: "generic_operator",
			Labels: []metrics.Label{{Name: "operator", Value: name}},
		}),
		WithGateways(cfg.Register, cfg.Gateways...),
		WithLog(log),
		WithReconcile(cfg.Reconcile),
		WithWorkers(workers...),
	), nil
}

type preparedTarget struct {
	Name        string
	Call        StaticCall
	Function    *ynfb.UpdateFunctionRequest
	IgnorePdump bool
}

// staticTargets validates the snapshot and freezes the functions for publication.
func staticTargets(targets []StaticTarget) ([]preparedTarget, error) {
	if len(targets) == 0 {
		return nil, errors.New("at least one target must be configured")
	}

	functions := map[string]bool{}
	out := make([]preparedTarget, 0, len(targets))
	for idx, target := range targets {
		if target.Call == nil && target.Function == nil {
			return nil, fmt.Errorf("target %d: neither a method nor a function", idx)
		}
		if target.Name == "" {
			target.Name = fmt.Sprintf("target %d", idx)
		}
		prepared := preparedTarget{Name: target.Name, Call: target.Call, IgnorePdump: target.IgnorePdump}
		if target.Function != nil {
			if target.Function.Id == nil || target.Function.Id.Name == "" {
				return nil, fmt.Errorf("target %d: the function has no name", idx)
			}
			name := target.Function.Id.Name
			if len(target.Function.Chains) == 0 {
				return nil, fmt.Errorf("target %d: function %q has no chains", idx, name)
			}
			if functions[name] {
				return nil, fmt.Errorf("target %d: function %q is declared twice", idx, name)
			}
			functions[name] = true
			prepared.Function = ynfb.NewFunctionUpdate(target.Function)
		}
		out = append(out, prepared)
	}
	return out, nil
}

// staticScopes gives every gateway a readiness scope refreshed at the
// reconcile cadence.
func staticScopes(cfg StaticConfig) []readiness.ScopeSpec {
	specs := make([]readiness.ScopeSpec, len(cfg.Gateways))
	for idx, gw := range cfg.Gateways {
		specs[idx] = readiness.ScopeSpec{
			Name:                        staticScope(gw.Name),
			ExpectedObservationInterval: cfg.Reconcile.Interval.Unwrap(),
		}
	}
	return specs
}

// staticScope names the readiness scope of a gateway: whether every target
// applies there.
func staticScope(gateway string) string {
	return "config:" + gateway
}

// staticGatewayActuator pushes the targets to one gateway: every module
// config first, then every function.
type staticGatewayActuator struct {
	name      string
	conn      *grpc.ClientConn
	functions *ynfb.FunctionServiceClient
	log       *zap.Logger
}

// Apply tries every target regardless of partial failures and joins the
// errors, leaving the retry to the reconcile loop.
func (m *staticGatewayActuator) Apply(ctx context.Context, targets []preparedTarget) error {
	var err error
	for _, target := range targets {
		if target.Call == nil {
			continue
		}
		if e := target.Call(ctx, m.conn); e != nil {
			err = errors.Join(err, fmt.Errorf(
				"failed to apply %s to gateway %q: %w", target.Name, m.name, e,
			))
		}
	}

	for _, target := range targets {
		if target.Function == nil {
			continue
		}
		options := []FunctionActuatorOption{WithFunctionLog(m.log)}
		if target.IgnorePdump {
			options = append(options, WithIgnorePDump())
		}
		if e := NewFunctionActuator(m.functions, options...).Apply(ctx, target.Function); e != nil {
			err = errors.Join(err, fmt.Errorf(
				"failed to update function %q on gateway %q: %w", target.Function.Function(nil).Id(nil).Name(), m.name, e,
			))
		}
	}

	return err
}

func (m *staticGatewayActuator) Close() error {
	return m.conn.Close()
}

// NewReadinessServiceRegistrar serves the shared readiness contract under
// the operator's own name.
func NewReadinessServiceRegistrar(name string, tracker *readiness.Tracker) ServiceRegistrar {
	return func(server *grpc.Server) string {
		desc := ynfb.ReadinessService_ServiceDesc
		desc.ServiceName = ReadinessServiceName(name)
		server.RegisterService(&desc, readiness.NewService(tracker))
		return desc.ServiceName
	}
}

// ReadinessServiceName identifies an operator's scoped readiness API.
func ReadinessServiceName(name string) string {
	return "operators." + name + ".operatorfb.v1.ReadinessService"
}
