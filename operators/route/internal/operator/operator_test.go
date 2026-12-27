package operator_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/experimental"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/rcucache"
	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/metricsfb/metricstest"
	metricsfb "github.com/yanet-platform/yanet2/common/metricsfb/v1"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	op "github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// routePrefix constructs the IPv4 fixtures used by the operator.
func routePrefix(prefix netip.Prefix) *commonfb.IPPrefixT {
	return &commonfb.IPPrefixT{V4: &commonfb.IPv4PrefixT{
		Addr: commonfb.NewIPv4Address(prefix.Addr().As4()), PrefixLen: uint32(prefix.Bits()),
	}}
}

// fakeGateway accepts registrations, holds functions the way the real
// gateway does, and records every forwarding table pushed to it.
type fakeGateway struct {
	ynfb.UnimplementedGatewayServer

	mu              sync.Mutex
	registrations   map[string]bool
	fibs            []*routefb.UpdateFIBRequest
	functions       map[string]*ynfb.Function
	fibError        error
	functionError   error
	functionUpdates int
	mplsTables      []*routemplsfb.CreateConfigRequest
	mplsError       error
	// mplsHold, when set, keeps every route-mpls table write waiting until
	// it is closed or the write's context ends.
	mplsHold chan struct{}
}

// holdMPLSWrites makes subsequent route-mpls table writes wait until the
// returned channel is closed.
func (m *fakeGateway) holdMPLSWrites() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mplsHold = make(chan struct{})
	return m.mplsHold
}

// mplsWriteHold returns the channel route-mpls table writes wait on, nil
// when they do not wait.
func (m *fakeGateway) mplsWriteHold() chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mplsHold
}

// failMPLSWrites makes subsequent route-mpls table writes fail.
func (m *fakeGateway) failMPLSWrites(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mplsError = err
}

// receivedMPLSTables snapshots the attempted route-mpls table writes.
func (m *fakeGateway) receivedMPLSTables() []*routemplsfb.CreateConfigRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*routemplsfb.CreateConfigRequest(nil), m.mplsTables...)
}

// recordMPLSTable records attempted route-mpls table writes even when they
// fail.
func (m *fakeGateway) recordMPLSTable(request *routemplsfb.CreateConfigRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mplsTables = append(m.mplsTables, request)
	return m.mplsError
}

// failWrites makes subsequent forwarding and function writes fail independently.
func (m *fakeGateway) failWrites(fibError, functionError error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fibError, m.functionError = fibError, functionError
}

// receivedWrites snapshots attempted writes without sharing the request slice.
func (m *fakeGateway) receivedWrites() ([]*routefb.UpdateFIBRequest, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*routefb.UpdateFIBRequest(nil), m.fibs...), m.functionUpdates
}

// recordFIB records attempted forwarding writes even when programming fails.
func (m *fakeGateway) recordFIB(request *routefb.UpdateFIBRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fibs = append(m.fibs, request)
	return m.fibError
}

// storeFunction records attempts and retains only successfully published functions.
func (m *fakeGateway) storeFunction(function *ynfb.Function) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.functionUpdates++
	if m.functionError != nil {
		return m.functionError
	}
	m.functions[string(function.Id(nil).Name())] = function
	return nil
}

// Register records the services advertised by the operator.
func (m *fakeGateway) Register(
	ctx context.Context,
	req *ynfb.RegisterRequest,
) (*xgrpc.FlatBuffer[ynfb.RegisterResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.registrations[string(req.Backend(nil).Name())] = true
	return ynfb.NewRegisterResponse(ynfb.RegistrationStatusREGISTRATION_STATUS_REGISTERED), nil
}

// registered reports whether the gateway has seen the named service.
func (m *fakeGateway) registered(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.registrations[name]
}

// lastFIBRequest exposes the latest recorded request for read-only assertions.
func (m *fakeGateway) lastFIBRequest() *routefb.UpdateFIBRequest {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.fibs) == 0 {
		return nil
	}
	return m.fibs[len(m.fibs)-1]
}

// functionModules snapshots module names in a successfully stored function.
func (m *fakeGateway) functionModules(name string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var modules []string
	function := m.functions[name]
	if function == nil {
		return nil
	}
	for chain := range function.AllChains() {
		for module := range chain.Chain(nil).AllModules() {
			modules = append(modules, string(module.Name()))
		}
	}
	return modules
}

// gatewayRouteServer records the forwarding tables the gateway receives.
type gatewayRouteServer struct {
	routefb.UnimplementedRouteServiceServer

	gateway *fakeGateway
}

// UpdateFIB records the pushed table.
func (m *gatewayRouteServer) UpdateFIB(
	ctx context.Context,
	req *routefb.UpdateFIBRequest,
) (*xgrpc.FlatBuffer[routefb.UpdateFIBResponse], error) {
	if err := m.gateway.recordFIB(req); err != nil {
		return nil, err
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routefb.UpdateFIBResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routefb.UpdateFIBResponse](builder), nil
}

// gatewayRouteMPLSServer records the route-mpls tables pushed to the fake
// gateway.
type gatewayRouteMPLSServer struct {
	routemplsfb.UnimplementedRouteMPLSServiceServer

	gateway *fakeGateway
}

// CreateConfig records the pushed table, first waiting while writes are
// held.
func (m *gatewayRouteMPLSServer) CreateConfig(
	ctx context.Context,
	req *routemplsfb.CreateConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.CreateConfigResponse], error) {
	if hold := m.gateway.mplsWriteHold(); hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.CreateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.CreateConfigResponse](builder), m.gateway.recordMPLSTable(req)
}

// gatewayFunctionServer serves the functions the fake gateway holds.
type gatewayFunctionServer struct {
	ynfb.UnimplementedFunctionServiceServer

	gateway *fakeGateway
}

