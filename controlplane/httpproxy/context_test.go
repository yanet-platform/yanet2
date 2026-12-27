package httpproxy_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/httpproxy"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
)

// ctxObservation is what a probe handler saw once the context it was given
// terminated.
type ctxObservation struct {
	err error
}

// ringsProbeServer blocks the unary call on the request context,
// signaling entry and then publishing the context's terminal state.
type ringsProbeServer struct {
	ringfb.UnimplementedRingServiceServer
	entered chan struct{}
	results chan ctxObservation
}

func (m *ringsProbeServer) ListRings(
	ctx context.Context,
	request *ringfb.ListRingsRequest,
) (*xgrpc.FlatBuffer[ringfb.ListRingsResponse], error) {
	m.entered <- struct{}{}
	<-ctx.Done()
	m.results <- ctxObservation{err: ctx.Err()}
	return nil, ctx.Err()
}

// recordsProbeServer blocks RingService.ReadRecords on the stream context,
// signaling entry and then publishing the context's terminal state.
type recordsProbeServer struct {
	ringfb.UnimplementedRingServiceServer
	entered chan struct{}
	results chan ctxObservation
}

func (m *recordsProbeServer) ReadRecords(
	request *ringfb.ReadRecordsRequest,
	stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[ringfb.RecordBatch]],
) error {
	ctx := stream.Context()
	m.entered <- struct{}{}
	<-ctx.Done()
	m.results <- ctxObservation{err: ctx.Err()}
	return ctx.Err()
}

// passthroughBackend is a Backend that hands the given ctx straight
// through to a real gRPC connection, standing in for the ctx-derivation the
// gateway's own backend performs.
type passthroughBackend struct {
	conn *grpc.ClientConn
}

func (m passthroughBackend) GetConnection(ctx context.Context, _ string) (context.Context, *grpc.ClientConn, error) {
	return ctx, m.conn, nil
}

// TestServeHTTP_ClientAbortPropagatesToBackendCtx verifies that aborting an
// in-flight HTTP request cancels the backend gRPC handler's context.
func TestServeHTTP_ClientAbortPropagatesToBackendCtx(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	entered := make(chan struct{}, 1)
	results := make(chan ctxObservation, 1)

	grpcServer := grpc.NewServer()
	ringfb.RegisterRingServiceServer(grpcServer, &ringsProbeServer{entered: entered, results: results})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	handler := httpproxy.NewHTTPHandler(passthroughBackend{conn: conn}, everyServiceRegistry{}, admitAll)
	server := httptest.NewServer(handler)
	// The conn.Close call must run before server.Close: server.Close drains the
	// in-flight HTTP request, which stays outstanding until closing conn
	// unblocks the handler goroutine parked in conn.Invoke. Registering
	// conn's cleanup after server.Close's here puts it first under LIFO.
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = conn.Close() })

	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(
		reqCtx, http.MethodPost,
		server.URL+"/api"+ringfb.RingService_ListRings_FullMethodName,
		bytes.NewReader(fbtest.Receive(ringfb.NewListRingsRequest()).Table().Bytes),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/flatbuffers")
	req.Header.Set("Accept", "application/flatbuffers")

	go func() {
		resp, doErr := server.Client().Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("backend handler was never entered")
	}

	select {
	case observation := <-results:
		t.Fatalf("backend handler observed termination before the client aborted: %v", observation.err)
	case <-time.After(250 * time.Millisecond):
	}

	cancel()

	select {
	case observation := <-results:
		require.ErrorIs(t, observation.err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("backend handler did not observe the aborted HTTP request")
	}
}

// TestServeHTTP_ClientAbortPropagatesToBackendCtx_Streaming verifies that
// aborting an HTTP stream cancels the backend gRPC handler's context.
func TestServeHTTP_ClientAbortPropagatesToBackendCtx_Streaming(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	entered := make(chan struct{}, 1)
	results := make(chan ctxObservation, 1)

	grpcServer := grpc.NewServer()
	ringfb.RegisterRingServiceServer(grpcServer, &recordsProbeServer{entered: entered, results: results})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)

	handler := httpproxy.NewHTTPHandler(passthroughBackend{conn: conn}, everyServiceRegistry{}, admitAll)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = conn.Close() })

	reqCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(
		reqCtx, http.MethodPost,
		server.URL+"/api"+ringfb.RingService_ReadRecords_FullMethodName,
		bytes.NewReader(fbtest.Receive(ringfb.NewReadRecordsRequest("capture")).Table().Bytes),
	)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/flatbuffers")
	req.Header.Set("Accept", "application/x-flatbuffers-stream")

	go func() {
		resp, doErr := server.Client().Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("backend handler was never entered")
	}

	select {
	case observation := <-results:
		t.Fatalf("backend handler observed termination before the client aborted: %v", observation.err)
	case <-time.After(250 * time.Millisecond):
	}

	cancel()

	select {
	case observation := <-results:
		require.ErrorIs(t, observation.err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("backend handler did not observe the aborted HTTP request")
	}
}
