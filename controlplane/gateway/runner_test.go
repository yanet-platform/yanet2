package gateway_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	pipelinefb "github.com/yanet-platform/yanet2/operators/pipeline/operatorfb/v1"
)

// probeService exposes a FlatBuffers probe under a module name, with an
// endpoint of its own the runner must ignore.
type probeService struct {
	messages.UnimplementedProbeServer
}

func (m *probeService) Name() string     { return "probe-module" }
func (m *probeService) Endpoint() string { return "127.0.0.1:0" }

func (m *probeService) ServicesNames() []string {
	return []string{messages.Probe_ServiceDesc.ServiceName}
}

func (m *probeService) RegisterService(server *grpc.Server) {
	messages.RegisterProbeServer(server, m)
}

func (m *probeService) Lookup(
	context.Context,
	*messages.Request,
) (*xgrpc.FlatBuffer[messages.Response], error) {
	return flatBuffersResponse(1), nil
}

// startServiceRunner runs runner until the test ends, failing the test if
// it does not register within a bounded time or exits with an error.
func startServiceRunner(t *testing.T, runner *gateway.InProcessServiceRunner) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return runner.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	select {
	case <-runner.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("service runner did not become ready")
	}
}

// Test_InProcessServiceRunner_Run_ServesThroughRegistry verifies that a
// runner answers RPCs through the registry's connection to it.
//
// The services are recorded as in-process backends labeled with the
// gateway's endpoint, the address they are reachable at from outside.
func Test_InProcessServiceRunner_Run_ServesThroughRegistry(t *testing.T) {
	t.Parallel()

	const gatewayEndpoint = "gateway.test:8080"
	serviceName := messages.Probe_ServiceDesc.ServiceName

	registry := gateway.NewBackendRegistry()
	t.Cleanup(func() { _ = registry.Close() })

	startServiceRunner(t, gateway.NewInProcessServiceRunner(&probeService{}, registry, gatewayEndpoint))

	entry := getBackendEntry(t, registry, serviceName)
	require.Equal(t, gateway.BackendKindInProcess, entry.Kind())
	require.Equal(t, gatewayEndpoint, entry.Endpoint())

	backend, release, ok := registry.GetBackend(serviceName)
	require.True(t, ok)
	defer release()

	ctx, conn, err := backend.GetConnection(t.Context(), messages.Probe_Lookup_FullMethodName)
	require.NoError(t, err)

	response, err := messages.NewProbeClient(conn).Lookup(ctx, flatBuffersRequest("edge"))
	require.NoError(t, err)
	require.Equal(t, uint64(1), response.Total(nil).Value())
}

// Test_InProcessServiceRunner_Run_ShutsDownWithOpenStream verifies that the
// runner returns within a bounded time after its context is canceled.
//
// A client keeps a server-streaming RPC open on the runner's own gRPC server
// meanwhile, reproducing the hang an unattended readiness watch causes on
// shutdown.
func Test_InProcessServiceRunner_Run_ShutsDownWithOpenStream(t *testing.T) {
	t.Parallel()

	registry := gateway.NewBackendRegistry()
	t.Cleanup(func() { _ = registry.Close() })

	runner := gateway.NewInProcessServiceRunner(&blockingReadinessService{}, registry, "gateway.test:8080")

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return runner.Run(ctx) })

	select {
	case <-runner.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("service runner did not become ready")
	}

	backend, release, ok := registry.GetBackend(ynfbReadinessServiceName)
	require.True(t, ok)
	defer release()

	streamCtx, conn, err := backend.GetConnection(t.Context(), "/"+ynfbReadinessServiceName+"/Watch")
	require.NoError(t, err)

	// This client uses the proxy connection directly, so it must override
	// the opaque frame codec. Leave the stream open across shutdown.
	_ = watchUntilOpen(t, streamCtx, ynfb.NewReadinessServiceClient(conn),
		grpc.ForceCodecV2(encoding.GetCodecV2(xgrpc.FlatBuffersName)),
	)

	cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- group.Wait() }()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("service runner did not return within the shutdown grace period")
	}
}

// recordingValidateProbeServer records whether its handlers ran, so a
// wiring test can assert an invalid probe request never reaches them.
type recordingValidateProbeServer struct {
	unaryCalled  atomic.Bool
	streamCalled atomic.Bool
}

