package replay_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/devices/plain/controlplane"
	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	"github.com/yanet-platform/yanet2/devices/trafgen/controlplane"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane"
	vlanpb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	"github.com/yanet-platform/yanet2/devices/vxlan/controlplane"
	vxlanpb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	blackholepb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane"
	decappb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decappb/v1"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	dscppb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscppb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	fwstatepb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane"
	mirrorpb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorpb/v1"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane"
	nat64pb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64pb/v1"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	"github.com/yanet-platform/yanet2/modules/route/controlplane"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	routepb "github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	unrduppb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
	fwstatemap "github.com/yanet-platform/yanet2/objects/fwstate/controlplane"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// registration is one gRPC service of a module and how it registers.
type registration struct {
	Name     string
	Register func(*grpc.Server)
}

// moduleService presents services built over a harness agent to the
// gateway under the contract a module fulfils: the gateway registers them,
// chains their interceptors, runs their background work and closes them.
type moduleService struct {
	name          string
	registrations []registration
	interceptors  []grpc.UnaryServerInterceptor
	run           func(context.Context) error
	closers       []func()
}

func (m *moduleService) Name() string { return m.name }

// Endpoint returns empty: the services are served inside the gateway.
func (m *moduleService) Endpoint() string { return "" }

func (m *moduleService) ServicesNames() []string {
	names := make([]string, 0, len(m.registrations))
	for _, item := range m.registrations {
		names = append(names, item.Name)
	}
	return names
}

func (m *moduleService) RegisterService(server *grpc.Server) {
	for _, item := range m.registrations {
		item.Register(server)
	}
}

func (m *moduleService) UnaryServerInterceptors() []grpc.UnaryServerInterceptor {
	return m.interceptors
}

func (m *moduleService) Run(ctx context.Context) error {
	if m.run == nil {
		return nil
	}
	return m.run(ctx)
}

func (m *moduleService) Close() error {
	for _, closer := range m.closers {
		closer()
	}
	return nil
}

func newModuleService(name string, registrations ...registration) *moduleService {
	return &moduleService{name: name, registrations: registrations}
}

// WithInterceptors chains interceptors in front of the unary handlers of
// the services; a nil interceptor is left out.
func (m *moduleService) WithInterceptors(interceptors ...grpc.UnaryServerInterceptor) *moduleService {
	for _, interceptor := range interceptors {
		if interceptor != nil {
			m.interceptors = append(m.interceptors, interceptor)
		}
	}
	return m
}

// WithRun sets the background work the gateway runs beside the services.
func (m *moduleService) WithRun(run func(context.Context) error) *moduleService {
	m.run = run
	return m
}

// WithClosers adds what releases the service when the gateway closes.
func (m *moduleService) WithClosers(closers ...func()) *moduleService {
	m.closers = append(m.closers, closers...)
	return m
}

// buildOptions is what a control plane is built with beyond its agent:
// where it logs, and what the capture says of it.
type buildOptions struct {
	// NexthopCountersDisabled has the route service leave the counters of
	// its nexthops out, as the captured gateway did.
	NexthopCountersDisabled bool
	// Log logs what the service does.
	Log *zap.Logger
}

// moduleBuilder builds the control plane of a module type over an agent of
// the harness, registering what the module's own constructor registers.
type moduleBuilder func(owner *agent.Agent, deliver cpconfig.Deliver, options buildOptions) *moduleService