// Get returns a held function, or reports it missing.
func (m *gatewayFunctionServer) Get(
	ctx context.Context,
	req *ynfb.GetFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.GetFunctionResponse], error) {
	m.gateway.mu.Lock()
	defer m.gateway.mu.Unlock()

	function, ok := m.gateway.functions[string(req.Id(nil).Name())]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such function")
	}
	return xgrpc.WrapFlatBuffer[ynfb.GetFunctionResponse](function.Table().Bytes), nil
}

// Update stores the published function.
func (m *gatewayFunctionServer) Update(
	ctx context.Context,
	req *ynfb.UpdateFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdateFunctionResponse], error) {
	return ynfb.NewUpdateFunctionResponse(), m.gateway.storeFunction(req.Function(nil))
}

// startFakeGateway serves a fake gateway on a loopback port until the test
// ends and returns it with its endpoint.
func startFakeGateway(t *testing.T) (*fakeGateway, string) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	return serveFakeGateway(t, listener), listener.Addr().String()
}

// startMemoryGateway serves a fake gateway called name on network until the
// test ends and returns it with the config that reaches it through network.
func startMemoryGateway(t *testing.T, network *memnet.Network, name string) (*fakeGateway, operator.GatewayConfig) {
	t.Helper()

	gateway := serveFakeGateway(t, network.Listen(name))
	return gateway, operator.GatewayConfig{
		Name:     name,
		Endpoint: xcfg.MustNonEmptyString("passthrough:///" + name),
	}
}

// serveFakeGateway serves a new fake gateway on listener until the test ends.
func serveFakeGateway(t *testing.T, listener net.Listener) *fakeGateway {
	t.Helper()

	gateway := &fakeGateway{
		registrations: map[string]bool{},
		functions:     map[string]*ynfb.Function{},
	}
	server := grpc.NewServer()
	ynfb.RegisterGatewayServer(server, gateway)
	ynfb.RegisterFunctionServiceServer(server, &gatewayFunctionServer{gateway: gateway})
	routefb.RegisterRouteServiceServer(server, &gatewayRouteServer{gateway: gateway})
	routemplsfb.RegisterRouteMPLSServiceServer(server, &gatewayRouteMPLSServer{gateway: gateway})
	var workers errgroup.Group
	workers.Go(func() error {
		// A test that never reaches the gateway may stop it before it
		// serves.
		if err := server.Serve(listener); !errors.Is(err, grpc.ErrServerStopped) {
			return err
		}
		return nil
	})
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, workers.Wait())
	})

	return gateway
}

// memoryOperator is the address the operator serves on in a memory network.
const memoryOperator = "operator"

// runMemoryOperator starts the operator cfg describes serving on network
// and reaching its gateways through it, stops it when the test ends, and
// returns a client connection to it.
//
// It points the server endpoint of cfg at the address it serves on.
func runMemoryOperator(t *testing.T, network *memnet.Network, cfg *op.Config) *grpc.ClientConn {
	t.Helper()

	cfg.Server.Endpoint = xcfg.MustNonEmptyString(memoryOperator)
	runnable, err := op.NewOperator(cfg,
		op.WithListener(network.Listen(memoryOperator)),
		op.WithGatewayDialOptions(grpc.WithContextDialer(network.Dial)),
	)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	var workers errgroup.Group
	workers.Go(func() error {
		return runnable.Run(ctx)
	})
	t.Cleanup(func() {
		cancel()
		_ = workers.Wait()
		require.NoError(t, runnable.Close())
	})

	connection, err := grpc.NewClient("passthrough:///"+memoryOperator,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(network.Dial),
		// The operator answers in the best coding a client accepts, and the
		// zstd codec pools its decoders process-wide: a decoder made in one
		// bubble must never run in another.
		grpc.WithDefaultCallOptions(experimental.AcceptCompressors(gzip.Name)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })

	return connection
}

// settle lets one rebuild window of fake time pass and waits until the
// bubble is idle, so a change made before it has been built and applied.
func settle() {
	time.Sleep(operator.RebuildWindow)
	synctest.Wait()
}

// requestContext gives each synchronous test RPC its own bounded lifetime.
func requestContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// requireFIBClassifications checks build gauge values for one gateway/module,
// including the presence of zero-valued series.
func requireFIBClassifications(
	collector require.TestingT,
	metricList []metrics.Sample,
	gateway, module string,
	unresolved, excluded float64,
) {
	expected := map[string]float64{
		"route_operator_fib_unresolved_nexthops":    unresolved,
		"route_operator_fib_device_excluded_routes": excluded,
	}
	counts := map[string]int{}
	for _, metric := range metricList {
		value, ok := expected[metric.Name]
		if !ok {
			continue
		}
		labels := map[string]string{}
		for _, label := range metric.Labels {
			labels[label.Name] = label.Value
		}
		if labels["gateway"] != gateway || labels["module"] != module {
			continue
		}
		require.Equal(collector, metrics.SampleTypeGauge, metric.Type)
		require.Equal(collector, value, metric.Gauge, "%s gateway=%s", metric.Name, gateway)
		counts[metric.Name]++
	}
	for name := range expected {
		require.Equal(collector, 1, counts[name],
			"expected exactly one %s series for gateway=%s module=%s", name, gateway, module,
		)
	}
}