func (m *recordingValidateProbeServer) Ready(
	context.Context,
	*readinessfb.ReadyRequest,
) (*xgrpc.FlatBuffer[readinessfb.ReadyResponse], error) {
	m.unaryCalled.Store(true)
	return (&readinessfb.ReadyResponseT{}).Encode()
}

func (m *recordingValidateProbeServer) Watch(
	request *readinessfb.ReadyRequest,
	stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[readinessfb.ReadyResponse]],
) error {
	m.streamCalled.Store(true)
	return nil
}

var validateProbeServiceName = pipelinefb.ReadinessService_ServiceDesc.ServiceName

// validateProbeModuleService is a Service that registers the probe service
// and contributes its own unary interceptor.
//
// The interceptor records the status code every call resolves with,
// standing in for a module's own interceptor, such as metrics, that must
// still observe a request the validate interceptor goes on to reject.
type validateProbeModuleService struct {
	probe         *recordingValidateProbeServer
	observedCodes chan codes.Code
}

func (m *validateProbeModuleService) Name() string     { return "validate-probe-module" }
func (m *validateProbeModuleService) Endpoint() string { return "" }

func (m *validateProbeModuleService) ServicesNames() []string {
	return []string{validateProbeServiceName}
}

func (m *validateProbeModuleService) RegisterService(server *grpc.Server) {
	pipelinefb.RegisterReadinessServiceServer(server, m.probe)
}

func (m *validateProbeModuleService) UnaryServerInterceptors() []grpc.UnaryServerInterceptor {
	return []grpc.UnaryServerInterceptor{
		func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			resp, err := handler(ctx, req)
			select {
			case m.observedCodes <- status.Code(err):
			default:
			}
			return resp, err
		},
	}
}

// Test_InProcessServiceRunner_Run_RejectsInvalidProbeUnary verifies that an
// invalid unary request never reaches the handler.
//
// A module's own unary interceptor still observes that rejection.
func Test_InProcessServiceRunner_Run_RejectsInvalidProbeUnary(t *testing.T) {
	t.Parallel()

	registry := gateway.NewBackendRegistry()
	t.Cleanup(func() { _ = registry.Close() })

	probe := &recordingValidateProbeServer{}
	module := &validateProbeModuleService{probe: probe, observedCodes: make(chan codes.Code, 1)}

	startServiceRunner(t, gateway.NewInProcessServiceRunner(module, registry, "gateway.test:8080"))

	backend, release, ok := registry.GetBackend(validateProbeServiceName)
	require.True(t, ok)
	defer release()

	ctx, conn, err := backend.GetConnection(t.Context(), pipelinefb.ReadinessService_Ready_FullMethodName)
	require.NoError(t, err)

	_, invokeErr := pipelinefb.NewReadinessServiceClient(conn).Ready(ctx, readinessfb.NewRequest("\xff"))
	require.Equal(t, codes.InvalidArgument, status.Code(invokeErr))
	require.False(t, probe.unaryCalled.Load(), "handler must not run for an invalid probe request")

	select {
	case observed := <-module.observedCodes:
		require.Equal(t, codes.InvalidArgument, observed, "module interceptor must observe the rejected request")
	case <-time.After(5 * time.Second):
		t.Fatal("module interceptor did not observe the request")
	}
}

// Test_InProcessServiceRunner_Run_RejectsInvalidProbeStream verifies that an
// invalid streamed request never reaches the handler.
func Test_InProcessServiceRunner_Run_RejectsInvalidProbeStream(t *testing.T) {
	t.Parallel()

	registry := gateway.NewBackendRegistry()
	t.Cleanup(func() { _ = registry.Close() })

	probe := &recordingValidateProbeServer{}
	module := &validateProbeModuleService{probe: probe, observedCodes: make(chan codes.Code, 1)}

	startServiceRunner(t, gateway.NewInProcessServiceRunner(module, registry, "gateway.test:8080"))

	backend, release, ok := registry.GetBackend(validateProbeServiceName)
	require.True(t, ok)
	defer release()

	ctx, conn, err := backend.GetConnection(t.Context(), pipelinefb.ReadinessService_Watch_FullMethodName)
	require.NoError(t, err)

	stream, err := pipelinefb.NewReadinessServiceClient(conn).Watch(ctx, readinessfb.NewRequest("\xff"))
	require.NoError(t, err)
	_, recvErr := stream.Recv()
	require.Equal(t, codes.InvalidArgument, status.Code(recvErr))
	require.False(t, probe.streamCalled.Load(), "handler must not run for an invalid probe request")
}