// moduleBuilders are the module and device types this tool serves the
// control plane of.
//
// A type absent here has no control plane in the replay. The packet dump
// builds its filter through a compiler the package keeps private, and the
// load balancer has no single configuration to read back. The rings the
// dump's configs link are objects of their own, which the control plane
// serves without it.
var moduleBuilders = map[string]moduleBuilder{
	"acl": func(owner *agent.Agent, deliver cpconfig.Deliver, options buildOptions) *moduleService {
		service := acl.NewACLService(acl.NewBackend(owner, cpconfig.WithDelivery(deliver)), acl.WithLog(options.Log))
		return newModuleService("acl",
			registration{aclfb.ACLService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				aclfb.RegisterACLServiceServer(server, service)
			}},
			registration{aclfb.MetricsService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				aclfb.RegisterMetricsServiceServer(server, acl.NewMetricsService(service))
			}},
		).WithInterceptors(service.UnaryServerInterceptor()).WithClosers(service.DrainMetricsReads)
	},
	"forward": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := forward.NewForwardService(forward.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("forward",
			registration{forwardpb.ForwardService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				forwardpb.RegisterForwardServiceServer(server, service)
			}},
			registration{forwardfb.MetricsService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				forwardfb.RegisterMetricsServiceServer(server, forward.NewMetricsService(service))
			}},
		)
	},
	"mirror": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := mirror.NewMirrorService(mirror.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("mirror",
			registration{mirrorpb.MirrorService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				mirrorpb.RegisterMirrorServiceServer(server, service)
			}},
		)
	},
	"nat64": func(owner *agent.Agent, deliver cpconfig.Deliver, options buildOptions) *moduleService {
		service := nat64.NewNAT64Service(nat64.NewBackend(owner, cpconfig.WithDelivery(deliver)), nat64.WithNAT64ServiceLog(options.Log))
		return newModuleService("nat64",
			registration{nat64pb.NAT64Service_ServiceDesc.ServiceName, func(server *grpc.Server) {
				nat64pb.RegisterNAT64ServiceServer(server, service)
			}},
		)
	},
	"blackhole": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := blackhole.NewBlackholeService(blackhole.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("blackhole",
			registration{blackholepb.BlackholeService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				blackholepb.RegisterBlackholeServiceServer(server, service)
			}},
		)
	},
	"decap": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := decap.NewDecapService(decap.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("decap",
			registration{decappb.DecapService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				decappb.RegisterDecapServiceServer(server, service)
			}},
		)
	},
	"dscp": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := dscp.NewDscpService(dscp.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("dscp",
			registration{dscppb.DscpService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				dscppb.RegisterDscpServiceServer(server, service)
			}},
		)
	},
	"unrdup": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("unrdup",
			registration{unrduppb.UnrdupService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				unrduppb.RegisterUnrdupServiceServer(server, service)
			}},
		)
	},
	"route": func(owner *agent.Agent, deliver cpconfig.Deliver, options buildOptions) *moduleService {
		var serviceOptions []route.RouteServiceOption
		if options.NexthopCountersDisabled {
			// The captured gateway published its routes with no counter
			// to a nexthop. Left on, the service would fill the names in
			// and the replay would count what the capture never did.
			serviceOptions = append(serviceOptions, route.WithNexthopCountersDisabled())
		}
		service := route.NewRouteService(route.NewBackend(owner, cpconfig.WithDelivery(deliver)), serviceOptions...)
		return newModuleService("route",
			registration{routepb.RouteService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				routepb.RegisterRouteServiceServer(server, service)
			}},
			registration{routefb.MetricsService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				routefb.RegisterMetricsServiceServer(server, route.NewMetricsService(service))
			}},
		).WithInterceptors(service.UnaryServerInterceptor())
	},
	"route-mpls": func(owner *agent.Agent, deliver cpconfig.Deliver, options buildOptions) *moduleService {
		service := route_mpls.NewRouteMPLSService(route_mpls.NewBackend(owner, cpconfig.WithDelivery(deliver)), route_mpls.WithRouteMPLSServiceLog(options.Log))
		return newModuleService("route-mpls",
			registration{routemplspb.RouteMPLSService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				routemplspb.RegisterRouteMPLSServiceServer(server, service)
			}},
		)
	},
	// The stateful firewall owns the maps of its state table: they are
	// published through the module's agent and its sweeper reclaims them.
	"fwstate": func(owner *agent.Agent, deliver cpconfig.Deliver, options buildOptions) *moduleService {
		maps := fwstatemap.NewFWStateMapService(owner, fwstatemap.WithLog(options.Log), fwstatemap.WithUpdateOptions(cpconfig.WithDelivery(deliver)))
		service := fwstate.NewFWStateService(fwstate.NewBackend(owner, cpconfig.WithDelivery(deliver)), fwstate.WithLog(options.Log))
		return newModuleService("fwstate",
			registration{fwstate.FWStateServiceName, func(server *grpc.Server) {
				fwstatepb.RegisterFWStateServiceServer(server, service)
			}},
			registration{fwstate.FWStateMetricsServiceName, func(server *grpc.Server) {
				fwstatefb.RegisterMetricsServiceServer(server, fwstate.NewMetricsService(service, maps))
			}},
			registration{fwstatemap.ServiceName, maps.Register},
		).WithInterceptors(
			service.UnaryServerInterceptor(), maps.UnaryServerInterceptor(),
		).WithRun(func(ctx context.Context) error {
			maps.RunStaleLayerSweeper(ctx, fwstatemap.DefaultStaleLayerSweepInterval)
			return nil
		})
	},
	"plain": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := plain.NewDevicePlainService(plain.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("plain",
			registration{plainpb.DevicePlainService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				plainpb.RegisterDevicePlainServiceServer(server, service)
			}},
		)
	},
	"vlan": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := vlan.NewDeviceVlanService(vlan.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("vlan",
			registration{vlanpb.DeviceVlanService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				vlanpb.RegisterDeviceVlanServiceServer(server, service)
			}},
		)
	},
	"vxlan": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := vxlan.NewDeviceVxlanService(vxlan.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("vxlan",
			registration{vxlanpb.DeviceVxlanService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				vxlanpb.RegisterDeviceVxlanServiceServer(server, service)
			}},
		)
	},
	// A generator keeps its frames and its rate in the state of its
	// control plane, which is where its reads answer from, as in
	// production.
	"trafgen": func(owner *agent.Agent, deliver cpconfig.Deliver, _ buildOptions) *moduleService {
		service := trafgen.NewTrafgenService(trafgen.NewBackend(owner, cpconfig.WithDelivery(deliver)))
		return newModuleService("trafgen",
			registration{trafgenpb.TrafgenService_ServiceDesc.ServiceName, func(server *grpc.Server) {
				trafgenpb.RegisterTrafgenServiceServer(server, service)
			}},
		)
	},
}