// Test_Operator_RouteOperatorService verifies that the advertised service
// returns Unimplemented for both reserved methods over FlatBuffers.
func Test_Operator_RouteOperatorService(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")
		config := op.DefaultConfig()
		config.NetlinkMonitor.Disabled = true
		config.Gateways = []operator.GatewayConfig{gatewayConfig}
		connection := runMemoryOperator(t, network, config)
		client := operatorfb.NewRouteOperatorServiceClient(connection)

		builder := flatbuffers.NewBuilder(0)
		builder.Finish((&operatorfb.SwitchRequestT{}).Pack(builder))
		_, err := client.Switch(
			requestContext(t), xgrpc.TakeFlatBuffer[operatorfb.SwitchRequest](builder), grpc.WaitForReady(true),
		)
		require.Equal(t, codes.Unimplemented, status.Code(err))

		builder.Finish((&operatorfb.StatusRequestT{}).Pack(builder))
		_, err = client.Status(requestContext(t), xgrpc.TakeFlatBuffer[operatorfb.StatusRequest](builder))
		require.Equal(t, codes.Unimplemented, status.Code(err))

		// Unknown methods also return Unimplemented. A registered handler
		// rejects a protobuf request before dispatching to the stub.
		for _, method := range []string{
			operatorfb.RouteOperatorService_Switch_FullMethodName,
			operatorfb.RouteOperatorService_Status_FullMethodName,
		} {
			err := connection.Invoke(requestContext(t), method, &emptypb.Empty{}, &emptypb.Empty{})
			require.Equal(t, codes.InvalidArgument, status.Code(err), method)
		}

		synctest.Wait()
		require.True(t, gateway.registered("operators.route.operatorfb.v1.RouteOperatorService"))
		require.False(t, gateway.registered("operators.route.operatorpb.v1.RouteOperatorService"))
		require.True(t, gateway.registered(operatorfb.RouteService_ServiceDesc.ServiceName))
		require.False(t, gateway.registered("operators.route.operatorpb.v1.RouteService"))
		err = connection.Invoke(requestContext(t), operatorfb.RouteService_ListConfigs_FullMethodName, &emptypb.Empty{}, &emptypb.Empty{})
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

// Test_Operator_Metrics_ServesReconcileAndApplyFamilies verifies that the
// route operator serves the framework's reconcile and gateway apply
// families under their route_operator names.
func Test_Operator_Metrics_ServesReconcileAndApplyFamilies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		_, gateway := startMemoryGateway(t, network, "gw0")
		cfg := op.DefaultConfig()
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gateway}
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		connection := runMemoryOperator(t, network, cfg)

		response, err := operatorfb.NewMetricsServiceClient(connection).GetMetrics(
			requestContext(t), metricsfb.NewRequest(), grpc.WaitForReady(true),
		)
		require.NoError(t, err)

		served := map[string]bool{}
		for _, metric := range metricstest.Samples(response) {
			served[metric.Name] = true
		}
		for _, name := range []string{
			"route_operator_reconcile_total",
			"route_operator_reconcile_errors_total",
			"route_operator_backoff_seconds",
			"route_operator_state",
			"route_operator_gateway_apply_total",
			"route_operator_gateway_apply_errors_total",
			"route_operator_gateway_apply_duration_seconds",
		} {
			require.True(t, served[name], "metric family %s is not served", name)
		}
	})
}

// Test_Operator_UnflushedRoute_ReachesGateway verifies that a route inserted
// without a flush still reaches the gateway by the next reconcile interval.
func Test_Operator_UnflushedRoute_ReachesGateway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")
		cfg := op.DefaultConfig()
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gatewayConfig}
		cfg.Reconcile.Interval = xcfg.MustNonZero(100 * time.Millisecond)
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Static.Routes = []op.StaticRouteConfig{staticPath("10.10.0.0/24", "192.0.2.1")}
		connection := runMemoryOperator(t, network, cfg)

		entries := neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
		_, err := operatorfb.NewNeighbourServiceClient(connection).SwapNeighbours(
			requestContext(t), swapRequest("static", entries), grpc.WaitForReady(true),
		)
		require.NoError(t, err)
		paths := []neigh.HardwareRoute{{
			SourceMAC:      [6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55},
			DestinationMAC: [6]byte{2, 0, 0, 0, 0, 1},
			Device:         "eth0",
		}}
		// The neighbour change is built and every build it still owes has
		// run before the route is inserted, so no reported change can carry
		// it.
		settle()
		requireFIB(t, gateway.lastFIBRequest(), "route0", map[string][]neigh.HardwareRoute{
			"10.10.0.0/24": paths,
		})
		time.Sleep(3 * operator.RebuildWindow)

		prefix := routePrefix(netip.MustParsePrefix("10.20.0.0/24"))
		_, err = operatorfb.NewRouteServiceClient(connection).InsertRoute(requestContext(t), packRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
			Name:         "route0",
			Prefix:       prefix,
			NexthopAddrs: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1"))},
			SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
		}))
		require.NoError(t, err)

		time.Sleep(cfg.Reconcile.Interval.Unwrap())
		settle()
		requireFIB(t, gateway.lastFIBRequest(), "route0", map[string][]neigh.HardwareRoute{
			"10.10.0.0/24": paths,
			"10.20.0.0/24": paths,
		})
	})
}

