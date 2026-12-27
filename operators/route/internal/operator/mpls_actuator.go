package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// MPLSActuator publishes the MPLS tables to one gateway through route-mpls
// CreateConfig.
type MPLSActuator struct {
	name        string
	conn        *grpc.ClientConn
	client      *routemplsfb.RouteMPLSServiceClient
	sources     MPLSConfig
	pushTimeout time.Duration
	log         *zap.Logger
}

// NewMPLSActuator dials the gateway and returns an actuator that builds
// tunnels from the given sources.
func NewMPLSActuator(
	cfg operator.GatewayConfig,
	sources MPLSConfig,
	options ...MPLSActuatorOption,
) (*MPLSActuator, error) {
	opts := newMPLSActuatorOptions()
	for _, o := range options {
		o(opts)
	}

	if !sources.Enabled() {
		return nil, errors.New("mpls actuator: tunnel sources are required")
	}

	log := opts.Log.With(zap.String("gateway", cfg.Name))
	conn, err := operator.DialGatewayWith(cfg, opts.DialOptions, xgrpc.WithCertificateStoreLog(log))
	if err != nil {
		return nil, err
	}

	return &MPLSActuator{
		name:        cfg.Name,
		conn:        conn,
		client:      routemplsfb.NewRouteMPLSServiceClient(conn),
		sources:     sources,
		pushTimeout: opts.PushTimeout,
		log:         log,
	}, nil
}

// Close releases the underlying gRPC connection.
func (m *MPLSActuator) Close() error {
	return m.conn.Close()
}

// Apply replaces every route-mpls config of the snapshot with its whole
// table. As with the FIBs, an empty table fails the apply and nothing is published.
func (m *MPLSActuator) Apply(ctx context.Context, snapshot MPLSSnapshot) error {
	var err error
	tables := make([]mplsTable, 0, len(snapshot.Tables))
	for _, name := range slices.Sorted(maps.Keys(snapshot.Tables)) {
		table, e := m.buildTable(name, snapshot.Tables[name])
		if e != nil {
			err = errors.Join(err, e)
			continue
		}
		tables = append(tables, table)
	}
	if err != nil {
		return err
	}

	for _, table := range tables {
		if e := m.push(ctx, table); e != nil {
			err = errors.Join(err, fmt.Errorf("failed to push MPLS table %q to gateway %q: %w", table.Name, m.name, e))
		}
	}
	return err
}

// mplsTable is one route-mpls config ready to push.
type mplsTable struct {
	Name      string
	Request   *xgrpc.FlatBuffer[routemplsfb.CreateConfigRequest]
	RuleCount int
}

// buildTable refuses a table without rules.
func (m *MPLSActuator) buildTable(name string, routes []*rib.Route) (mplsTable, error) {
	request, count, skipped := BuildMPLSTable(name, routes, m.sources)
	if len(skipped) > 0 {
		m.log.Warn("left MPLS routes with an invalid prefix out of the table",
			zap.String("name", name),
			zap.Errors("errors", skipped),
		)
	}

	switch {
	case len(routes) == 0:
		return mplsTable{}, fmt.Errorf("gateway %q MPLS table %q has no routes", m.name, name)
	case count == 0:
		return mplsTable{}, fmt.Errorf(
			"gateway %q MPLS table %q has no valid rules: %d routes skipped",
			m.name, name, len(skipped),
		)
	}
	return mplsTable{Name: name, Request: request, RuleCount: count}, nil
}

func (m *MPLSActuator) push(ctx context.Context, table mplsTable) error {
	ctx, cancel := context.WithTimeout(ctx, m.pushTimeout)
	defer cancel()

	_, err := m.client.CreateConfig(ctx, table.Request)
	if err != nil {
		return err
	}

	m.log.Debug("pushed MPLS table to gateway",
		zap.String("name", table.Name),
		zap.Int("rules", table.RuleCount),
	)
	return nil
}

// mplsGateway is one gateway of the MPLS loop.
type mplsGateway struct {
	Actuator *MPLSActuator
	// Observe records each apply outcome in the gateway's readiness scope.
	Observe func(err error)
}

// mplsFanOut applies the MPLS state to every gateway at once.
type mplsFanOut struct {
	Source   *MPLSSource
	gateways []mplsGateway
}

