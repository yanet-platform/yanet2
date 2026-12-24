package xgrpc_test

import (
	"context"
	"flag"
	"io"
	"net"
	"os/exec"
	"sync/atomic"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

var rustClient = flag.Bool("rust-client", false, "run the FlatBuffers client with Cargo")

// probeRequest returns a finished request with a single named node.
func probeRequest(name string) *xgrpc.FlatBuffer[messages.Request] {
	builder := flatbuffers.NewBuilder(64)
	label := builder.CreateString(name)
	messages.NodeStart(builder)
	messages.NodeAddName(builder, label)
	node := messages.NodeEnd(builder)
	messages.RequestStart(builder)
	messages.RequestAddRoot(builder, node)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	return xgrpc.TakeFlatBuffer[messages.Request](builder)
}

func probeResponse(total uint64) *xgrpc.FlatBuffer[messages.Response] {
	builder := flatbuffers.NewBuilder(64)
	finishProbeResponse(builder, total)
	return xgrpc.TakeFlatBuffer[messages.Response](builder)
}

func finishProbeResponse(builder *flatbuffers.Builder, total uint64) {
	messages.TotalStart(builder)
	messages.TotalAddValue(builder, total)
	value := messages.TotalEnd(builder)
	messages.ResponseStart(builder)
	messages.ResponseAddTotal(builder, value)
	messages.FinishResponseBuffer(builder, messages.ResponseEnd(builder))
}

type probeServer struct {
	received atomic.Int32
}

type countingRequest struct {
	messages.Request
	Checks int
}

func (m *countingRequest) InitFlatBuffer(data []byte) bool {
	m.Checks++
	return m.Request.InitFlatBuffer(data)
}

func (m *probeServer) Lookup(ctx context.Context, request *messages.Request) (*xgrpc.FlatBuffer[messages.Response], error) {
	m.received.Add(1)
	name := request.Root(nil).Name()
	if len(name) == 0 {
		return nil, status.Error(codes.NotFound, "no such node")
	}
	return probeResponse(uint64(len(name))), nil
}

func (m *probeServer) Watch(
	request *messages.Request, stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[messages.Response]],
) error {
	size := uint64(len(request.Root(nil).Name()))
	if err := stream.Send(probeResponse(size)); err != nil {
		return err
	}
	return stream.Send(probeResponse(size + 1))
}

func (m *probeServer) Write(stream grpc.ClientStreamingServer[messages.Request, xgrpc.FlatBuffer[messages.Response]]) error {
	var requests []*messages.Request
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		m.received.Add(1)
		requests = append(requests, request)
	}
	var total uint64
	for _, request := range requests {
		total += uint64(len(request.Root(nil).Name()))
	}
	return stream.SendAndClose(probeResponse(total))
}

func (m *probeServer) Exchange(stream grpc.BidiStreamingServer[messages.Request, xgrpc.FlatBuffer[messages.Response]]) error {
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := stream.Send(probeResponse(uint64(len(request.Root(nil).Name())))); err != nil {
			return err
		}
	}
}

// serveProbe echoes call metadata alongside FlatBuffers and protobuf responses.
func serveProbe(t *testing.T, listener net.Listener, service *probeServer) {
	t.Helper()
	interceptor := func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		trailer := metadata.Pairs("method", info.FullMethod)
		trailer.Set("trace", metadata.ValueFromIncomingContext(ctx, "trace")...)
		if err := grpc.SetTrailer(ctx, trailer); err != nil {
			return nil, err
		}
		return handler(ctx, request)
	}
	server := grpc.NewServer(grpc.UnaryInterceptor(interceptor))
	messages.RegisterProbeServer(server, service)
	grpc_health_v1.RegisterHealthServer(server, health.NewServer())
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
}