// Test_Operator_StaticResolution_ReadinessLifecycle verifies that empty updates
// retain last-good forwarding until current desired routes resolve again.
//
// Every step is checked one rebuild window after its change.
func Test_Operator_StaticResolution_ReadinessLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")

		prefix := netip.MustParsePrefix("10.10.0.0/24")
		nexthop := netip.MustParseAddr("10.0.0.1")

		module := "route-custom"

		// The long steady-state interval makes withdrawal after a
		// successful apply depend on change notifications rather than
		// periodic retries.
		cfg := op.DefaultConfig()
		cfg.Function.Module = xcfg.MustNonEmptyString(module)
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gatewayConfig}
		cfg.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Static.Routes = []op.StaticRouteConfig{{
			Prefix:      prefix.String(),
			NexthopAddr: nexthop.String(),
		}}

		conn := runMemoryOperator(t, network, cfg)
		readiness := operatorfb.NewReadinessServiceClient(conn)
		expected := map[string][]neigh.HardwareRoute{
			prefix.String(): {{
				SourceMAC:      [6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55},
				DestinationMAC: [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, Device: "eth0",
			}},
		}
		waitForState := func(state readinessfb.State, paths map[string][]neigh.HardwareRoute) {
			t.Helper()
			settle()
			response, err := readiness.Ready(requestContext(t), readinessfb.NewRequest("fib:gw0:"+module), grpc.WaitForReady(true))
			require.NoError(t, err)
			require.Equal(t, 1, response.ScopesLength())
			scope := response.UnPack().Scopes[0]
			require.Equal(t, "fib:gw0:"+module, scope.Name)
			require.Equal(t, state, scope.State)
			if paths == nil {
				writes, functionUpdates := gateway.receivedWrites()
				require.Empty(t, writes)
				require.Zero(t, functionUpdates)
			} else {
				requireFIB(t, gateway.lastFIBRequest(), module, paths)
				require.Equal(t, []string{module}, gateway.functionModules(cfg.Function.Name.Unwrap()))
			}
		}
		waitForState(readinessfb.StateSTATE_NOT_READY, nil)
		response, err := readiness.Ready(requestContext(t), readinessfb.NewRequest("fib:gw0:"+module))
		require.NoError(t, err)
		require.Equal(t, 1, response.ScopesLength())
		reasons := response.UnPack().Scopes[0].Reasons
		require.Len(t, reasons, 1)
		reason := reasons[0]
		require.Equal(t, "APPLY_FAILED", reason.Code)
		require.Contains(t, reason.Message, "gw0")
		require.Contains(t, reason.Message, module)
		require.Contains(t, reason.Message, prefix.String())

		neighbours := operatorfb.NewNeighbourServiceClient(conn)
		entries := neighbourEntries(nexthop.String(), [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}, "eth0")
		update := packRequest[operatorfb.UpdateNeighboursRequest](&operatorfb.UpdateNeighboursRequestT{
			TableName: "static", Entries: entries,
		})
		_, err = neighbours.UpdateNeighbours(requestContext(t), update)
		require.NoError(t, err)
		waitForState(readinessfb.StateSTATE_READY, expected)

		_, err = neighbours.SwapNeighbours(requestContext(t), swapRequest("static", nil))
		require.NoError(t, err)
		waitForState(readinessfb.StateSTATE_DEGRADED, expected)
		_, err = neighbours.SwapNeighbours(requestContext(t), swapRequest("static", entries))
		require.NoError(t, err)
		waitForState(readinessfb.StateSTATE_READY, expected)

		wirePrefix := routePrefix(prefix)
		routes := operatorfb.NewRouteServiceClient(conn)
		_, err = routes.DeleteRoute(requestContext(t), packRequest[operatorfb.DeleteRouteRequest](&operatorfb.DeleteRouteRequestT{
			Name: module, Prefix: wirePrefix,
			NexthopAddrs: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(nexthop)},
			SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC, DoFlush: true,
		}))
		require.NoError(t, err)
		waitForState(readinessfb.StateSTATE_DEGRADED, expected)
		entries[0].LinkAddr = commonfb.NewMACAddressEUI48([6]byte{2, 0, 0, 0, 0, 42})
		_, err = neighbours.SwapNeighbours(requestContext(t), swapRequest("static", entries))
		require.NoError(t, err)

		expected[prefix.String()][0].DestinationMAC = [6]byte{2, 0, 0, 0, 0, 42}
		_, err = routes.InsertRoute(requestContext(t), packRequest[operatorfb.InsertRouteRequest](&operatorfb.InsertRouteRequestT{
			Name: module, Prefix: wirePrefix,
			NexthopAddrs: []*commonfb.IPAddressT{commonfb.NewIPAddressFromAddr(nexthop)},
			SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC, DoFlush: true,
		}))
		require.NoError(t, err)
		waitForState(readinessfb.StateSTATE_READY, expected)
	})
}

