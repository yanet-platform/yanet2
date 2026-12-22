package operator

import (
	"net"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

type options struct {
	Log     *zap.Logger
	Metrics MetricsFactory
	// Listener is nil when the operator binds its server endpoint.
	Listener net.Listener
	// GatewayDialOptions follow the defaults of every gateway connection.
	GatewayDialOptions []grpc.DialOption
}

func newOptions() *options {
	return &options{
		Log:     zap.NewNop(),
		Metrics: NewMetrics,
	}
}

// Option configures NewOperator.
type Option func(*options)

// WithLog sets the logger for the Operator and all sub-components.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// WithMetrics overrides the factory used to construct the metrics sink.
//
// The default factory is NewMetrics. Use this to wrap or extend the
// default sink, for example to share it with an externally owned
// metrics-service registration.
func WithMetrics(factory MetricsFactory) Option {
	return func(o *options) {
		o.Metrics = factory
	}
}

// WithListener hands the operator's gRPC server an already open listener to
// serve instead of binding the configured server endpoint.
//
// The server closes it when it stops.
func WithListener(listener net.Listener) Option {
	return func(o *options) {
		o.Listener = listener
	}
}

// WithGatewayDialOptions adds gRPC dial options to every gateway connection,
// of the actuators and of the registration alike; they cannot replace the
// transport credentials the gateway config selects.
//
// A context dialer among them lets the operator reach its gateways over an
// in-memory transport; the gateway endpoints then need a scheme that skips
// name resolution, such as passthrough.
func WithGatewayDialOptions(dialOptions ...grpc.DialOption) Option {
	return func(o *options) {
		o.GatewayDialOptions = append(o.GatewayDialOptions, dialOptions...)
	}
}

type routeServiceOptions struct {
	RIBs              *RIBStore
	MPLSRIBs          *MPLSRIBStore
	RIBTTL            time.Duration
	OnChanged         func()
	OnMPLSChanged     func()
	OnRIBSessionStart func(name string, sessionID uint64)
	OnRIBUpdate       func(n int)
	OnRIBSessionEnd   func(name string, sessionID uint64)
	ConfiguredModules []string
	WeightCommunity   rib.WeightCommunity
	Log               *zap.Logger
}

func newRouteServiceOptions() *routeServiceOptions {
	return &routeServiceOptions{
		RIBs:              newRIBStore(),
		MPLSRIBs:          newMPLSRIBStore(),
		RIBTTL:            DefaultRIBTTL,
		OnChanged:         func() {},
		OnMPLSChanged:     func() {},
		OnRIBSessionStart: func(string, uint64) {},
		OnRIBUpdate:       func(int) {},
		OnRIBSessionEnd:   func(string, uint64) {},
		Log:               zap.NewNop(),
	}
}

// RouteServiceOption configures NewRouteService.
type RouteServiceOption func(*routeServiceOptions)

// WithRouteServiceRIBStore injects an explicit shared RIB storage instance.
func WithRouteServiceRIBStore(store *RIBStore) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.RIBs = store
	}
}

// WithRouteServiceMPLSRIBStore sets the shared MPLS RIB store.
func WithRouteServiceMPLSRIBStore(store *MPLSRIBStore) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.MPLSRIBs = store
	}
}

// WithRouteServiceRIBTTL sets the TTL applied to FeedRIB cleanup tasks.
func WithRouteServiceRIBTTL(ttl time.Duration) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.RIBTTL = ttl
	}
}

// WithRouteServiceOnChanged registers a callback fired after a flush that
// follows an L3 change, or the end of a feed session, so the change reaches
// the gateways at once.
func WithRouteServiceOnChanged(fn func()) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.OnChanged = fn
	}
}

// WithRouteServiceOnMPLSChanged registers a callback fired after a flush
// that follows a VPN route, or the end of a feed session.
func WithRouteServiceOnMPLSChanged(fn func()) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.OnMPLSChanged = fn
	}
}

// WithRouteServiceWeightCommunity sets the large community that carries the
// tunnel weight an MPLS lookup reports. Unset, every tunnel weighs 1.
func WithRouteServiceWeightCommunity(community rib.WeightCommunity) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.WeightCommunity = community
	}
}

// WithRouteServiceLog sets the logger for the RouteService.
func WithRouteServiceLog(log *zap.Logger) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.Log = log
	}
}

// WithRouteServiceOnRIBSessionStart registers a callback invoked when a new
// FeedRIB stream session begins for the named config.
//
// The callback receives the config name and the session id assigned by
// ribRef.NewSession for the new stream.
func WithRouteServiceOnRIBSessionStart(fn func(name string, sessionID uint64)) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.OnRIBSessionStart = fn
	}
}

// WithRouteServiceOnRIBUpdate registers a callback invoked after each
// successfully applied route update.
//
// The callback receives the count of routes applied in that batch.
func WithRouteServiceOnRIBUpdate(fn func(n int)) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.OnRIBUpdate = fn
	}
}

// WithRouteServiceOnRIBSessionEnd registers a callback invoked when a
// FeedRIB stream session ends for the named config.
//
// The callback receives the config name and the session id that ended, so
// the callee can discard events from superseded sessions.
func WithRouteServiceOnRIBSessionEnd(fn func(name string, sessionID uint64)) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.OnRIBSessionEnd = fn
	}
}

// WithRouteServiceConfiguredModules declares the module config names the
// operator itself manages.
//
// A declared name with no RIB yet is the normal state between process
// start and the first upstream feed, so read RPCs answer it with an empty
// success instead of NotFound: its data has simply not arrived. A name
// outside this set stays NotFound, because nothing has created a RIB for
// it yet — neither the operator's own config nor any write that has
// arrived.
func WithRouteServiceConfiguredModules(names ...string) RouteServiceOption {
	return func(o *routeServiceOptions) {
		o.ConfiguredModules = names
	}
}

