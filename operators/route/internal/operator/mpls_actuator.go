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
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// mplsPushTimeout bounds the push of one MPLS table.
const mplsPushTimeout = 10 * time.Second

// MPLSActuator publishes the MPLS tables to one gateway through route-mpls
// CreateConfig.
type MPLSActuator struct {
	name    string
	conn    *grpc.ClientConn
	client  routemplspb.RouteMPLSServiceClient
	sources MPLSConfig
	log     *zap.Logger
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
		name:    cfg.Name,
		conn:    conn,
		client:  routemplspb.NewRouteMPLSServiceClient(conn),
		sources: sources,
		log:     log,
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
	Name  string
	Rules []*routemplspb.Rule
}

// buildTable refuses a table without rules.
func (m *MPLSActuator) buildTable(name string, routes []rib.Route) (mplsTable, error) {
	rules, skipped := BuildMPLSRules(routes, m.sources)
	if len(skipped) > 0 {
		m.log.Warn("left MPLS routes with an invalid prefix out of the table",
			zap.String("name", name),
			zap.Errors("errors", skipped),
		)
	}

	switch {
	case len(routes) == 0:
		return mplsTable{}, fmt.Errorf("gateway %q MPLS table %q has no routes", m.name, name)
	case len(rules) == 0:
		return mplsTable{}, fmt.Errorf(
			"gateway %q MPLS table %q has no valid rules: %d routes skipped",
			m.name, name, len(skipped),
		)
	}
	return mplsTable{Name: name, Rules: rules}, nil
}

func (m *MPLSActuator) push(ctx context.Context, table mplsTable) error {
	ctx, cancel := context.WithTimeout(ctx, mplsPushTimeout)
	defer cancel()

	_, err := m.client.CreateConfig(ctx, &routemplspb.CreateConfigRequest{
		Name:  table.Name,
		Rules: table.Rules,
	})
	if err != nil {
		return err
	}

	m.log.Debug("pushed MPLS table to gateway",
		zap.String("name", table.Name),
		zap.Int("rules", len(table.Rules)),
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
	gateways []mplsGateway
}

func (m *mplsFanOut) Apply(ctx context.Context, snapshot MPLSSnapshot) error {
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
	source     *MPLSSource
	desired    *operator.Rebuilder[MPLSSnapshot]
	fanOut     *mplsFanOut
	reconciler *operator.Reconciler[MPLSSnapshot]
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

	gateways := make([]mplsGateway, 0, len(cfg.Gateways))
	for _, gw := range cfg.Gateways {
		actuator, err := NewMPLSActuator(
			gw,
			cfg.MPLS,
			WithMPLSActuatorLog(opts.Log),
			WithMPLSActuatorDialOptions(opts.DialOptions...),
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
	fanOut := &mplsFanOut{gateways: gateways}

	source := NewMPLSSource(reader)
	desired := operator.NewRebuilder(source.Build)
	reconciler := operator.NewReconciler(
		fanOut,
		desired.Latest(),
		operator.WithReconcileInterval(reconcileInterval(cfg)),
		operator.WithReconcileBackoff(
			cfg.Reconcile.InitialBackoff.Unwrap(),
			cfg.Reconcile.MaxBackoff.Unwrap(),
		),
		operator.WithReconcilerLog(opts.Log.With(zap.String("loop", "mpls"))),
	)

	return &mplsLoop{
		source:     source,
		desired:    desired,
		fanOut:     fanOut,
		reconciler: reconciler,
		interval:   reconcileInterval(cfg),
	}, nil
}

func (m *mplsLoop) Invalidate() {
	m.desired.Invalidate()
}

// Runners returns the loop's rebuilder, reconciler and poll of unreported
// MPLS changes.
func (m *mplsLoop) Runners() []operator.Runner {
	return []operator.Runner{
		m.desired.Run,
		m.reconciler.Run,
		pollChanges(m.source.Changed, m.desired.Invalidate, m.interval),
	}
}

func (m *mplsLoop) Close() error {
	return m.fanOut.Close()
}
