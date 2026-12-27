package httpproxy_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/httpproxy"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
)

// emptyRegistry is a BackendRegistry that knows no service, simulating a
// service that is missing from the gateway's registry.
type emptyRegistry struct{}

func (m emptyRegistry) HasBackend(_ string) bool {
	return false
}

// everyServiceRegistry is a BackendRegistry that knows every service,
// simulating a service registered with the gateway.
type everyServiceRegistry struct{}

func (m everyServiceRegistry) HasBackend(_ string) bool {
	return true
}

// admitAll is an Admitter that lets every call in with no metadata and no
// bound on its body.
func admitAll(_ *http.Request, _ string) (httpproxy.Admission, error) {
	return httpproxy.Admission{MaxBodySize: math.MaxInt64, Release: func() {}}, nil
}

// probeRequest selects the response framing of the requested probe method.
func probeRequest(method string, body io.Reader) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/api"+method, body)
	request.Header.Set("Content-Type", "application/flatbuffers")
	if method == messages.Probe_Watch_FullMethodName {
		request.Header.Set("Accept", "application/x-flatbuffers-stream")
	}
	return request
}

// explodingBody is an io.Reader that fails the test if it is ever read.
//
// It stands in for the body of a call the handler must answer before
// reading it.
type explodingBody struct {
	t *testing.T
}

func (m explodingBody) Read(_ []byte) (int, error) {
	m.t.Fatal("request body was read for a call that had to be answered first")
	return 0, nil
}

// Test_ServeHTTP_UnknownService verifies that a registry miss returns 503
// before reading the body of a unary or streaming call.
func Test_ServeHTTP_UnknownService(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		method string
	}{
		{name: "unary", method: messages.Probe_Lookup_FullMethodName},
		{name: "streaming", method: messages.Probe_Watch_FullMethodName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler := httpproxy.NewHTTPHandler(nil, emptyRegistry{}, admitAll)
			request := probeRequest(tc.method, explodingBody{t: t})
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
		})
	}
}

// unreachableBackend is a Backend whose GetConnection always fails,
// simulating a registered service whose upstream connection cannot be
// established.
type unreachableBackend struct {
	err error
	// called records whether GetConnection was actually invoked, so the
	// test can distinguish this branch from the registry-miss branch,
	// which also answers 503 without ever calling GetConnection.
	called *bool
}

func (m unreachableBackend) GetConnection(_ context.Context, _ string) (context.Context, *grpc.ClientConn, error) {
	*m.called = true
	return nil, nil, m.err
}

// Test_ServeHTTP_BackendUnreachable verifies that a failed connection
// to a registered service returns 503 for both response formats.
func Test_ServeHTTP_BackendUnreachable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		method string
	}{
		{name: "unary", method: messages.Probe_Lookup_FullMethodName},
		{name: "streaming", method: messages.Probe_Watch_FullMethodName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			called := false
			backend := unreachableBackend{err: errors.New("connection refused"), called: &called}
			handler := httpproxy.NewHTTPHandler(backend, everyServiceRegistry{}, admitAll)
			request := probeRequest(tc.method, bytes.NewReader(binaryRequest("edge")))
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
			require.True(t, called, "GetConnection was never invoked")
		})
	}
}

// binaryRecorder reports the request name length and can fail after a reply.
type binaryRecorder struct {
	messages.ProbeServer
	calls chan metadata.MD
}