func (m *mplsFanOut) Apply(ctx context.Context, _ struct{}) error {
	// Take one snapshot for all gateways after the previous push completes.
	snapshot := m.Source.Build()
	errs := make([]error, len(m.gateways))

	var wg errgroup.Group
	for idx, gateway := range m.gateways {
		wg.Go(func() error {
			errs[idx] = gateway.Actuator.Apply(ctx, snapshot)
			gateway.Observe(errs[idx])
			return nil
		})
	}
	_ = wg.Wait()

	return errors.Join(errs...)
}

func (m *mplsFanOut) Close() error {
	var err error
	for _, gateway := range m.gateways {
		err = errors.Join(err, gateway.Actuator.Close())
	}
	return err
}

// mplsLoop publishes the MPLS tables in a reconcile loop of its own, so an
// L3 change never republishes them and their failures never hold the FIBs
// back.
type mplsLoop struct {
	changed    chan struct{}
	desired    *operator.Latest[struct{}]
	fanOut     *mplsFanOut
	reconciler *operator.Reconciler[struct{}]
	interval   time.Duration
}

// newMPLSLoop dials every configured gateway and returns the MPLS loop.
func newMPLSLoop(
	cfg *Config,
	reader mplsRIBReader,
	tracker *readiness.Tracker,
	options ...mplsLoopOption,
) (*mplsLoop, error) {
	opts := newMPLSLoopOptions()
	for _, o := range options {
		o(opts)
	}

	if err := cfg.MPLS.Validate(); err != nil {
		return nil, fmt.Errorf("invalid MPLS config: %w", err)
	}

	gateways := make([]mplsGateway, 0, len(cfg.Gateways))
	for _, gw := range cfg.Gateways {
		actuator, err := NewMPLSActuator(
			gw,
			cfg.MPLS,
			WithMPLSActuatorLog(opts.Log),
			WithMPLSActuatorDialOptions(opts.DialOptions...),
			WithMPLSActuatorPushTimeout(cfg.MPLS.PushTimeout),
		)
		if err != nil {
			for _, gateway := range gateways {
				_ = gateway.Actuator.Close()
			}
			return nil, fmt.Errorf("failed to construct MPLS actuator %q: %w", gw.Name, err)
		}

		scope := mplsScope(gw.Name)
		gateways = append(gateways, mplsGateway{
			Actuator: actuator,
			Observe: func(err error) {
				tracker.Observe(scope, err)
			},
		})
	}
	fanOut := &mplsFanOut{Source: NewMPLSSource(reader), gateways: gateways}
	desired := operator.NewLatest[struct{}]()
	reconciler := operator.NewReconciler(
		fanOut,
		desired,
		operator.WithReconcileInterval(reconcileInterval(cfg)),
		operator.WithReconcileBackoff(
			cfg.Reconcile.InitialBackoff.Unwrap(),
			cfg.Reconcile.MaxBackoff.Unwrap(),
		),
		operator.WithReconcilerLog(opts.Log.With(zap.String("loop", "mpls"))),
	)

	return &mplsLoop{
		changed:    make(chan struct{}, 1),
		desired:    desired,
		fanOut:     fanOut,
		reconciler: reconciler,
		interval:   reconcileInterval(cfg),
	}, nil
}

func (m *mplsLoop) Invalidate() {
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// signalChanges keeps the rebuild window but publishes only wakeups. A slow
// apply can skip every intermediate version and read the latest best routes.
func (m *mplsLoop) signalChanges(ctx context.Context) error {
	for {
		m.desired.Publish(struct{}{})
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(operator.RebuildWindow):
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-m.changed:
		}
	}
}

// needsWakeup skips the fallback poll while a pending publication
// already guarantees a fresh snapshot for all gateways.
func (m *mplsLoop) needsWakeup() bool {
	select {
	case <-m.desired.Loaded():
		return m.fanOut.Source.Changed()
	default:
		return false
	}
}

// Runners returns the MPLS change notifier, reconciler and fallback poll.
func (m *mplsLoop) Runners() []operator.Runner {
	return []operator.Runner{
		m.signalChanges,
		m.reconciler.Run,
		pollChanges(m.needsWakeup, m.Invalidate, m.interval),
	}
}

func (m *mplsLoop) Close() error {
	return m.fanOut.Close()
}
