package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/c2h5oh/datasize"
	"github.com/siderolabs/grpc-proxy/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	protoencoding "google.golang.org/grpc/encoding/proto"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth"
	"github.com/yanet-platform/yanet2/controlplane/internal/auth/core"
)

// memoryListenerBufferSize is the per-connection buffer of an in-memory
// listener.
//
// It bounds only how much a writer may run ahead of the reader, not the
// message size: a config larger than the buffer streams through it in
// pieces.
const memoryListenerBufferSize = 1 << 20

// backend is a live proxying connection to a registered upstream: the gRPC
// connection plus the endpoint the registry tracks it by.
type backend struct {
	AcceptOwner func(string) bool
	endpoint    string
	conn        *grpc.ClientConn
	closeOnce   sync.Once
	closeErr    error
}

// forwardContentSubtype selects the wire format for a single proxied RPC.
//
// The proxy opens a stream even for unary calls. gRPC ignores the content
// type in outgoing metadata and otherwise uses the proxy codec's name.
func forwardContentSubtype(
	ctx context.Context,
	description *grpc.StreamDesc,
	connection *grpc.ClientConn,
	method string,
	streamer grpc.Streamer,
	options ...grpc.CallOption,
) (grpc.ClientStream, error) {
	values := metadata.ValueFromIncomingContext(ctx, "content-type")
	if len(values) == 1 && values[0] == "application/grpc+"+xgrpc.FlatBuffersName {
		options = append(slices.Clip(options), grpc.CallContentSubtype(xgrpc.FlatBuffersName))
	}
	return streamer(ctx, description, connection, method, options...)
}

// newBackend creates a proxying connection over a transport the caller
// supplies, labeled with the address the registry tracks it by.
func newBackend(
	endpoint string,
	dial func(context.Context) (net.Conn, error),
	creds credentials.TransportCredentials,
) (*backend, error) {
	conn, err := grpc.NewClient(
		"passthrough:target",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return dial(ctx)
		}),
		grpc.WithDefaultCallOptions(
			grpc.ForceCodecV2(proxy.Codec()),
			grpc.CallContentSubtype(protoencoding.Name),
			grpc.UseCompressor(xgrpc.ZstdName),
			grpc.MaxCallRecvMsgSize(int(256*datasize.MB)),
			grpc.MaxCallSendMsgSize(int(256*datasize.MB)),
		),
		grpc.WithStreamInterceptor(forwardContentSubtype),
		grpc.WithTransportCredentials(creds),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC client to backend: %w", err)
	}

	return &backend{endpoint: endpoint, conn: conn}, nil
}

// dialBackend creates a backend that proxies to endpoint over TCP, or over a
// Unix socket when endpoint is a path.
func dialBackend(endpoint string, creds credentials.TransportCredentials) (*backend, error) {
	return newBackend(endpoint, func(ctx context.Context) (net.Conn, error) {
		dialer := net.Dialer{}
		if strings.HasPrefix(endpoint, "/") {
			return dialer.DialContext(ctx, "unix", endpoint)
		}
		return dialer.DialContext(ctx, "tcp", endpoint)
	}, creds)
}

// newMemoryListener creates a listener reachable only from inside the
// process, through the backend that dials it.
func newMemoryListener() *bufconn.Listener {
	return bufconn.Listen(memoryListenerBufferSize)
}

// serve runs a gRPC server on a listener, treating a stop that landed
// before serving began as the clean shutdown it is.
//
// A stop during serving ends the call without an error, but a stop that wins
// the race against the goroutine entering it is reported as one, and the two
// are the same outcome for the caller.
func serve(server *grpc.Server, listener net.Listener) error {
	if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

// dialMemoryBackend creates a backend that proxies into an in-memory
// listener without a network hop.
//
// The transport credentials must match what the server behind the listener
// expects. The address is only the label the registry tracks the backend
// by: where the proxied services are reachable from outside, which is the
// gateway's own address.
func dialMemoryBackend(
	endpoint string,
	listener *bufconn.Listener,
	creds credentials.TransportCredentials,
) (*backend, error) {
	return newBackend(endpoint, listener.DialContext, creds)
}

// String returns the endpoint for logging.
func (m *backend) String() string {
	return m.Endpoint()
}

// Endpoint returns the endpoint address this backend connects to.
func (m *backend) Endpoint() string {
	return m.endpoint
}

// GetConnection returns the underlying gRPC connection, forwarding the
// incoming metadata but for the caller's token and admission.
//
// The gateway has authenticated the call by then: a backend registered under
// the service's name would otherwise collect the token of every caller, and
// an admission means something to the gateway alone. A caller without
// incoming metadata, such as the HTTP surface, keeps the outgoing metadata it
// attached itself, the admission the loopback server lets its call in by.
func (m *backend) GetConnection(ctx context.Context, _ string) (context.Context, *grpc.ClientConn, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		md, _ = metadata.FromOutgoingContext(ctx)
	}

	outgoing := md.Copy()
	const key = "x-yanet-authenticated-owner"
	delete(outgoing, key)
	if principal := core.FromContext(ctx); m.AcceptOwner != nil && principal != nil && !principal.IsAnonymous && m.AcceptOwner(principal.User) {
		outgoing.Set(key, principal.User)
	}
	if ok {
		delete(outgoing, auth.TokenMetadataKey)
		delete(outgoing, auth.AdmissionMetadataKey)
	}

	return metadata.NewOutgoingContext(ctx, outgoing), m.conn, nil
}

// AppendInfo passes the response bytes through unchanged.
func (m *backend) AppendInfo(_ bool, resp []byte) ([]byte, error) {
	return resp, nil
}

// BuildError satisfies proxy.Backend. The gateway never synthesises error
// frames.
func (m *backend) BuildError(bool, error) ([]byte, error) {
	return nil, nil
}

// Close closes the underlying connection.
//
// It is idempotent: the loopback backend is shared across several registry
// entries, so the shutdown sweep may close it more than once.
func (m *backend) Close() error {
	m.closeOnce.Do(func() {
		m.closeErr = m.conn.Close()
	})

	return m.closeErr
}