func (m binaryRecorder) Lookup(ctx context.Context, request *messages.Request) (*xgrpc.FlatBuffer[messages.Response], error) {
	incoming, _ := metadata.FromIncomingContext(ctx)
	m.calls <- incoming
	builder := flatbuffers.NewBuilder(64)
	messages.TotalStart(builder)
	messages.TotalAddValue(builder, uint64(len(request.Root(nil).Name())))
	total := messages.TotalEnd(builder)
	messages.ResponseStart(builder)
	messages.ResponseAddTotal(builder, total)
	messages.FinishResponseBuffer(builder, messages.ResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[messages.Response](builder), nil
}

func (m binaryRecorder) Watch(
	request *messages.Request,
	stream grpc.ServerStreamingServer[xgrpc.FlatBuffer[messages.Response]],
) error {
	response, err := m.Lookup(stream.Context(), request)
	if err != nil {
		return err
	}
	if err := stream.Send(response); err != nil {
		return err
	}
	if string(request.Root(nil).Name()) == "error" {
		return status.Error(codes.NotFound, "missing")
	}
	return nil
}

// newRecordingProxy publishes the metadata of each proxied call on the
// returned channel.
func newRecordingProxy(t *testing.T) (string, chan metadata.MD) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	calls := make(chan metadata.MD, 1)
	grpcServer := grpc.NewServer()
	messages.RegisterProbeServer(grpcServer, binaryRecorder{calls: calls})
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	admit := func(_ *http.Request, _ string) (httpproxy.Admission, error) {
		return httpproxy.Admission{
			Metadata:    metadata.Pairs("x-test-admission", "admitted"),
			MaxBodySize: math.MaxInt64,
			Release:     func() {},
		}, nil
	}
	server := httptest.NewServer(httpproxy.NewHTTPHandler(passthroughBackend{conn: conn}, everyServiceRegistry{}, admit))
	t.Cleanup(server.Close)

	return server.URL, calls
}

// Test_TransparentWebGRPCProxy_RefusedCallReadsNoBody verifies that a call
// its admitter refuses gets the refusal's status before any body is read.
//
// It holds for compressed bodies and on both request paths.
func Test_TransparentWebGRPCProxy_RefusedCallReadsNoBody(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		method   string
		encoding string
		code     codes.Code
		status   int
	}{
		{
			name:   "unary call of an unauthenticated caller",
			method: messages.Probe_Lookup_FullMethodName,
			code:   codes.Unauthenticated,
			status: http.StatusUnauthorized,
		},
		{
			name:   "streaming call of a caller without permission",
			method: messages.Probe_Watch_FullMethodName,
			code:   codes.PermissionDenied,
			status: http.StatusForbidden,
		},
		{
			name:     "compressed call of a caller without permission",
			method:   messages.Probe_Lookup_FullMethodName,
			encoding: "gzip",
			code:     codes.PermissionDenied,
			status:   http.StatusForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			refuse := func(_ *http.Request, _ string) (httpproxy.Admission, error) {
				return httpproxy.Admission{}, status.Error(tc.code, "refused")
			}
			handler := httpproxy.GzipMiddleware(httpproxy.NewHTTPHandler(nil, everyServiceRegistry{}, refuse))

			request := probeRequest(tc.method, explodingBody{t: t})
			if tc.encoding != "" {
				request.Header.Set("Content-Encoding", tc.encoding)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			require.Equal(t, tc.status, recorder.Code)
		})
	}
}

// Test_TransparentWebGRPCProxy_BoundsBodyByAdmission verifies that a body
// past its admission's bound gets 413 without reaching the backend.
//
// The bound counts decompressed bytes, and a body at the bound reaches the
// backend.
func Test_TransparentWebGRPCProxy_BoundsBodyByAdmission(t *testing.T) {
	t.Parallel()

	payload := binaryRequest(strings.Repeat("a", 1024))
	bound := len(payload)
	oversized := append(payload, 0)
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err := writer.Write(oversized)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.Less(t, compressed.Len(), bound, "the compressed body alone must stay within the bound")

	for _, tc := range []struct {
		name     string
		method   string
		body     []byte
		encoding string
		status   int
		reached  bool
	}{
		{
			name:    "unary call with a body at the bound",
			method:  messages.Probe_Lookup_FullMethodName,
			body:    payload,
			status:  http.StatusServiceUnavailable,
			reached: true,
		},
		{
			name:   "unary call with a body past the bound",
			method: messages.Probe_Lookup_FullMethodName,
			body:   oversized,
			status: http.StatusRequestEntityTooLarge,
		},
		{
			name:     "unary call with a gzip body past the bound once decompressed",
			method:   messages.Probe_Lookup_FullMethodName,
			body:     compressed.Bytes(),
			encoding: "gzip",
			status:   http.StatusRequestEntityTooLarge,
		},
		{
			name:   "server-streaming call with a body past the bound",
			method: messages.Probe_Watch_FullMethodName,
			body:   oversized,
			status: http.StatusRequestEntityTooLarge,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reached := false
			backend := unreachableBackend{err: errors.New("connection refused"), called: &reached}
			admit := func(_ *http.Request, _ string) (httpproxy.Admission, error) {
				return httpproxy.Admission{MaxBodySize: int64(bound), Release: func() {}}, nil
			}
			handler := httpproxy.GzipMiddleware(httpproxy.NewHTTPHandler(backend, everyServiceRegistry{}, admit))

			request := probeRequest(tc.method, bytes.NewReader(tc.body))
			if tc.encoding != "" {
				request.Header.Set("Content-Encoding", tc.encoding)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			require.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			require.Equal(t, tc.reached, reached, "whether the call reached its backend")
		})
	}
}