// inProcessType reports whether this tool serves the control plane of a
// module or device type itself.
func inProcessType(objectType string) bool {
	_, ok := moduleBuilders[objectType]
	return ok
}

// instance is the dataplane of this build with its control plane, owned by
// the test that asked for it.
type instance struct {
	dataplane *nativetest.Dataplane
	control   *controlplane
	log       *zap.Logger
}

// Connection reaches the gateway of the instance.
func (m *instance) Connection() grpc.ClientConnInterface {
	return m.control.Connection()
}

// instanceOption tunes an instance; nil gives the defaults.
type instanceOption func(*instance)

// WithLog logs what the gateway and the modules of an instance do.
func WithLog(log *zap.Logger) instanceOption {
	return func(m *instance) { m.log = log }
}

// newInstance creates the dataplane a plan describes and its control
// plane. Both go when the test ends. Without WithLog nothing of them is
// logged.
func newInstance(
	tb testing.TB,
	plan harnessPlan,
	listen string,
	options ...instanceOption,
) *instance {
	tb.Helper()
	m := &instance{log: zap.NewNop()}
	for _, option := range options {
		option(m)
	}
	listener := bindListener(tb, listen)
	m.dataplane = startDataplane(tb, plan)
	m.control = startControlplane(tb, m.dataplane, plan, m.log, listener)
	return m
}

