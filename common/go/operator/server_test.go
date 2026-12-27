package operator

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/readiness"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	readinessfb "github.com/yanet-platform/yanet2/common/readinessfb/v1"
	pipelinefb "github.com/yanet-platform/yanet2/operators/pipeline/operatorfb/v1"
)

// TestGRPCServer_Run_ShutsDownWithOpenStream verifies that GRPCServer.Run
// returns within a bounded time after its context is canceled, even while a
// client keeps a server-streaming ReadinessService.Watch call open,
// reproducing the hang a bare GracefulStop causes for an operator whose
// readiness stream is proxied through the gateway.
func TestGRPCServer_Run_ShutsDownWithOpenStream(t *testing.T) {
	t.Parallel()

	registrar := NewReadinessServiceRegistrar("pipeline", readiness.NewTracker(nil))

	server, serviceNames := NewGRPCServer(GRPCServerConfig{}, []ServiceRegistrar{registrar}, WithGRPCLog(zap.NewNop()))
	require.Equal(t, []string{pipelinefb.ReadinessService_ServiceDesc.ServiceName}, serviceNames)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())

	var group errgroup.Group
	group.Go(func() error {
		return server.Run(ctx, listener)
	})

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	client := pipelinefb.NewReadinessServiceClient(conn)

	// The stream is deliberately left open: the client never calls
	// CloseSend or cancels its context, matching the reproduction where an
	// open readiness watch wedges GracefulStop forever.
	var stream grpc.ServerStreamingClient[readinessfb.ReadyResponse]
	require.Eventually(t, func() bool {
		var watchErr error
		stream, watchErr = client.Watch(t.Context(), readinessfb.NewRequest())
		if watchErr != nil {
			return false
		}

		_, watchErr = stream.Recv()
		return watchErr == nil
	}, 5*time.Second, 50*time.Millisecond, "failed to open readiness watch stream")

	cancel()

	runErr := make(chan error, 1)
	go func() { runErr <- group.Wait() }()

	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("GRPCServer.Run did not return within the shutdown grace period")
	}
}

// recordingValidateProbeServer records whether its handlers ran, so a
// wiring test can assert an invalid probe request never reaches them.
type recordingValidateProbeServer struct {
	unaryCalled  atomic.Bool
	streamCalled atomic.Bool
}

func (m *recordingValidateProbeServer) Ready(
	ctx context.Context,
	request *readinessfb.ReadyRequest,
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

// startValidateProbeServer serves the probe on the operator's real gRPC server
// until the test ends.
func startValidateProbeServer(t *testing.T) (probe *recordingValidateProbeServer, conn *grpc.ClientConn) {
	t.Helper()

	probe = &recordingValidateProbeServer{}
	registrar := func(server *grpc.Server) string {
		pipelinefb.RegisterReadinessServiceServer(server, probe)
		return pipelinefb.ReadinessService_ServiceDesc.ServiceName
	}

	server, _ := NewGRPCServer(GRPCServerConfig{}, []ServiceRegistrar{registrar}, WithGRPCLog(zap.NewNop()))

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return server.Run(ctx, listener) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	conn, err = grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return probe, conn
}

// Test_NewGRPCServer_RejectsInvalidProbeUnary verifies that an invalid unary
// request never reaches the handler.
func Test_NewGRPCServer_RejectsInvalidProbeUnary(t *testing.T) {
	t.Parallel()

	probe, conn := startValidateProbeServer(t)

	_, invokeErr := pipelinefb.NewReadinessServiceClient(conn).Ready(t.Context(), readinessfb.NewRequest("\xff"))

	statusErr, ok := status.FromError(invokeErr)
	require.True(t, ok)
	require.Equal(t, codes.InvalidArgument, statusErr.Code())
	require.Equal(t, "scope 0 must be valid UTF-8", statusErr.Message())
	require.False(t, probe.unaryCalled.Load(), "handler must not run for an invalid probe request")
}

// Test_NewGRPCServer_RejectsInvalidProbeStream verifies that an invalid
// streamed request never reaches the handler.
func Test_NewGRPCServer_RejectsInvalidProbeStream(t *testing.T) {
	t.Parallel()

	probe, conn := startValidateProbeServer(t)

	stream, err := pipelinefb.NewReadinessServiceClient(conn).Watch(t.Context(), readinessfb.NewRequest("\xff"))
	require.NoError(t, err)

	_, recvErr := stream.Recv()
	statusErr, ok := status.FromError(recvErr)
	require.True(t, ok)
	require.Equal(t, codes.InvalidArgument, statusErr.Code())
	require.Equal(t, "scope 0 must be valid UTF-8", statusErr.Message())
	require.False(t, probe.streamCalled.Load(), "handler must not run for an invalid probe request")
}