// Test_TransparentWebGRPCProxy_ReleasesAdmission verifies that an admission
// is released exactly once when its call is done.
//
// It holds whether the call reached its backend or ended before.
func Test_TransparentWebGRPCProxy_ReleasesAdmission(t *testing.T) {
	t.Parallel()

	payload := binaryRequest("edge")
	for _, tc := range []struct {
		name    string
		limit   int
		reached bool
	}{
		{name: "call that reached its backend", limit: len(payload), reached: true},
		{name: "call refused for its size", limit: len(payload) - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			released := 0
			admit := func(_ *http.Request, _ string) (httpproxy.Admission, error) {
				return httpproxy.Admission{MaxBodySize: int64(tc.limit), Release: func() { released++ }}, nil
			}
			called := false
			backend := unreachableBackend{err: errors.New("connection refused"), called: &called}
			handler := httpproxy.NewHTTPHandler(backend, everyServiceRegistry{}, admit)
			request := probeRequest(messages.Probe_Lookup_FullMethodName, bytes.NewReader(payload))
			handler.ServeHTTP(httptest.NewRecorder(), request)

			require.Equal(t, tc.reached, called)
			require.Equal(t, 1, released)
		})
	}
}

// Test_TransparentWebGRPCProxy_AllowsCredentialsOnlyForTrustedOrigin
// verifies that only a trusted origin may send its calls with the browser's
// credentials.
func Test_TransparentWebGRPCProxy_AllowsCredentialsOnlyForTrustedOrigin(t *testing.T) {
	t.Parallel()

	handler := httpproxy.NewHTTPHandler(nil, emptyRegistry{}, admitAll, httpproxy.WithTrustedOrigins([]string{"https://ui.example"}))
	for _, tc := range []struct {
		name        string
		origin      string
		credentials string
	}{
		{name: "trusted origin", origin: "https://ui.example", credentials: "true"},
		{name: "untrusted origin", origin: "https://evil.example", credentials: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			request := httptest.NewRequest(http.MethodOptions, "/api/some.Service/Method", nil)
			request.Header.Set("Origin", tc.origin)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, tc.credentials, recorder.Header().Get("Access-Control-Allow-Credentials"))
		})
	}
}

// Test_TransparentWebGRPCProxy_PreflightAllowsRequestHeaders verifies that a
// trusted origin's preflight lets its page send each header a call may carry.
func Test_TransparentWebGRPCProxy_PreflightAllowsRequestHeaders(t *testing.T) {
	t.Parallel()

	handler := httpproxy.NewHTTPHandler(nil, emptyRegistry{}, admitAll, httpproxy.WithTrustedOrigins([]string{"https://ui.example"}))
	request := httptest.NewRequest(http.MethodOptions, "/api/some.Service/Method", nil)
	request.Header.Set("Origin", "https://ui.example")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	var allowed []string
	for header := range strings.SplitSeq(recorder.Header().Get("Access-Control-Allow-Headers"), ",") {
		allowed = append(allowed, http.CanonicalHeaderKey(strings.TrimSpace(header)))
	}
	for _, tc := range []struct {
		name   string
		header string
	}{
		{name: "binary body", header: "Content-Type"},
		{name: "gzip body", header: "Content-Encoding"},
		{name: "gateway token", header: auth.TokenMetadataKey},
		{name: "authorization header", header: "Authorization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Contains(t, allowed, http.CanonicalHeaderKey(tc.header))
		})
	}
}

