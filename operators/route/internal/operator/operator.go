package operator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/readiness"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

// ribReadiness drives the rib readiness scope (and, when BIRD is expected,
// the bird-session scope) from FeedRIB session signals and a sampling loop.
type ribReadiness interface {
	OnSessionStart(name string, sessionID uint64)
	OnUpdate(n int)
	OnSessionEnd(name string, sessionID uint64)
	Run(ctx context.Context) error
}

const (
	// staticTablePriority is the default priority assigned to entries in
	// the built-in "static" neighbour table.
	staticTablePriority = 10
)

// Operator is the route operator's thin wrapper around the generic
// operator framework.
type Operator struct {
	cfg        *Config
	app        *operator.Operator[RouteSnapshot]
	routeSvc   *RouteService
	neighTable *neigh.NeighTable
	source     *RouteSource
	// mpls is nil without MPLS sources.
	mpls *mplsLoop
	log  *zap.Logger
}

// NewOperator constructs an Operator from the supplied configuration.
func NewOperator(cfg *Config, options ...Option) (*Operator, error) {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	log := opts.Log

	moduleName := cfg.Function.Module.Unwrap()

	routeRIBStore := newRIBStore(withRIBStoreLog(log))
	mplsRIBStore := newMPLSRIBStore(withRIBStoreLog(log))

	tracker := readiness.NewTracker(readinessScopeSpecs(cfg, moduleName),
		readiness.WithDrainLatch(),
		readiness.WithLog(log.With(zap.String("operator", "route"))),
	)

	// The neighbour table invalidates the desired state and the state is
	// built from that table, so the sender is bound once both exist.
	invalidateOnNeighbours := func() {}
	neighTable := neigh.NewNeighTable(
		neigh.WithTableOnChanged(func() { invalidateOnNeighbours() }),
		neigh.WithTableConnectedHosts(cfg.ConnectedHosts),
	)
	if _, err := neighTable.CreateSource("static", staticTablePriority, true); err != nil {
		return nil, fmt.Errorf("failed to create static neighbour source: %w", err)
	}

	source := NewRouteSource(neighTable, routeRIBStore)
	desired := operator.NewRebuilder(source.Build)
	invalidateOnNeighbours = desired.Invalidate

	metricsOptions := []MetricsOption{}
	if !cfg.NetlinkMonitor.Disabled {
		metricsOptions = append(metricsOptions, WithNetlinkMonitorMetrics())
	}
	metrics := opts.Metrics(routeRIBStore, neighTable, metricsOptions...)

	// Propagate the neighbours scope based on netlink monitor config, and
	// construct the monitor itself only when it is enabled.
	var neighMonitor *neigh.NeighMonitor
	if cfg.NetlinkMonitor.Disabled {
		tracker.Set("neighbours", readinessfb.StateSTATE_READY)
	} else {
		// Seed the neighbours scope at NOT_READY(SYNCING) before the monitor starts.
		tracker.SetWithReason("neighbours",
			readinessfb.StateSTATE_NOT_READY,
			&readinessfb.ReasonT{Code: "SYNCING"},
		)
		neighOpts := []neigh.Option{
			neigh.WithLog(log),
			neigh.WithOnSynced(func() {
				tracker.Set("neighbours", readinessfb.StateSTATE_READY)
				metrics.OnNeighbourSynced()
			}),
			neigh.WithOnError(func(err error) {
				tracker.SetWithReason("neighbours",
					readinessfb.StateSTATE_DEGRADED,
					&readinessfb.ReasonT{Code: "RESYNC", Message: err.Error()},
				)
				metrics.OnNeighbourError(err)
			}),
			neigh.WithOnResynced(func() {
				tracker.Set("neighbours", readinessfb.StateSTATE_READY)
				metrics.OnNeighbourResynced()
			}),
			neigh.WithOnHealthy(func() {
				tracker.Touch("neighbours")
				metrics.OnNeighbourHealthy()
			}),
		}

		monitor, err := newNeighbourMonitor(cfg, neighTable, neighOpts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create neighbour monitor: %w", err)
		}
		neighMonitor = monitor
	}

	// The loop dials the gateways, so it is built after the steps that fail
	// without closing it.
	var mpls *mplsLoop
	invalidateMPLS := func() {}
	if cfg.MPLS.Enabled() {
		loop, err := newMPLSLoop(cfg, mplsRIBStore, tracker,
			withMPLSLoopLog(log),
			withMPLSLoopDialOptions(opts.GatewayDialOptions...),
		)
		if err != nil {
			return nil, err
		}
		mpls = loop
		invalidateMPLS = mpls.Invalidate
	}

	ribHelper := newRIBReadiness(cfg.Readiness, routeRIBStore, moduleName, tracker, withRIBReadinessLog(log))

	routeSvc := NewRouteService(
		neighTable,
		WithRouteServiceRIBStore(routeRIBStore),
		WithRouteServiceMPLSRIBStore(mplsRIBStore),
		WithRouteServiceRIBTTL(ribTTL(cfg)),
		WithRouteServiceOnChanged(desired.Invalidate),
		WithRouteServiceOnMPLSChanged(invalidateMPLS),
		WithRouteServiceLog(log),
		WithRouteServiceConfiguredModules(moduleName),
		WithRouteServiceWeightCommunity(cfg.MPLS.WeightCommunity.Community()),
		WithRouteServiceOnRIBSessionStart(func(name string, sessionID uint64) {
			ribHelper.OnSessionStart(name, sessionID)
			metrics.OnRIBSessionStart(name, sessionID)
		}),
		WithRouteServiceOnRIBUpdate(func(n int) {
			ribHelper.OnUpdate(n)
			metrics.OnRIBUpdate(n)
		}),
		WithRouteServiceOnRIBSessionEnd(func(name string, sessionID uint64) {
			ribHelper.OnSessionEnd(name, sessionID)
			metrics.OnRIBSessionEnd(name, sessionID)
		}),
	)

	neighbourOptions := []NeighbourServiceOption{}
	if cfg.NetlinkMonitor.Disabled {
		neighbourOptions = append(neighbourOptions, WithNeighbourServiceOnSnapshot(func() {
			tracker.Touch("neighbours")
		}))
	}
	neighbourSvc := NewNeighbourService(neighTable, neighbourOptions...)
	operatorSvc := NewRouteOperatorService()

	gateways := make([]operator.Target[RouteSnapshot], 0, len(cfg.Gateways))
	for _, gw := range cfg.Gateways {
		actuator, err := NewGatewayActuator(
			gw,
			WithGatewayActuatorLog(log),
			WithGatewayActuatorFunction(cfg.Function),
			WithGatewayActuatorDevices(cfg.GatewayDevices[gw.Name]),
			WithGatewayActuatorStaticRoutes(cfg.Static.Routes),
			WithGatewayActuatorExpectBird(cfg.Readiness.ExpectBird),
			WithGatewayActuatorConnectedHosts(cfg.ConnectedHosts),
			WithGatewayActuatorOnFIBBuilt(metrics.Gateway(gw.Name).OnFIBBuilt),
			WithGatewayActuatorDialOptions(opts.GatewayDialOptions...),
		)
		if err != nil {
			for _, gateway := range gateways {
				_ = gateway.Actuator.Close()
			}
			if mpls != nil {
				_ = mpls.Close()
			}
			return nil, fmt.Errorf("failed to construct gateway actuator %q: %w", gw.Name, err)
		}

		gateways = append(gateways, operator.Target[RouteSnapshot]{
			Name:     gw.Name,
			Actuator: actuator,
			Scope:    fibScope(gw.Name, moduleName),
		})
	}

	services := []operator.ServiceRegistrar{
		func(s *grpc.Server) string {
			operatorpb.RegisterRouteServiceServer(s, routeSvc)
			return operatorpb.RouteService_ServiceDesc.ServiceName
		},
		func(s *grpc.Server) string {
			operatorfb.RegisterNeighbourServiceServer(s, neighbourSvc)
			return operatorfb.NeighbourService_ServiceDesc.ServiceName
		},
		func(s *grpc.Server) string {
			operatorpb.RegisterRouteOperatorServiceServer(s, operatorSvc)
			return operatorpb.RouteOperatorService_ServiceDesc.ServiceName
		},
	}

	workers := []operator.Runner{
		desired.Run,
		pollChanges(source.Changed, desired.Invalidate, reconcileInterval(cfg)),
		ribHelper.Run,
	}
	if !cfg.NetlinkMonitor.Disabled {
		workers = append(workers, neighMonitor.Run)
	}
	if mpls != nil {
		workers = append(workers, mpls.Runners()...)
	}

	// A whole neighbour table travels in one RPC. Match the gateway limit.
	server := cfg.Server
	server.MaxReceiveMessageSize = 256 * 1024 * 1024
	app := operator.NewOperator(
		gateways,
		desired.Latest(),
		operator.WithGRPCServer(server, services...),
		operator.WithListener(opts.Listener),
		operator.WithGatewayDialOptions(opts.GatewayDialOptions...),
		operator.WithReadiness("route", tracker),
		operator.WithMetrics(operator.MetricsConfig{Name: "route", Prefix: "route_operator"}, metrics),
		operator.WithLog(log),
		operator.WithReconcile(cfg.Reconcile),
		operator.WithGateways(cfg.Register, cfg.Gateways...),
		operator.WithPreRun(func(ctx context.Context) error {
			return applyStaticSeed(cfg, routeSvc, neighTable)
		}),
		operator.WithWorkers(workers...),
	)

	return &Operator{
		cfg:        cfg,
		app:        app,
		routeSvc:   routeSvc,
		neighTable: neighTable,
		source:     source,
		mpls:       mpls,
		log:        log,
	}, nil
}