// inMemoryBufferSize is what the connection between the replay and its
// gateway holds in flight, as the buffer of a socket does. A message may
// be far larger than it: the reader drains it as it comes.
//
// Each connection takes two such buffers of heap, and a closed one stays
// reachable for some seconds behind the deadlines gRPC sets on it. A
// buffer the size of a message would cost gigabytes per instance, and a
// test repeated would run the machine out of memory.
const inMemoryBufferSize = 1 << 20

// heapBudget is what an instance may leave in the heap once it is closed:
// many times its connection, and far from the gigabytes of a buffer the
// size of a message.
const heapBudget = 64 << 20

// gatewayScope is the readiness scope of the gateway, ready once every
// service it hosts has registered.
const gatewayScope = "gateway"

// waitReady waits until the gateway reports its scope ready, and ends with
// the context when that is done first.
//
// The gateway serves its listener before the services it hosts have
// registered, so a call made before that meets a gateway that does not
// know it. The scope turns ready when the last of them is in.
func waitReady(ctx context.Context, connection grpc.ClientConnInterface) error {
	client := ynfb.NewReadinessServiceClient(connection)
	request := readinessfb.NewRequest(gatewayScope)
	for {
		response, err := client.Ready(ctx, request)
		if err != nil {
			// A call reports the end of its context a moment before the
			// context itself does.
			switch status.Code(err) {
			case codes.DeadlineExceeded:
				return context.DeadlineExceeded
			case codes.Canceled:
				return context.Canceled
			}
			return fmt.Errorf("read the readiness of the gateway: %w", err)
		}
		var scope readinessfb.Scope
		if response.ScopesLength() != 1 || !response.Scopes(&scope, 0) || string(scope.Name()) != gatewayScope {
			// Asked for the one scope, the gateway names another or none:
			// there is nothing here to wait for.
			return fmt.Errorf("the gateway reports no scope %q of its own", gatewayScope)
		}
		if scope.State() == readinessfb.StateSTATE_READY {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// bindListener binds the address an instance is asked to serve, before
// anything of the instance is created.
//
// The replay makes its own calls to the address it serves. A listener the
// gateway bound on its own, once the first call is on its way, would let
// them reach the server that holds the address when it is taken. Bound
// here, the address is the one this instance serves, or nothing is
// created.
func bindListener(tb testing.TB, listen string) net.Listener {
	tb.Helper()

	if listen == "" {
		return nil
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		tb.Fatalf("listen on %s: %v", listen, err)
	}
	// The gateway closes the listener when it stops; this closes it when
	// the gateway is never built.
	tb.Cleanup(func() { _ = listener.Close() })
	return listener
}

// startControlplane serves the gateway of the captured modules and
// devices over an in-memory listener, publishing into the shared memory of
// the harness.
//
// Every module attaches its own agent under the name it has in production,
// sized as the plan says. The framework services of the gateway inspect
// and mutate that same memory, so a replay through this connection runs
// the code a live control plane runs, short of the network. A listener
// given has the gateway serve it too, for the regular clients.
func startControlplane(
	tb testing.TB,
	dataplane *nativetest.Dataplane,
	plan harnessPlan,
	log *zap.Logger,
	listener net.Listener,
) *controlplane {
	tb.Helper()
	memory := dataplane.Instance()
	deliver := dataplane.Deliver
	attach := func(name string) *agent.Agent {
		owner, err := agent.Attach(memory, name, plan.Agents[name])
		if err != nil {
			tb.Fatalf("attach the agent %s: %v", name, err)
		}
		return owner
	}

	level := zap.NewAtomicLevelAt(zap.InfoLevel)
	options := []gateway.GatewayOption{
		gateway.WithLog(log),
		gateway.WithAtomicLogLevel(&level),
		gateway.WithBuiltinService(builtin.NewLogging(
			&level,
			builtin.WithLoggingLog(log),
			builtin.WithLoggingLevelObserver(level.SetLevel),
		)),
		gateway.WithBuiltinService(builtin.NewInspect(memory)),
		gateway.WithBuiltinService(builtin.NewPipeline(memory,
			builtin.WithPipelineLog(log), builtin.WithPipelineDelivery(deliver))),
		gateway.WithBuiltinService(builtin.NewFunction(memory,
			builtin.WithFunctionLog(log), builtin.WithFunctionDelivery(deliver))),
		gateway.WithBuiltinService(builtin.NewCounters(memory, builtin.WithCountersLog(log))),
		// No device owner serves this memory by a path: the replay deletes
		// no device, which is all the owners are asked for.
		gateway.WithBuiltinService(builtin.NewDevice(memory, "", nil, cpconfig.WithDelivery(deliver))),
		gateway.WithBuiltinService(builtin.NewMemory(memory)),
	}
	build := buildOptions{Log: log, NexthopCountersDisabled: plan.NexthopCountersDisabled}
	for _, objectType := range plan.Serviced {
		options = append(options, gateway.WithService(
			moduleBuilders[objectType](attach(objectType), deliver, build),
		))
	}
	if plan.Rings {
		rings := ring.NewRingService(attach(ringAgent), ring.WithLog(log), ring.WithUpdateOptions(cpconfig.WithDelivery(deliver)))
		options = append(options, gateway.WithService(newModuleService(ringAgent,
			registration{ring.ServiceName, rings.Register},
		)))
	}

	configuration := gateway.DefaultConfig()
	endpoint := yanetsnap.Endpoint{WaitForReady: true}
	if listener == nil {
		inMemory := bufconn.Listen(inMemoryBufferSize)
		options = append(options, gateway.WithListener(inMemory))
		endpoint.Target = "passthrough:///in-process"
		endpoint.Dialer = func(ctx context.Context, _ string) (net.Conn, error) {
			return inMemory.DialContext(ctx)
		}
	} else {
		options = append(options, gateway.WithListener(listener))
		// The calls of the replay go to the address bound, not to the name
		// given: a name may resolve to an address another server holds.
		endpoint.Target = listener.Addr().String()
	}
	served, err := gateway.NewGateway(configuration, options...)
	if err != nil {
		tb.Fatalf("build the gateway: %v", err)
	}
	runContext, cancel := context.WithCancel(tb.Context())
	done := make(chan error, 1)
	go func() { done <- served.Run(runContext) }()

	// A call waits for the server in case its goroutine is still starting.
	connection, err := yanetsnap.Dial(endpoint)
	if err == nil {
		err = waitReady(tb.Context(), connection)
	}
	if err != nil {
		cancel()
		<-done
		var closed error
		if connection != nil {
			closed = connection.Close()
		}
		tb.Fatalf("reach the gateway: %v", errors.Join(err, closed, served.Close()))
	}
	servedControl := &controlplane{
		gateway:    served,
		connection: connection,
		cancel:     cancel,
		done:       done,
	}
	tb.Cleanup(func() {
		if err := servedControl.Close(); err != nil {
			tb.Errorf("close the control plane: %v", err)
		}
	})
	return servedControl
}

// controlplane is the real gateway served in this process on an in-memory
// listener, with the connection that reaches it.
type controlplane struct {
	gateway    *gateway.Gateway
	connection *grpc.ClientConn
	cancel     context.CancelFunc
	done       chan error
	closeOnce  sync.Once
	closeErr   error
}

// Connection reaches the gateway of the control plane.
func (m *controlplane) Connection() grpc.ClientConnInterface {
	return m.connection
}

// Close stops the gateway and releases its connection; a second call
// returns what the first did.
func (m *controlplane) Close() error {
	m.closeOnce.Do(func() {
		m.cancel()
		runErr := <-m.done
		closeErr := errors.Join(m.connection.Close(), m.gateway.Close())
		if errors.Is(runErr, context.Canceled) {
			runErr = nil
		}
		m.closeErr = errors.Join(runErr, closeErr)
	})
	return m.closeErr
}