// binaryRequest builds a complete request with a single named root.
func binaryRequest(name string) []byte {
	builder := flatbuffers.NewBuilder(64)
	label := builder.CreateString(name)
	messages.NodeStart(builder)
	messages.NodeAddName(builder, label)
	root := messages.NodeEnd(builder)
	messages.RequestStart(builder)
	messages.RequestAddRoot(builder, root)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	return builder.FinishedBytes()
}

// Test_TransparentWebGRPCProxy_FlatBuffers verifies that binary calls use
// their own subtype and carry only admitted metadata, including in streams.
func Test_TransparentWebGRPCProxy_FlatBuffers(t *testing.T) {
	t.Parallel()
	endpoint, calls := newRecordingProxy(t)
	client := http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		name     string
		method   string
		accept   string
		label    string
		terminal []byte
	}{
		{
			name:   "unary",
			method: messages.Probe_Lookup_FullMethodName,
			accept: "application/flatbuffers",
			label:  "edge",
		},
		{
			name:     "success after a reply",
			method:   messages.Probe_Watch_FullMethodName,
			accept:   "application/x-flatbuffers-stream",
			label:    "watch",
			terminal: []byte{1, 0, 0, 0, 1, 0},
		},
		{
			name:     "error after a reply",
			method:   messages.Probe_Watch_FullMethodName,
			accept:   "application/x-flatbuffers-stream",
			label:    "error",
			terminal: append([]byte{1, 0, 0, 0, 8, 5}, "missing"...),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := http.NewRequestWithContext(
				t.Context(), http.MethodPost, endpoint+"/api"+tc.method, bytes.NewReader(binaryRequest(tc.label)),
			)
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/flatbuffers")
			request.Header.Set("Accept", tc.accept)
			request.Header.Set("X-Yanet-Authentication", "basic dXNlcjpwYXNz")
			request.Header.Set("Cookie", "name=Иван")
			request.Header.Set("x-test-injected", "ignored")
			response, err := client.Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			data, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode, string(data))
			require.Equal(t, tc.accept, response.Header.Get("Content-Type"))
			require.NotEmpty(t, calls)
			incoming := <-calls
			require.Equal(t, []string{"application/grpc+flatbuffers"}, incoming.Get("content-type"))
			require.Equal(t, []string{"admitted"}, incoming.Get("x-test-admission"))
			require.Empty(t, incoming.Get(auth.TokenMetadataKey))
			require.Empty(t, incoming.Get("cookie"))
			require.Empty(t, incoming.Get("x-test-injected"))
			if tc.terminal != nil {
				require.GreaterOrEqual(t, len(data), 5)
				require.Zero(t, data[0])
				end := 5 + int(binary.BigEndian.Uint32(data[1:5]))
				require.GreaterOrEqual(t, len(data), end)
				require.Equal(t, tc.terminal, data[end:])
				data = data[5:end]
			}
			var result messages.Response
			require.True(t, result.InitFlatBuffer(data))
			require.Equal(t, uint64(len(tc.label)), result.Total(nil).Value())
		})
	}
}

// Test_TransparentWebGRPCProxy_UnsupportedMediaType verifies that unsupported
// media types and known protobuf methods are rejected before the body is read.
func Test_TransparentWebGRPCProxy_UnsupportedMediaType(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name        string
		method      string
		contentType string
	}{
		{name: "JSON for a FlatBuffers method", method: messages.Probe_Lookup_FullMethodName, contentType: "application/json"},
		{name: "JSON for a protobuf method", method: healthpb.Health_Check_FullMethodName, contentType: "application/json"},
		{name: "missing content type", method: messages.Probe_Lookup_FullMethodName},
		{name: "invalid media type", method: messages.Probe_Lookup_FullMethodName, contentType: "application/flatbuffers; ="},
		{name: "protobuf method", method: healthpb.Health_Check_FullMethodName, contentType: "application/flatbuffers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler := httpproxy.NewHTTPHandler(nil, everyServiceRegistry{}, admitAll)
			request := httptest.NewRequest(http.MethodPost, "/api"+tc.method, explodingBody{t: t})
			request.Header.Set("Content-Type", tc.contentType)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			require.Equal(t, http.StatusUnsupportedMediaType, recorder.Code)
		})
	}
}
