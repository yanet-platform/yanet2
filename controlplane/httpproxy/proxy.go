package httpproxy

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/siderolabs/grpc-proxy/proxy"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	commonxgrpc "github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/internal/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Backend returns the gRPC connection a call goes over and the context the
// call runs under, derived from the given one.
type Backend interface {
	GetConnection(ctx context.Context, fullMethodName string) (context.Context, *grpc.ClientConn, error)
}

// BackendRegistry tells the HTTP proxy which services are registered.
//
// A handler asks it before it reads the request body, so a call to an
// unregistered service costs no read, and asks again once the body is read.
type BackendRegistry interface {
	HasBackend(service string) bool
}

// Admission is what an HTTP call is let in with before its body is read.
type Admission struct {
	// Metadata is what the call carries to its backend, in place of any
	// request header.
	Metadata metadata.MD
	// MaxBodySize bounds the body of the call.
	MaxBodySize int64
	// Release ends the admission once the call is done, however it ended.
	Release func()
}

// Admitter lets an HTTP call in before its body is read, or refuses it with
// a status error.
type Admitter func(r *http.Request, fullMethodName string) (Admission, error)

const (
	flatBuffersType       = "application/flatbuffers"
	flatBuffersStreamType = "application/x-flatbuffers-stream"
)

// TransparentWebGRPCProxy forwards FlatBuffers unchanged to the service
// that owns their schema.
type TransparentWebGRPCProxy struct {
	admitter Admitter
	// backend carries every call of a registered service.
	backend  Backend
	registry BackendRegistry
	// trustedOrigins are the origins that get CORS headers.
	trustedOrigins map[string]struct{}
	log            *zap.Logger
}

// Option configures the HTTPHandler constructor.
type Option func(*handlerOptions)

type handlerOptions struct {
	TrustedOrigins []string
	Log            *zap.Logger
}

func newHandlerOptions() *handlerOptions {
	return &handlerOptions{
		Log: zap.NewNop(),
	}
}

// WithTrustedOrigins sets the origins whose browser pages may read the
// handler's responses cross-origin.
//
// A request from any other origin gets no CORS headers, so the browser
// withholds the response from the calling page.
func WithTrustedOrigins(origins []string) Option {
	return func(o *handlerOptions) {
		o.TrustedOrigins = origins
	}
}

// WithLog sets the logger for the HTTP handler.
func WithLog(log *zap.Logger) Option {
	return func(o *handlerOptions) {
		o.Log = log
	}
}

// NewHTTPHandler creates a new HTTPHandler that sends every call of a
// service the registry knows and the admitter lets in to the backend.
func NewHTTPHandler(backend Backend, registry BackendRegistry, admitter Admitter, options ...Option) *TransparentWebGRPCProxy {
	opts := newHandlerOptions()
	for _, o := range options {
		o(opts)
	}

	trustedOrigins := map[string]struct{}{}
	for _, origin := range opts.TrustedOrigins {
		trustedOrigins[origin] = struct{}{}
	}

	return &TransparentWebGRPCProxy{
		admitter:       admitter,
		backend:        backend,
		registry:       registry,
		trustedOrigins: trustedOrigins,
		log:            opts.Log,
	}
}