// pollChanges reports, once per interval, the RIB changes nobody reported,
// such as routes added without a flush or expired after their feed session
// ended.
func pollChanges(changed func() bool, invalidate func(), interval time.Duration) operator.Runner {
	return func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				if changed() {
					invalidate()
				}
			}
		}
	}
}

// reconcileInterval returns the configured reconcile interval, or the
// default the reconcile loop falls back to for a non-positive one.
func reconcileInterval(cfg *Config) time.Duration {
	if interval := cfg.Reconcile.Interval.Unwrap(); interval > 0 {
		return interval
	}

	return operator.DefaultReconcileInterval
}

// ribTTL returns the configured RIB TTL or the default if unset.
func ribTTL(cfg *Config) time.Duration {
	if cfg.RIBTTL > 0 {
		return cfg.RIBTTL
	}

	return DefaultRIBTTL
}

// newNeighbourMonitor constructs the netlink-backed neighbour monitor.
//
// Callers must only invoke this when the netlink monitor is enabled in
// the config.
func newNeighbourMonitor(
	cfg *Config,
	neighTable *neigh.NeighTable,
	extraOpts ...neigh.Option,
) (*neigh.NeighMonitor, error) {
	source, err := neighTable.CreateSource(
		cfg.NetlinkMonitor.TableName,
		cfg.NetlinkMonitor.DefaultPriority,
		true,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create kernel neighbour source: %w", err)
	}

	opts := append([]neigh.Option{
		neigh.WithLinkMap(cfg.LinkMap),
	}, extraOpts...)

	monitor := neigh.NewNeighMonitor(neighTable, source, opts...)

	return monitor, nil
}