// Test_Operator_StaticResolution_IndependentGateways verifies that local FIBs,
// readiness, and route classifications stay independent through loss and recovery.
func Test_Operator_StaticResolution_IndependentGateways(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		firstGateway, firstConfig := startMemoryGateway(t, network, "gw0")
		secondGateway, secondConfig := startMemoryGateway(t, network, "gw1")
		config := op.DefaultConfig()
		config.NetlinkMonitor.Disabled = true
		config.Readiness.ExpectBird = false
		config.Gateways = []operator.GatewayConfig{firstConfig, secondConfig}
		config.GatewayDevices = map[string][]string{"gw0": {"eth0"}, "gw1": {"eth1"}}
		config.Static.Routes = []op.StaticRouteConfig{
			staticPath("10.10.0.0/24", "192.0.2.1"),
			staticPath("10.10.0.0/24", "192.0.2.2"),
		}
		config.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
		connection := runMemoryOperator(t, network, config)
		neighbours := operatorfb.NewNeighbourServiceClient(connection)
		readiness := operatorfb.NewReadinessServiceClient(connection)
		metrics := operatorfb.NewMetricsServiceClient(connection)
		first := neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
		second := neighbourEntries("192.0.2.2", [6]byte{2, 0, 0, 0, 0, 2}, "eth1")
		changedSecond := neighbourEntries("192.0.2.2", [6]byte{2, 0, 0, 0, 0, 22}, "eth1")
		latestSecond := neighbourEntries("192.0.2.2", [6]byte{2, 0, 0, 0, 0, 33}, "eth1")
		var firstRequest *routefb.UpdateFIBRequest
		for idx, tc := range []struct {
			name        string
			entries     []*operatorfb.NeighbourEntryT
			state       readinessfb.State
			firstReady  bool
			destination [6]byte
		}{
			{
				name: "only second gateway resolves", entries: second,
				state: readinessfb.StateSTATE_NOT_READY, destination: [6]byte{2, 0, 0, 0, 0, 2},
			},
			{
				name: "healthy gateway updates its destination while first remains unresolved", entries: changedSecond,
				state: readinessfb.StateSTATE_NOT_READY, destination: [6]byte{2, 0, 0, 0, 0, 22},
			},
			{
				name: "first gateway recovers", entries: append(first, changedSecond...),
				state: readinessfb.StateSTATE_READY, firstReady: true, destination: [6]byte{2, 0, 0, 0, 0, 22},
			},
			{
				name: "first gateway loses its last local path", entries: changedSecond,
				state: readinessfb.StateSTATE_DEGRADED, destination: [6]byte{2, 0, 0, 0, 0, 22},
			},
			{
				name: "healthy gateway updates its destination while first remains degraded", entries: latestSecond,
				state: readinessfb.StateSTATE_DEGRADED, destination: [6]byte{2, 0, 0, 0, 0, 33},
			},
		} {
			t.Logf("step %d: %s", idx+1, tc.name)
			_, err := neighbours.SwapNeighbours(
				requestContext(t), swapRequest("static", tc.entries), grpc.WaitForReady(true),
			)
			require.NoError(t, err)
			settle()
			ctx := requestContext(t)
			response, err := readiness.Ready(ctx, readinessfb.NewRequest())
			require.NoError(t, err)
			states := map[string]readinessfb.State{}
			for _, scope := range response.UnPack().Scopes {
				states[scope.Name] = scope.State
			}
			require.Equal(t, tc.state, states["fib:gw0:route0"])
			require.Equal(t, readinessfb.StateSTATE_READY, states["fib:gw1:route0"])
			firstPaths := map[string][]neigh.HardwareRoute{}
			if tc.firstReady || firstRequest != nil {
				firstPaths["10.10.0.0/24"] = []neigh.HardwareRoute{{
					SourceMAC:      [6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55},
					DestinationMAC: [6]byte{2, 0, 0, 0, 0, 1}, Device: "eth0",
				}}
			}
			if len(firstPaths) == 0 {
				require.Nil(t, firstGateway.lastFIBRequest())
			} else {
				requireFIB(t, firstGateway.lastFIBRequest(), "route0", firstPaths)
			}
			requireFIB(t, secondGateway.lastFIBRequest(), "route0", map[string][]neigh.HardwareRoute{
				"10.10.0.0/24": {{
					SourceMAC:      [6]byte{0x00, 0x11, 0x22, 0x33, 0x44, 0x55},
					DestinationMAC: tc.destination, Device: "eth1",
				}},
			})
			metricResponse, err := metrics.GetMetrics(ctx, metricsfb.NewRequest())
			require.NoError(t, err)
			collected := metricstest.Samples(metricResponse)
			if tc.firstReady {
				requireFIBClassifications(t, collected, "gw0", "route0", 0, 1)
				requireFIBClassifications(t, collected, "gw1", "route0", 0, 1)
			} else {
				requireFIBClassifications(t, collected, "gw0", "route0", 1, 1)
				requireFIBClassifications(t, collected, "gw1", "route0", 1, 0)
			}
			if tc.firstReady {
				firstRequest = firstGateway.lastFIBRequest()
			}
		}

		secondRequest := secondGateway.lastFIBRequest()
		routes := operatorfb.NewRouteServiceClient(connection)
		prefix := routePrefix(netip.MustParsePrefix("10.10.0.0/24"))
		_, err := routes.DeleteRoute(requestContext(t), packRequest[operatorfb.DeleteRouteRequest](&operatorfb.DeleteRouteRequestT{
			Name: "route0", Prefix: prefix,
			NexthopAddrs: []*commonfb.IPAddressT{
				commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
				commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.2")),
			},
			SourceId: operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC, DoFlush: true,
		}))
		require.NoError(t, err)
		settle()
		ctx := requestContext(t)
		response, err := metrics.GetMetrics(ctx, metricsfb.NewRequest())
		require.NoError(t, err)
		collected := metricstest.Samples(response)
		for _, gateway := range []string{"gw0", "gw1"} {
			requireFIBClassifications(t, collected, gateway, "route0", 0, 0)
		}
		readinessResponse, err := readiness.Ready(ctx, readinessfb.NewRequest("fib:gw0:route0", "fib:gw1:route0"))
		require.NoError(t, err)
		require.Equal(t, 2, readinessResponse.ScopesLength())
		for _, scope := range readinessResponse.UnPack().Scopes {
			require.Equal(t, readinessfb.StateSTATE_DEGRADED, scope.State)
			require.Len(t, scope.Reasons, 1)
			require.Contains(t, scope.Reasons[0].Message, "no route records")
		}
		require.Same(t, firstRequest, firstGateway.lastFIBRequest())
		require.Same(t, secondRequest, secondGateway.lastFIBRequest())
	})
}

// Test_Operator_ExternalNeighbours_RefreshesAcceptedObservations verifies that
// complete publications refresh readiness independently of forwarding changes.
func Test_Operator_ExternalNeighbours_RefreshesAcceptedObservations(t *testing.T) {
	entries := neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
	cases := []struct {
		name string
		// before are the publications accepted ahead of the one under test.
		before  [][]*operatorfb.NeighbourEntryT
		entries []*operatorfb.NeighbourEntryT
	}{
		{name: "first empty observation"},
		{name: "first populated observation", entries: entries},
		{name: "identical populated observation", before: [][]*operatorfb.NeighbourEntryT{entries}, entries: entries},
		{name: "withdrawal observation", before: [][]*operatorfb.NeighbourEntryT{entries}},
		{name: "identical empty observation", before: [][]*operatorfb.NeighbourEntryT{nil}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				publisher := startNeighbourPublisher(t)
				for _, before := range tc.before {
					publisher.Publish(t, before)
				}
				previous := publisher.ReadScope(t)

				time.Sleep(time.Second)
				publisher.Publish(t, tc.entries)
				current := publisher.ReadScope(t)
				require.Equal(t, readinessfb.StateSTATE_READY, current.State)
				require.True(t, current.ObservedAt.AsTime().After(previous.ObservedAt.AsTime()),
					"accepted publication must advance its observation timestamp")
				require.Equal(t, previous.LastTransitionTime, current.LastTransitionTime,
					"a fresh observation must not create a state transition")
			})
		})
	}
}