type operatorServiceOptions struct{}

func newOperatorServiceOptions() *operatorServiceOptions {
	return &operatorServiceOptions{}
}

// OperatorServiceOption configures NewRouteOperatorService.
type OperatorServiceOption func(*operatorServiceOptions)

type gatewayActuatorOptions struct {
	Function     FunctionConfig
	Devices      []string
	StaticRoutes []StaticRouteConfig
	ExpectBird   bool
	// ConnectedHosts publishes the neighbours as directly connected hosts.
	ConnectedHosts bool
	OnFIBBuilt     func(module string, stats FIBBuildStats)
	DialOptions    []grpc.DialOption
	Log            *zap.Logger
}

func newGatewayActuatorOptions() *gatewayActuatorOptions {
	return &gatewayActuatorOptions{
		OnFIBBuilt: func(string, FIBBuildStats) {},
		Log:        zap.NewNop(),
	}
}

// GatewayActuatorOption configures NewGatewayActuator.
type GatewayActuatorOption func(*gatewayActuatorOptions)

// WithGatewayActuatorLog sets the logger for a single gateway actuator.
func WithGatewayActuatorLog(log *zap.Logger) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.Log = log
	}
}

// WithGatewayActuatorFunction sets the network function maintained after
// forwarding preflight succeeds.
//
// Preflight rejection suppresses forwarding and function publication and drives
// reconciliation backoff.
func WithGatewayActuatorFunction(fn FunctionConfig) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.Function = fn
	}
}

// WithGatewayActuatorDevices restricts the actuator to nexthops on the named
// egress devices.
//
// An empty slice means the actuator owns all devices and forwards the full FIB
// unfiltered.
func WithGatewayActuatorDevices(devices []string) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.Devices = devices
	}
}

// WithGatewayActuatorStaticRoutes requires one configured static alternative
// per exact prefix to resolve locally before an apply can succeed.
func WithGatewayActuatorStaticRoutes(routes []StaticRouteConfig) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.StaticRoutes = routes
	}
}

// WithGatewayActuatorExpectBird controls whether publication requires BIRD
// routes and local BIRD forwarding in every present module.
//
// Omission defaults to false for directly constructed actuators. The full
// operator explicitly passes its configured BIRD expectation.
func WithGatewayActuatorExpectBird(expect bool) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.ExpectBird = expect
	}
}

// WithGatewayActuatorConnectedHosts controls whether every FIB the
// actuator publishes carries the neighbours on its devices as directly
// connected hosts.
//
// Disabled by default. Each successful push with this option disabled
// clears previously published hosts.
func WithGatewayActuatorConnectedHosts(enabled bool) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.ConnectedHosts = enabled
	}
}

// WithGatewayActuatorDialOptions adds gRPC dial options to the gateway
// connection; they cannot replace the transport credentials the gateway
// config selects.
func WithGatewayActuatorDialOptions(dialOptions ...grpc.DialOption) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.DialOptions = append(o.DialOptions, dialOptions...)
	}
}

// WithGatewayActuatorOnFIBBuilt registers a callback invoked with the build
// statistics of every FIB built during Apply.
func WithGatewayActuatorOnFIBBuilt(fn func(module string, stats FIBBuildStats)) GatewayActuatorOption {
	return func(o *gatewayActuatorOptions) {
		o.OnFIBBuilt = fn
	}
}

type mplsActuatorOptions struct {
	DialOptions []grpc.DialOption
	PushTimeout time.Duration
	Log         *zap.Logger
}

func newMPLSActuatorOptions() *mplsActuatorOptions {
	return &mplsActuatorOptions{
		PushTimeout: defaultMPLSPushTimeout,
		Log:         zap.NewNop(),
	}
}

// MPLSActuatorOption configures NewMPLSActuator.
type MPLSActuatorOption func(*mplsActuatorOptions)

// WithMPLSActuatorLog sets the logger for a single MPLS actuator.
func WithMPLSActuatorLog(log *zap.Logger) MPLSActuatorOption {
	return func(o *mplsActuatorOptions) {
		o.Log = log
	}
}

// WithMPLSActuatorDialOptions adds gRPC dial options to the gateway
// connection.
func WithMPLSActuatorDialOptions(dialOptions ...grpc.DialOption) MPLSActuatorOption {
	return func(o *mplsActuatorOptions) {
		o.DialOptions = append(o.DialOptions, dialOptions...)
	}
}

// WithMPLSActuatorPushTimeout bounds the push of one MPLS table.
func WithMPLSActuatorPushTimeout(timeout time.Duration) MPLSActuatorOption {
	return func(o *mplsActuatorOptions) {
		o.PushTimeout = timeout
	}
}

type mplsLoopOptions struct {
	DialOptions []grpc.DialOption
	Log         *zap.Logger
}

func newMPLSLoopOptions() *mplsLoopOptions {
	return &mplsLoopOptions{
		Log: zap.NewNop(),
	}
}

// mplsLoopOption configures newMPLSLoop.
type mplsLoopOption func(*mplsLoopOptions)

// withMPLSLoopLog sets the logger of the MPLS loop and its actuators.
func withMPLSLoopLog(log *zap.Logger) mplsLoopOption {
	return func(o *mplsLoopOptions) {
		o.Log = log
	}
}

// withMPLSLoopDialOptions adds gRPC dial options to the MPLS loop's gateway
// connections.
func withMPLSLoopDialOptions(dialOptions ...grpc.DialOption) mplsLoopOption {
	return func(o *mplsLoopOptions) {
		o.DialOptions = append(o.DialOptions, dialOptions...)
	}
}
