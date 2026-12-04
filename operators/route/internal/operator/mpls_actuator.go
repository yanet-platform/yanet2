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

// mplsPushTimeout bounds the push of one MPLS table, so a silent route-mpls
// holds the MPLS loop back at most this long per table.
const mplsPushTimeout = 10 * time.Second

// mplsConfigClient replaces a whole route-mpls config.
type mplsConfigClient interface {
	CreateConfig(
		ctx context.Context,
		in *routemplspb.CreateConfigRequest,
		opts ...grpc.CallOption,
	) (*routemplspb.CreateConfigResponse, error)
}

// MPLSActuator applies the desired MPLS state to a single gateway through
// the route-mpls module's CreateConfig.
//
// It runs in a reconcile loop of its own, apart from the L3 one, so an L3
// change never republishes the MPLS tables and an MPLS change never
// republishes the FIBs.
type MPLSActuator struct {
	name    string
	conn    *grpc.ClientConn
	client  mplsConfigClient
	sources MPLSConfig
	log     *zap.Logger
}

// NewMPLSActuator dials the gateway endpoint and returns an actuator that
// publishes MPLS tables with the given tunnel sources.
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

// Apply replaces every route-mpls config the desired state holds with its
// whole table.
//
// A table that lost its last route still goes out, as an empty one, so
// withdrawn tunnels leave the dataplane, whereas a config no feed has
// filled since the operator started is left as installed. Every table is
// attempted despite the failure of another, and a table that route-mpls
// does not accept within mplsPushTimeout counts as failed.
func (m *MPLSActuator) Apply(ctx context.Context, snapshot MPLSSnapshot) error {
	var err error
	for _, name := range slices.Sorted(maps.Keys(snapshot.Tables)) {
		if e := m.push(ctx, name, snapshot.Tables[name]); e != nil {
			err = errors.Join(err, fmt.Errorf("failed to push MPLS table %q to gateway %q: %w", name, m.name, e))
		}
	}
	return err
}

// push replaces one route-mpls config with the table of its routes.
func (m *MPLSActuator) push(ctx context.Context, name string, routes []rib.Route) error {
	rules, skipped := BuildMPLSRules(routes, m.sources)
	if len(skipped) > 0 {
		m.log.Warn("left MPLS routes with an invalid prefix out of the table",
			zap.String("name", name),
			zap.Errors("errors", skipped),
		)
	}

	ctx, cancel := context.WithTimeout(ctx, mplsPushTimeout)
	defer cancel()

	_, err := m.client.CreateConfig(ctx, &routemplspb.CreateConfigRequest{
		Name:  name,
		Rules: rules,
	})
	if err != nil {
		return err
	}

	m.log.Debug("pushed MPLS table to gateway",
		zap.String("name", name),
		zap.Int("rules", len(rules)),
	)
	return nil
}

// mplsGateway is one gateway of the MPLS loop with the readiness scope its
// outcomes go to.
type mplsGateway struct {
	Actuator *MPLSActuator
	// Observe records the outcome of every apply on the gateway.
	Observe func(err error)
}

// mplsFanOut applies the desired MPLS state to every gateway at once and
// joins the failures.
type mplsFanOut struct {
	gateways []mplsGateway
}

// Apply applies the state to every gateway concurrently and records each
// gateway's outcome.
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

// Close closes every gateway's actuator and joins the failures.
func (m *mplsFanOut) Close() error {
	var err error
	for _, gateway := range m.gateways {
		err = errors.Join(err, gateway.Actuator.Close())
	}
	return err
}

// mplsLoop publishes the MPLS tables to every gateway in a reconcile loop of
// its own, apart from the L3 one.
//
// It builds its desired state from the MPLS RIBs only, so an L3 change
// never republishes the MPLS tables, and its failures back off and retry
// without holding the FIBs back. Each gateway reports in its own
// mpls:<gateway> readiness scope.
type mplsLoop struct {
	source     *MPLSSource
	desired    *operator.Rebuilder[MPLSSnapshot]
	fanOut     *mplsFanOut
	reconciler *operator.Reconciler[MPLSSnapshot]
	interval   time.Duration
}

// newMPLSLoop dials every configured gateway and returns the MPLS loop
// publishing the MPLS RIBs the reader lists with the configured sources.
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

// Invalidate tells the loop that the MPLS RIBs changed.
func (m *mplsLoop) Invalidate() {
	m.desired.Invalidate()
}

// Runners returns the loop's rebuilder, its reconciler and the poll of the
// MPLS changes nobody reported, such as routes expired after their feed
// session ended.
func (m *mplsLoop) Runners() []operator.Runner {
	return []operator.Runner{
		m.desired.Run,
		m.reconciler.Run,
		pollChanges(m.source.Changed, m.desired.Invalidate, m.interval),
	}
}

// Close closes every gateway's MPLS actuator.
func (m *mplsLoop) Close() error {
	return m.fanOut.Close()
}