// Test_Operator_ExternalNeighbours_LargeSnapshot verifies that a table beyond
// the default 4 MiB gRPC receive limit survives publication and readback.
func Test_Operator_ExternalNeighbours_LargeSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := startNeighbourPublisher(t).Neighbours
		const count = 70_000
		entries := make(map[netip.Addr]neigh.NeighbourEntry, count)
		entry := neigh.NeighbourEntry{
			NextHop: netip.MustParseAddr("10.0.0.1"),
			HardwareRoute: neigh.HardwareRoute{
				SourceMAC:      [6]byte{2, 0, 0, 0, 0, 1},
				DestinationMAC: [6]byte{2, 0, 0, 0, 0, 2},
				Device:         "eth0",
			},
			UpdatedAt: time.Now(),
			State:     neigh.NeighbourStatePermanent,
		}
		for range count {
			entries[entry.NextHop] = entry
			entry.NextHop = entry.NextHop.Next()
		}
		snapshot := operatorfb.NewSwapNeighboursRequest("publisher", rcucache.NewCache(entries).View())
		_, err := client.SwapNeighbours(requestContext(t), snapshot)
		require.NoError(t, err)

		request := packRequest[operatorfb.ListNeighboursRequest](&operatorfb.ListNeighboursRequestT{
			TableName: "publisher",
		})
		response, err := client.List(requestContext(t), request, grpc.MaxCallRecvMsgSize(256*1024*1024))
		require.NoError(t, err)
		require.Equal(t, count, response.NeighboursLength())
	})
}

// Test_Operator_ExternalNeighbours_RefusedPublicationKeepsObservation
// verifies that a refused or cancelled publication leaves the last
// successful observation intact.
func Test_Operator_ExternalNeighbours_RefusedPublicationKeepsObservation(t *testing.T) {
	invalid := neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
	invalid[0].NextHop = &commonfb.IPAddressT{Addr: []byte{1, 2, 3}}
	cases := []struct {
		name    string
		request *xgrpc.FlatBuffer[operatorfb.SwapNeighboursRequest]
		// cancelled sends the request on a context cancelled beforehand.
		cancelled bool
		code      codes.Code
	}{
		{name: "unknown table", request: swapRequest("missing", nil), code: codes.NotFound},
		{name: "missing table name", request: swapRequest("", nil), code: codes.InvalidArgument},
		{name: "invalid snapshot", request: swapRequest("publisher", invalid), code: codes.InvalidArgument},
		{name: "cancelled publication", request: swapRequest("publisher", nil), cancelled: true, code: codes.Canceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				publisher := startNeighbourPublisher(t)
				publisher.Publish(t, neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0"))
				previous := publisher.ReadScope(t)

				time.Sleep(time.Second)
				ctx, cancel := context.WithCancel(requestContext(t))
				if tc.cancelled {
					cancel()
				}
				defer cancel()
				_, err := publisher.Neighbours.SwapNeighbours(ctx, tc.request)
				require.Equal(t, tc.code, status.Code(err))
				require.Equal(t, previous, publisher.ReadScope(t),
					"a refused publication must not refresh readiness")
			})
		})
	}
}

// neighbourPublisher is an operator without a netlink monitor and the
// neighbour table publisher an external publisher owns on it.
type neighbourPublisher struct {
	Neighbours *operatorfb.NeighbourServiceClient
	readiness  *operatorfb.ReadinessServiceClient
}

// startNeighbourPublisher runs an operator in the bubble and creates the
// table publisher on it, requiring that creating the table, metadata only,
// observes nothing.
//
// Fake time stands still unless slept, so the table is created a second
// after the first observation.
func startNeighbourPublisher(t *testing.T) *neighbourPublisher {
	t.Helper()

	network := memnet.NewNetwork()
	_, gateway := startMemoryGateway(t, network, "gw0")
	config := op.DefaultConfig()
	config.NetlinkMonitor.Disabled = true
	config.Readiness.ExpectBird = false
	config.Gateways = []operator.GatewayConfig{gateway}
	config.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
	connection := runMemoryOperator(t, network, config)
	publisher := &neighbourPublisher{
		Neighbours: operatorfb.NewNeighbourServiceClient(connection),
		readiness:  operatorfb.NewReadinessServiceClient(connection),
	}

	previous := publisher.ReadScope(t)
	require.Equal(t, readinessfb.StateSTATE_READY, previous.State)
	time.Sleep(time.Second)
	create := packRequest[operatorfb.CreateNeighbourTableRequest](&operatorfb.CreateNeighbourTableRequestT{Name: "publisher"})
	_, err := publisher.Neighbours.CreateTable(requestContext(t), create)
	require.NoError(t, err)
	require.Equal(t, previous, publisher.ReadScope(t), "table metadata is not an observation")

	return publisher
}

// Publish replaces the whole publisher table with entries a second of fake
// time after the previous call.
func (m *neighbourPublisher) Publish(t *testing.T, entries []*operatorfb.NeighbourEntryT) {
	t.Helper()

	time.Sleep(time.Second)
	_, err := m.Neighbours.SwapNeighbours(requestContext(t), swapRequest("publisher", entries))
	require.NoError(t, err)
}

// ReadScope returns the neighbours readiness scope.
func (m *neighbourPublisher) ReadScope(t *testing.T) *readinessfb.ScopeT {
	t.Helper()

	response, err := m.readiness.Ready(requestContext(t), readinessfb.NewRequest(), grpc.WaitForReady(true))
	require.NoError(t, err)
	for _, scope := range response.UnPack().Scopes {
		if scope.Name == "neighbours" {
			return scope
		}
	}
	t.Fatal("neighbours readiness scope is missing")
	return nil
}