// newProbeConnection keeps Go callers on an in-memory connection.
func newProbeConnection(t *testing.T, service *probeServer) *grpc.ClientConn {
	t.Helper()
	network := memnet.NewNetwork()
	serveProbe(t, network.Listen("probe"), service)
	connection, err := grpc.NewClient("passthrough:///probe",
		grpc.WithContextDialer(network.Dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	return connection
}

// Test_FlatBuffers_RustClient verifies that the generated Rust client can
// call the same grpc-go service over HTTP/2 for all four RPC shapes.
func Test_FlatBuffers_RustClient(t *testing.T) {
	if !*rustClient {
		t.Skip("run make test-flatbuffers to include the Rust client")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	service := &probeServer{}
	serveProbe(t, listener, service)

	client := exec.CommandContext(
		t.Context(), "cargo", "test", "--locked", "-p", "yanet-cli-rpc-tests",
		"--test", "client", "--", "--ignored", "--exact", "test_grpc_go_mixed_calls",
	)
	client.Env = append(client.Environ(), "YANET_PROBE_ENDPOINT=http://"+listener.Addr().String())
	output, err := client.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Positive(t, service.received.Load(), "the Rust client made no calls")
}

// Test_FlatBuffers_MixedCalls verifies that the generated client selects the
// wire format per call and preserves interceptors, metadata and status codes.
func Test_FlatBuffers_MixedCalls(t *testing.T) {
	connection := newProbeConnection(t, &probeServer{})
	protobuf := grpc_health_v1.NewHealthClient(connection)
	client := messages.NewProbeClient(connection)
	ctx := metadata.AppendToOutgoingContext(t.Context(), "trace", "edge")
	for range 2 {
		healthResponse, err := protobuf.Check(ctx, &grpc_health_v1.HealthCheckRequest{})
		require.NoError(t, err)
		require.Equal(t, grpc_health_v1.HealthCheckResponse_SERVING, healthResponse.Status)

		var header, trailer metadata.MD
		response, err := client.Lookup(ctx, probeRequest("edge"),
			grpc.Header(&header), grpc.Trailer(&trailer), grpc.UseCompressor(gzip.Name),
		)
		require.NoError(t, err)
		require.Equal(t, uint64(4), response.Total(nil).Value())
		require.Equal(t, []string{"application/grpc+flatbuffers"}, header.Get("content-type"))
		require.Equal(t, []string{"/messages.v1.Probe/Lookup"}, trailer.Get("method"))
		require.Equal(t, []string{"edge"}, trailer.Get("trace"))
	}
	_, err := client.Lookup(ctx, probeRequest(""))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_FlatBuffers_Streams verifies that each direction uses its own RPC
// path and earlier messages stay readable after the end of the stream.
func Test_FlatBuffers_Streams(t *testing.T) {
	client := messages.NewProbeClient(newProbeConnection(t, &probeServer{}))
	ctx := t.Context()
	request := probeRequest("edge")
	watch, err := client.Watch(ctx, request)
	require.NoError(t, err)
	first, err := watch.Recv()
	require.NoError(t, err)
	second, err := watch.Recv()
	require.NoError(t, err)
	_, err = watch.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, uint64(4), first.Total(nil).Value())
	require.Equal(t, uint64(5), second.Total(nil).Value())

	write, err := client.Write(ctx)
	require.NoError(t, err)
	require.NoError(t, write.Send(request))
	require.NoError(t, write.Send(probeRequest("a")))
	response, err := write.CloseAndRecv()
	require.NoError(t, err)
	require.Equal(t, uint64(5), response.Total(nil).Value())

	exchange, err := client.Exchange(ctx)
	require.NoError(t, err)
	require.NoError(t, exchange.Send(request))
	response, err = exchange.Recv()
	require.NoError(t, err)
	require.Equal(t, uint64(4), response.Total(nil).Value())
	require.NoError(t, exchange.CloseSend())
	_, err = exchange.Recv()
	require.ErrorIs(t, err, io.EOF)
}

// Test_FlatBuffers_MalformedInput verifies that a missing required root is
// rejected before dispatch and on the second element of a client stream.
func Test_FlatBuffers_MalformedInput(t *testing.T) {
	service := &probeServer{}
	client := messages.NewProbeClient(newProbeConnection(t, service))
	builder := flatbuffers.NewBuilder(32)
	messages.RequestStart(builder)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	invalid := xgrpc.TakeFlatBuffer[messages.Request](builder)

	_, err := client.Lookup(t.Context(), invalid)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Zero(t, service.received.Load())

	stream, err := client.Write(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Send(probeRequest("first")))
	require.NoError(t, stream.Send(invalid))
	_, err = stream.CloseAndRecv()
	require.Equal(t, codes.Internal, status.Code(err))
	require.Equal(t, int32(1), service.received.Load())
}

// Test_FlatBuffers_Subtype verifies that default protobuf calls cannot
// enter a FlatBuffers method even when no stream elements are sent.
func Test_FlatBuffers_Subtype(t *testing.T) {
	connection := newProbeConnection(t, &probeServer{})
	ctx := t.Context()
	err := connection.Invoke(ctx, "/messages.v1.Probe/Lookup", &emptypb.Empty{}, &emptypb.Empty{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	stream, err := connection.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true}, "/messages.v1.Probe/Write")
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	require.Equal(t, codes.InvalidArgument, status.Code(stream.RecvMsg(&emptypb.Empty{})))
}

// Test_FlatBuffers_Ownership verifies that a decoded response survives reuse
// of the transport buffers, including when all bytes arrived in one fragment.
func Test_FlatBuffers_Ownership(t *testing.T) {
	codec := encoding.GetCodecV2("flatbuffers")
	require.NotNil(t, codec)
	snapshot := probeResponse(42)
	for _, split := range []bool{false, true} {
		encoded, err := codec.Marshal(snapshot)
		require.NoError(t, err)
		data := encoded.Materialize()
		encoded.Free()
		input := mem.BufferSlice{mem.SliceBuffer(data)}
		if split {
			input = mem.BufferSlice{mem.SliceBuffer(data[:2]), mem.SliceBuffer(data[2:])}
		}

		var response messages.Response
		require.NoError(t, codec.Unmarshal(input, &response))
		input.Free()
		clear(data)
		require.Equal(t, uint64(42), response.Total(nil).Value())
	}
	var response messages.Response
	require.Error(t, codec.Unmarshal(nil, &response))
}

// Test_FlatBuffers_TakeOwnership verifies that taking a builder preserves the
// original backing array while later construction uses a different buffer.
func Test_FlatBuffers_TakeOwnership(t *testing.T) {
	builder := flatbuffers.NewBuilder(64)
	finishProbeResponse(builder, 42)
	data := builder.FinishedBytes()
	snapshot := xgrpc.TakeFlatBuffer[messages.Response](builder)
	require.Nil(t, builder.Bytes)

	codec := encoding.GetCodecV2("flatbuffers")
	encoded, err := codec.Marshal(snapshot)
	require.NoError(t, err)
	require.Same(t, &data[0], &encoded[0].ReadOnlyData()[0])
	encoded.Free()

	finishProbeResponse(builder, 7)
	_ = xgrpc.TakeFlatBuffer[messages.Response](builder)

	encoded, err = codec.Marshal(snapshot)
	require.NoError(t, err)
	require.Equal(t, uint64(42), messages.GetRootAsResponse(encoded[0].ReadOnlyData(), 0).Total(nil).Value())
	encoded.Free()
}

// Test_FlatBuffers_UnmarshalVerifiesOnce verifies one structural check per
// incoming message, including messages represented by multiple fragments.
func Test_FlatBuffers_UnmarshalVerifiesOnce(t *testing.T) {
	codec := encoding.GetCodecV2("flatbuffers")
	snapshot := probeRequest("edge")
	encoded, err := codec.Marshal(snapshot)
	require.NoError(t, err)
	data := encoded.Materialize()
	encoded.Free()

	for range 3 {
		input := mem.BufferSlice{mem.SliceBuffer(data[:2]), mem.SliceBuffer(data[2:])}
		var request countingRequest
		require.NoError(t, codec.Unmarshal(input, &request))
		input.Free()
		require.Equal(t, 1, request.Checks)
	}
}