// ServeHTTP handles HTTP requests.
func (m *TransparentWebGRPCProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The CORS headers depend on the origin, so a cache keeps one response
	// per origin.
	w.Header().Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	if _, ok := m.trustedOrigins[origin]; ok {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		// A trusted page sends its calls with the browser's credentials, so
		// its client certificate reaches a gateway on another origin.
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Methods", "POST")
		// A trusted page may send its token and a compressed body.
		//
		// Authorization is allowed only so that a page which sends it passes
		// the preflight: no call is authenticated by it.
		w.Header().Set(
			"Access-Control-Allow-Headers",
			"Content-Type, Content-Encoding, Authorization, X-Yanet-Authentication",
		)
		// A browser may reuse this answer for up to two hours, the longest
		// Chrome keeps one, where by default it asks again after 5 seconds.
		//
		// A kept answer opens nothing: a page may send a plain POST with no
		// preflight at all, so an untrusted origin is refused by the server.
		w.Header().Set("Access-Control-Max-Age", "7200")
	}

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != http.MethodPost {
		closeUnreadBody(w, r)
		http.Error(w, "Method not allowed. Only POST is supported", http.StatusMethodNotAllowed)
		return
	}

	fullMethodName := r.URL.Path
	fullMethodName = strings.TrimPrefix(fullMethodName, "/api")
	if !strings.HasPrefix(fullMethodName, "/") {
		fullMethodName = "/" + fullMethodName
	}

	service, method, err := xgrpc.ParseFullMethod(fullMethodName)
	if err != nil {
		closeUnreadBody(w, r)
		http.Error(w, fmt.Sprintf("Invalid method name: %v", err), http.StatusBadRequest)
		return
	}

	if !m.registry.HasBackend(service) {
		closeUnreadBody(w, r)
		m.writeRegistryMissError(w, service)
		return
	}

	admission, err := m.admitter(r, fullMethodName)
	if err != nil {
		closeUnreadBody(w, r)
		http.Error(w, status.Convert(err).Message(), grpcCodeToHTTPStatus(status.Code(err)))
		return
	}
	defer admission.Release()

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != flatBuffersType {
		closeUnreadBody(w, r)
		http.Error(w, "Expected application/flatbuffers", http.StatusUnsupportedMediaType)
		return
	}

	// A built-in protobuf handler selects its decoder by request type.
	// Keep such methods off the FlatBuffers HTTP endpoint.
	name := protoreflect.FullName(service + "." + method)
	descriptor, _ := protoregistry.GlobalFiles.FindDescriptorByName(name)
	if _, ok := descriptor.(protoreflect.MethodDescriptor); ok {
		closeUnreadBody(w, r)
		http.Error(w, "Method requires gRPC", http.StatusUnsupportedMediaType)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, admission.MaxBodySize))
	if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
		closeUnreadBody(w, r)
		http.Error(w, fmt.Sprintf("Request body exceeds %d bytes", tooLarge.Limit), http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to read request body: %v", err), http.StatusBadRequest)
		return
	}

	// The service may have left the registry while its request was read.
	if !m.registry.HasBackend(service) {
		m.writeRegistryMissError(w, service)
		return
	}

	ctx := metadata.NewOutgoingContext(r.Context(), admission.Metadata)
	outCtx, conn, err := m.backend.GetConnection(ctx, fullMethodName)
	if err != nil {
		m.writeBackendUnreachableError(w, service, method, err)
		return
	}

	options := []grpc.CallOption{
		grpc.ForceCodecV2(proxy.Codec()),
		grpc.CallContentSubtype(commonxgrpc.FlatBuffersName),
	}
	if r.Header.Get("Accept") == flatBuffersStreamType {
		handleServerStreaming(w, outCtx, conn, fullMethodName, body, options...)
		return
	}

	responseBuffer := proxy.NewFrame(nil)
	err = conn.Invoke(
		outCtx,
		fullMethodName,
		proxy.NewFrame(body),
		responseBuffer,
		options...,
	)
	if err != nil {
		fields := []zap.Field{
			zap.String("service", service),
			zap.String("method", method),
			zap.String("status", status.Code(err).String()),
		}
		// Credential parsing errors may contain fragments of the supplied token.
		if fullMethodName != ynfb.AuthService_IntrospectToken_FullMethodName {
			fields = append(fields, zap.Error(err))
		}
		m.log.Error("failed to proxy gRPC", fields...)
		statusErr, ok := status.FromError(err)
		if ok {
			code := statusErr.Code()
			http.Error(w, statusErr.Message(), grpcCodeToHTTPStatus(code))
		} else {
			http.Error(w, fmt.Sprintf("failed to proxy gRPC: %v", err), http.StatusInternalServerError)
		}
		return
	}

	buffers, err := proxy.Codec().Marshal(responseBuffer)
	if err != nil {
		m.log.Error("failed to marshal response",
			zap.String("service", service),
			zap.String("method", method),
			zap.Error(err),
		)
		http.Error(w, fmt.Sprintf("Failed to marshal response: %v", err), http.StatusInternalServerError)
		return
	}

	defer buffers.Free()
	w.Header().Set("Content-Type", flatBuffersType)
	_ = writePayload(w, buffers)
}

// writeRegistryMissError responds to a registry miss with 503, not 404.
//
// The proxy cannot distinguish a service name that never existed from a
// live module whose control plane is currently unreachable, so reserving
// 404 for a NotFound the backend itself returns is what preserves that
// distinction.
func (m *TransparentWebGRPCProxy) writeRegistryMissError(w http.ResponseWriter, service string) {
	message := fmt.Sprintf(
		"service %s is not registered with the gateway, its control plane may be unavailable",
		service,
	)
	http.Error(w, message, http.StatusServiceUnavailable)
}

// writeBackendUnreachableError responds to a GetConnection failure with 503,
// not 500.
//
// The gateway's backend opens nothing here and never fails, since it dials
// lazily: a down control plane surfaces later, at conn.Invoke, as
// codes.Unavailable, which grpcCodeToHTTPStatus turns into 503 on the unary
// path. 503 keeps any other backend's failure here consistent with that.
func (m *TransparentWebGRPCProxy) writeBackendUnreachableError(w http.ResponseWriter, service, method string, err error) {
	m.log.Error("failed to get connection to backend",
		zap.String("service", service),
		zap.String("method", method),
		zap.Error(err),
	)
	message := fmt.Sprintf("service %s is unreachable: %v", service, err)
	http.Error(w, message, http.StatusServiceUnavailable)
}

// closeUnreadBody makes an HTTP/1 response to a call with a body close its
// connection, so the server answers before reading a body the call ignores.
//
// Otherwise the server first reads the rest of the body. An HTTP/2 stream is
// reset on its own once its handler returns.
func closeUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 && r.ContentLength != 0 {
		w.Header().Set("Connection", "close")
	}
}