// Test_Operator_MPLS_LoopApartFromL3 verifies that a flush of VPN routes
// publishes the MPLS table without republishing the FIB, that a flush of
// L3 routes publishes the FIB without republishing the MPLS table, and that
// the MPLS table reports ready in its own scope.
func Test_Operator_MPLS_LoopApartFromL3(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")
		cfg := op.DefaultConfig()
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gatewayConfig}
		cfg.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Static.Routes = []op.StaticRouteConfig{staticPath("10.10.0.0/24", "192.0.2.1")}
		cfg.MPLS = testMPLSSources
		connection := runMemoryOperator(t, network, cfg)

		entries := neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
		_, err := operatorfb.NewNeighbourServiceClient(connection).SwapNeighbours(
			requestContext(t), swapRequest("static", entries), grpc.WaitForReady(true),
		)
		require.NoError(t, err)
		settle()
		fibWrites, _ := gateway.receivedWrites()
		require.NotEmpty(t, fibWrites, "the static FIB must be published first")
		require.Empty(t, gateway.receivedMPLSTables(), "no MPLS table before a VPN route")

		feed, err := operatorfb.NewRouteServiceClient(connection).FeedRIB(t.Context())
		require.NoError(t, err)
		route := func(prefix string, distinguisher uint64, labels ...uint32) *xgrpc.FlatBuffer[operatorfb.FeedRIBRequest] {
			network := routePrefix(netip.MustParsePrefix(prefix))
			return packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{
				Name: "route0",
				Updates: []*operatorfb.UpdateT{{
					Route: &operatorfb.RouteT{
						Prefix:             network,
						NextHop:            commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
						Peer:               commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
						RouteDistinguisher: distinguisher,
						Source:             operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
						MplsLabelStack:     labels,
					},
				}},
			})
		}

		require.NoError(t, feed.Send(route("10.0.0.0/24", 1, 100)))
		require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{Name: "route0"})))
		settle()
		tables := gateway.receivedMPLSTables()
		require.Len(t, tables, 1)
		require.Equal(t, "route0", string(tables[0].Name()))
		require.Equal(t, 1, tables[0].RulesLength())
		writes, _ := gateway.receivedWrites()
		require.Len(t, writes, len(fibWrites), "a VPN flush must not republish the FIB")

		require.NoError(t, feed.Send(route("10.20.0.0/24", 0)))
		require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{Name: "route0"})))
		settle()
		writes, _ = gateway.receivedWrites()
		require.Greater(t, len(writes), len(fibWrites), "an L3 flush must republish the FIB")
		require.Len(t, gateway.receivedMPLSTables(), 1, "an L3 flush must not republish the MPLS table")

		response, err := operatorfb.NewReadinessServiceClient(connection).Ready(requestContext(t), readinessfb.NewRequest("mpls:gw0"))
		require.NoError(t, err)
		require.Equal(t, 1, response.ScopesLength())
		require.Equal(t, readinessfb.StateSTATE_READY, response.UnPack().Scopes[0].State)

		_, err = feed.CloseAndRecv()
		require.NoError(t, err)
	})
}

// Test_Operator_MPLS_SnapshotAfterSlowPush verifies that both gateways
// receive the latest snapshot once a slow push completes.
func Test_Operator_MPLS_SnapshotAfterSlowPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		slow, gw0 := startMemoryGateway(t, network, "gw0")
		fast, gw1 := startMemoryGateway(t, network, "gw1")
		cfg := op.DefaultConfig()
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gw0, gw1}
		cfg.Reconcile.Interval = xcfg.MustNonZero(7 * operator.RebuildWindow / 2)
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		cfg.MPLS = testMPLSSources
		connection := runMemoryOperator(t, network, cfg)
		feed, err := operatorfb.NewRouteServiceClient(connection).FeedRIB(t.Context())
		require.NoError(t, err)
		hold := slow.holdMPLSWrites()
		for _, prefix := range []string{"10.0.0.0/24", "10.0.1.0/24", "10.0.2.0/24"} {
			network := routePrefix(netip.MustParsePrefix(prefix))
			require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{
				Name: "route0",
				Updates: []*operatorfb.UpdateT{{
					Route: &operatorfb.RouteT{
						Prefix:             network,
						NextHop:            commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
						Peer:               commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
						RouteDistinguisher: 1,
						Source:             operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
						MplsLabelStack:     []uint32{100},
					},
				}},
			})))
			require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{Name: "route0"})))
			settle()
		}
		require.Len(t, fast.receivedMPLSTables(), 1)
		require.Empty(t, slow.receivedMPLSTables())
		// A poll queued during the slow push must not repeat the next snapshot.
		time.Sleep(operator.RebuildWindow / 2)
		synctest.Wait()
		close(hold)
		settle()
		for _, gateway := range []*fakeGateway{slow, fast} {
			tables := gateway.receivedMPLSTables()
			require.Len(t, tables, 2)
			require.Equal(t, 1, tables[0].RulesLength())
			require.Equal(t, 3, tables[1].RulesLength())
		}
		_, err = feed.CloseAndRecv()
		require.NoError(t, err)
	})
}

// Test_NewOperator_MPLSZeroPushTimeoutRefused verifies that an operator
// rejects a zero push timeout at startup when MPLS is enabled.
func Test_NewOperator_MPLSZeroPushTimeoutRefused(t *testing.T) {
	cfg := op.DefaultConfig()
	cfg.NetlinkMonitor.Disabled = true
	cfg.Gateways = []operator.GatewayConfig{{Name: "gw0", Endpoint: xcfg.MustNonEmptyString("[::1]:1")}}
	cfg.MPLS = testMPLSSources
	cfg.MPLS.PushTimeout = 0

	runnable, err := op.NewOperator(cfg)
	require.EqualError(t, err, "invalid MPLS config: push_timeout 0s is not positive")
	require.Nil(t, runnable)
}