// Close releases resources owned by the operator.
func (m *Operator) Close() error {
	if err := m.routeSvc.Close(); err != nil {
		m.log.Warn("failed to close route service", zap.Error(err))
	}
	var err error
	if m.mpls != nil {
		err = m.mpls.Close()
	}
	return errors.Join(err, m.app.Close())
}

// Run drives the operator until the supplied context is cancelled.
func (m *Operator) Run(ctx context.Context) error {
	return m.app.Run(ctx)
}

// applyStaticSeed seeds the operator state from the YAML static config.
func applyStaticSeed(
	cfg *Config,
	routeSvc *RouteService,
	neighTable *neigh.NeighTable,
) error {
	module := cfg.Function.Module.Unwrap()
	for _, route := range cfg.Static.Routes {
		prefix, err := netip.ParsePrefix(route.Prefix)
		if err != nil {
			return fmt.Errorf("failed to parse static route prefix %q: %w", route.Prefix, err)
		}

		nexthop, err := netip.ParseAddr(route.NexthopAddr)
		if err != nil {
			return fmt.Errorf("failed to parse static route nexthop %q: %w", route.NexthopAddr, err)
		}

		holder := routeSvc.getOrCreateRib(module)
		if err := holder.AddUnicastRoute(prefix, nexthop, rib.RouteSourceStatic); err != nil {
			return fmt.Errorf("failed to seed static route %s via %s: %w", prefix, nexthop, err)
		}
	}

	if len(cfg.Static.Neighbours) > 0 {
		grouped := map[string][]neigh.NeighbourEntry{}
		for _, n := range cfg.Static.Neighbours {
			table := n.Table
			if table == "" {
				table = defaultStaticTable
			}

			addr, err := netip.ParseAddr(n.NextHop)
			if err != nil {
				return fmt.Errorf("failed to parse static neighbour next_hop %q: %w", n.NextHop, err)
			}

			linkMAC, err := parseMAC(n.LinkAddr)
			if err != nil {
				return fmt.Errorf("failed to parse static neighbour link_addr %q: %w", n.LinkAddr, err)
			}

			hwMAC, err := parseMAC(n.HardwareAddr)
			if err != nil {
				return fmt.Errorf("failed to parse static neighbour hardware_addr %q: %w", n.HardwareAddr, err)
			}

			grouped[table] = append(grouped[table], neigh.NeighbourEntry{
				NextHop: addr,
				HardwareRoute: neigh.HardwareRoute{
					SourceMAC:      hwMAC,
					DestinationMAC: linkMAC,
					Device:         n.Device,
				},
				UpdatedAt: time.Now(),
				State:     neigh.NeighbourStatePermanent,
				Priority:  n.Priority,
			})
		}

		for table, entries := range grouped {
			if err := neighTable.Add(table, entries); err != nil {
				return fmt.Errorf("failed to seed neighbours into table %q: %w", table, err)
			}
		}
	}

	return nil
}