// handleServerStreaming sends exactly one request and relays the final
// gRPC status even when it follows successful messages.
func handleServerStreaming(
	w http.ResponseWriter,
	ctx context.Context,
	conn *grpc.ClientConn,
	fullMethodName string,
	body []byte,
	options ...grpc.CallOption,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", flatBuffersStreamType)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, fullMethodName, options...)
	if err == nil {
		err = stream.SendMsg(proxy.NewFrame(body))
		// A peer that closed early reports its status on the receive side.
		if err == nil || err == io.EOF {
			err = stream.CloseSend()
		}
	}
	for err == nil {
		response := proxy.NewFrame(nil)
		err = stream.RecvMsg(response)
		if err == io.EOF {
			err = nil
			break
		}
		if err != nil {
			break
		}
		if err = writeStreamMessage(w, response); err != nil {
			break
		}
		flusher.Flush()
	}

	result := status.Convert(err)
	payload := append([]byte{byte(result.Code())}, result.Message()...)
	_ = writeFrame(w, 1, mem.BufferSlice{mem.SliceBuffer(payload)})
	flusher.Flush()
}

// writeStreamMessage releases pooled buffers before waiting for another response.
func writeStreamMessage(w io.Writer, response any) error {
	buffers, err := proxy.Codec().Marshal(response)
	if err != nil {
		return err
	}
	defer buffers.Free()
	return writeFrame(w, 0, buffers)
}

// writeFrame prefixes each payload with a kind and a big-endian byte count.
// The last frame carries a gRPC status byte and its UTF-8 message.
func writeFrame(w io.Writer, kind byte, data mem.BufferSlice) error {
	header := [5]byte{kind}
	binary.BigEndian.PutUint32(header[1:], uint32(data.Len()))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	return writePayload(w, data)
}

// writePayload sends the fragments without assembling another copy.
func writePayload(w io.Writer, data mem.BufferSlice) error {
	for _, part := range data {
		if _, err := w.Write(part.ReadOnlyData()); err != nil {
			return err
		}
	}
	return nil
}

// grpcCodeToHTTPStatus maps gRPC status codes to HTTP status codes.
func grpcCodeToHTTPStatus(code codes.Code) int {
	switch code {
	case codes.OK:
		return http.StatusOK
	case codes.Canceled:
		return http.StatusRequestTimeout
	case codes.Unknown:
		return http.StatusInternalServerError
	case codes.InvalidArgument:
		return http.StatusBadRequest
	case codes.DeadlineExceeded:
		return http.StatusGatewayTimeout
	case codes.NotFound:
		return http.StatusNotFound
	case codes.AlreadyExists:
		return http.StatusConflict
	case codes.PermissionDenied:
		return http.StatusForbidden
	case codes.ResourceExhausted:
		return http.StatusTooManyRequests
	case codes.FailedPrecondition:
		return http.StatusBadRequest
	case codes.Aborted:
		return http.StatusConflict
	case codes.OutOfRange:
		return http.StatusBadRequest
	case codes.Unimplemented:
		return http.StatusNotImplemented
	case codes.Internal:
		return http.StatusInternalServerError
	case codes.Unavailable:
		return http.StatusServiceUnavailable
	case codes.DataLoss:
		return http.StatusInternalServerError
	case codes.Unauthenticated:
		return http.StatusUnauthorized
	default:
		return http.StatusInternalServerError
	}
}

// gzipResponseWriter wraps http.ResponseWriter to provide gzip compression.
type gzipResponseWriter struct {
	http.ResponseWriter
	Writer io.Writer
}

func (m *gzipResponseWriter) Write(b []byte) (int, error) {
	return m.Writer.Write(b)
}

// Flush makes each completed stream message visible to the client.
func (m *gzipResponseWriter) Flush() {
	if gz, ok := m.Writer.(*gzip.Writer); ok {
		gz.Flush()
	}
	if f, ok := m.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// gzipRequestBody decompresses a request body from its first read on, so a
// handler that refuses a call before reading reads none of its body.
type gzipRequestBody struct {
	compressed io.Reader
	reader     *gzip.Reader
	err        error
}

// Read decompresses the next part of the body, failing as the decompressor
// does on a malformed one.
func (m *gzipRequestBody) Read(p []byte) (int, error) {
	if m.reader == nil && m.err == nil {
		m.reader, m.err = gzip.NewReader(m.compressed)
	}
	if m.err != nil {
		return 0, m.err
	}

	return m.reader.Read(p)
}

// Close closes the decompressor, if a read started one. The server closes
// the compressed body itself.
func (m *gzipRequestBody) Close() error {
	if m.reader == nil {
		return nil
	}

	return m.reader.Close()
}

// GzipMiddleware compresses HTTP responses and decompresses requests.
//
// It handles both request decompression (Content-Encoding: gzip) and
// response compression (Accept-Encoding: gzip). A compressed request body
// is decompressed only once the handler reads it.
//
// Requests without compression are handled normally for backward compatibility.
func GzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			body := &gzipRequestBody{compressed: r.Body}
			defer body.Close()
			r.Body = body
			r.Header.Del("Content-Encoding")
		}

		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			defer gz.Close()
			next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, Writer: gz}, r)
			return
		}

		next.ServeHTTP(w, r)
	})
}