// Test_Operator_MPLS_LastRouteWithdrawnKeepsTable verifies that withdrawing
// the last VPN route publishes no empty table and degrades the MPLS scope.
func Test_Operator_MPLS_LastRouteWithdrawnKeepsTable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")
		cfg := op.DefaultConfig()
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gatewayConfig}
		cfg.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		cfg.MPLS = testMPLSSources
		connection := runMemoryOperator(t, network, cfg)
		settle()
		require.Empty(t, gateway.receivedMPLSTables(), "no MPLS table before a VPN route")

		prefix := routePrefix(netip.MustParsePrefix("10.0.0.0/24"))
		vpnRoute := func(isDelete bool) *xgrpc.FlatBuffer[operatorfb.FeedRIBRequest] {
			return packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{
				Name: "route0",
				Updates: []*operatorfb.UpdateT{{
					IsDelete: isDelete,
					Route: &operatorfb.RouteT{
						Prefix:             prefix,
						NextHop:            commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
						Peer:               commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
						RouteDistinguisher: 1,
						Source:             operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
						MplsLabelStack:     []uint32{100},
					},
				}},
			})
		}
		mplsState := func() readinessfb.State {
			response, err := operatorfb.NewReadinessServiceClient(connection).Ready(requestContext(t), readinessfb.NewRequest("mpls:gw0"))
			require.NoError(t, err)
			require.Equal(t, 1, response.ScopesLength())
			return response.UnPack().Scopes[0].State
		}

		feed, err := operatorfb.NewRouteServiceClient(connection).FeedRIB(t.Context())
		require.NoError(t, err)
		require.NoError(t, feed.Send(vpnRoute(false)))
		require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{Name: "route0"})))
		settle()
		tables := gateway.receivedMPLSTables()
		require.Len(t, tables, 1)
		require.Equal(t, 1, tables[0].RulesLength())
		require.Equal(t, readinessfb.StateSTATE_READY, mplsState())

		require.NoError(t, feed.Send(vpnRoute(true)))
		require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{Name: "route0"})))
		settle()
		require.Len(t, gateway.receivedMPLSTables(), 1, "an empty MPLS table must not be published")
		require.NotEqual(t, readinessfb.StateSTATE_READY, mplsState())

		_, err = feed.CloseAndRecv()
		require.NoError(t, err)
	})
}

// Test_Operator_MPLS_DisabledWithoutSources verifies that an operator
// without MPLS sources keeps VPN routes out of the L3 RIB, publishes no MPLS
// table, leaves the FIB alone on a VPN flush and reports no MPLS scope.
func Test_Operator_MPLS_DisabledWithoutSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		network := memnet.NewNetwork()
		gateway, gatewayConfig := startMemoryGateway(t, network, "gw0")
		cfg := op.DefaultConfig()
		cfg.NetlinkMonitor.Disabled = true
		cfg.Readiness.ExpectBird = false
		cfg.Gateways = []operator.GatewayConfig{gatewayConfig}
		cfg.Reconcile.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Register.Interval = xcfg.MustNonZero(time.Hour)
		cfg.Static.Routes = []op.StaticRouteConfig{staticPath("10.10.0.0/24", "192.0.2.1")}
		connection := runMemoryOperator(t, network, cfg)

		entries := neighbourEntries("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, "eth0")
		_, err := operatorfb.NewNeighbourServiceClient(connection).SwapNeighbours(
			requestContext(t), swapRequest("static", entries), grpc.WaitForReady(true),
		)
		require.NoError(t, err)
		settle()
		fibWrites, _ := gateway.receivedWrites()
		require.NotEmpty(t, fibWrites, "the static FIB must be published first")

		prefix := routePrefix(netip.MustParsePrefix("10.0.0.0/24"))
		routes := operatorfb.NewRouteServiceClient(connection)
		feed, err := routes.FeedRIB(t.Context())
		require.NoError(t, err)
		require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{
			Name: "route0",
			Updates: []*operatorfb.UpdateT{{
				Route: &operatorfb.RouteT{
					Prefix:             prefix,
					NextHop:            commonfb.NewIPAddressFromAddr(netip.MustParseAddr("192.0.2.1")),
					Peer:               commonfb.NewIPAddressFromAddr(netip.MustParseAddr("198.51.100.1")),
					RouteDistinguisher: 1,
					Source:             operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
					MplsLabelStack:     []uint32{100},
				},
			}},
		})))
		require.NoError(t, feed.Send(packRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{Name: "route0"})))
		settle()

		require.Empty(t, gateway.receivedMPLSTables())
		writes, _ := gateway.receivedWrites()
		require.Len(t, writes, len(fibWrites), "a VPN flush must not republish the FIB")

		shown, err := routes.ShowRoutes(requestContext(t), packRequest[operatorfb.ShowRoutesRequest](&operatorfb.ShowRoutesRequestT{Name: "route0"}))
		require.NoError(t, err)
		var route operatorfb.Route
		for idx := range shown.RoutesLength() {
			shown.Routes(&route, idx)
			shownPrefix, err := route.Prefix(nil).ToPrefix()
			require.NoError(t, err)
			require.NotEqual(t, netip.MustParsePrefix("10.0.0.0/24"), shownPrefix, "the VPN route must stay out of the L3 RIB")
		}

		readiness, err := operatorfb.NewReadinessServiceClient(connection).Ready(requestContext(t), readinessfb.NewRequest())
		require.NoError(t, err)
		for _, scope := range readiness.UnPack().Scopes {
			require.NotEqual(t, "mpls:gw0", scope.Name)
		}

		_, err = feed.CloseAndRecv()
		require.NoError(t, err)
	})
}