// parseMAC parses an EUI-48 MAC address into a 6-byte array.
func parseMAC(s string) ([6]byte, error) {
	hw, err := net.ParseMAC(s)
	if err != nil {
		return [6]byte{}, err
	}
	if len(hw) != 6 {
		return [6]byte{}, fmt.Errorf("expected 6-byte MAC, got %d bytes", len(hw))
	}
	return [6]byte(hw), nil
}

// fibScope names the readiness scope of the module's FIB on a gateway.
func fibScope(gateway, module string) string {
	return fmt.Sprintf("fib:%s:%s", gateway, module)
}

// mplsScope names the readiness scope of the MPLS tables on a gateway.
func mplsScope(gateway string) string {
	return fmt.Sprintf("mpls:%s", gateway)
}

// readinessScopeSpecs maps each readiness source to its nominal cadence.
// External publishers have no configured observation cadence here.
func readinessScopeSpecs(cfg *Config, moduleName string) []readiness.ScopeSpec {
	fibInterval := cfg.Reconcile.Interval.Unwrap()
	specs := make([]readiness.ScopeSpec, 0, 2*len(cfg.Gateways)+3)
	for _, gw := range cfg.Gateways {
		specs = append(specs, readiness.ScopeSpec{
			Name:                        fibScope(gw.Name, moduleName),
			ExpectedObservationInterval: fibInterval,
		})
		if cfg.MPLS.Enabled() {
			specs = append(specs, readiness.ScopeSpec{
				Name:                        mplsScope(gw.Name),
				ExpectedObservationInterval: fibInterval,
			})
		}
	}
	neighbours := readiness.ScopeSpec{Name: "neighbours"}
	if !cfg.NetlinkMonitor.Disabled {
		neighbours.ExpectedObservationInterval = neigh.DefaultUpdateInterval
	}
	specs = append(specs,
		neighbours,
		readiness.ScopeSpec{
			Name:                        "rib",
			ExpectedObservationInterval: cfg.Readiness.SampleInterval,
		},
	)
	if cfg.Readiness.ExpectBird {
		specs = append(specs, readiness.ScopeSpec{
			Name:                        "bird-session",
			ExpectedObservationInterval: cfg.Readiness.SampleInterval,
		})
	}
	return specs
}
