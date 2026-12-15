package yanetsnap

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// TokenMetadataKey is the metadata key a gateway reads the authentication
// token from.
const TokenMetadataKey = "x-yanet-authentication"

// DefaultEndpoint is the gateway a capture or a replay targets when the
// command line names none.
const DefaultEndpoint = "grpc://[::1]:8080"

// maxMessageSize bounds one message in both directions.
//
// The gateway itself refuses a message above 256 MiB. The margin above
// that leaves the gateway the only party that refuses a ruleset for its
// size, instead of this client cutting a capture short.
const maxMessageSize = 320 << 20

// Endpoint is a gateway and the credentials to call it.
type Endpoint struct {
	// Target is where gRPC connects: a host and port, or a unix socket.
	Target string
	// TLS dials over TLS; nil dials in plaintext.
	TLS *xgrpc.ClientTLSConfig
	// Token is the value of the authentication metadata, empty for an
	// anonymous caller. A password travels as "basic <base64 of user:password>".
	Token string
	// Timeout bounds every RPC.
	//
	// Zero leaves a call unbounded, as compiling a large ruleset on the
	// gateway needs.
	Timeout time.Duration
	// Dialer opens the transport of the target itself; nil lets gRPC
	// connect over TCP or a unix socket. A gateway served in this process
	// is reached through one.
	Dialer func(context.Context, string) (net.Conn, error)
	// WaitForReady makes a call wait for the gateway to come up instead
	// of failing while it is not serving yet.
	WaitForReady bool
}

// ParseEndpoint splits an endpoint as the command line names it into the
// address gRPC dials and whether the scheme asks for TLS.
//
// A grpc:// address dials in plaintext, grpcs:// over TLS and unix:// a
// socket; a bare host and port dials in plaintext. The certificate
// material comes from its own flags.
func ParseEndpoint(address string) (target string, withTLS bool, err error) {
	scheme, rest, found := strings.Cut(address, "://")
	if !found {
		if address == "" {
			return "", false, fmt.Errorf("endpoint is empty")
		}
		return address, false, nil
	}
	switch scheme {
	case "grpc":
		return rest, false, nil
	case "grpcs":
		return rest, true, nil
	case "unix":
		return "unix://" + rest, false, nil
	}
	return "", false, fmt.Errorf("endpoint %q: unknown scheme %q, use grpc://, grpcs:// or unix://", address, scheme)
}

// BasicToken builds the token of a user name and a password.
func BasicToken(username, password string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	return "basic " + encoded
}

// Dial opens a lazy connection to a gateway.
//
// The connection surfaces an unreachable gateway on the first RPC. Large
// messages travel compressed, as the gateway compresses a response for a
// client that accepts zstd. The timeout of the endpoint bounds every call
// on its own, so a capture of many objects runs as long as its calls take
// together.
func Dial(endpoint Endpoint) (*grpc.ClientConn, error) {
	credentials, err := xgrpc.ClientCredentials(endpoint.TLS)
	if err != nil {
		return nil, fmt.Errorf("endpoint %s: %w", endpoint.Target, err)
	}
	callOptions := []grpc.CallOption{
		grpc.MaxCallRecvMsgSize(maxMessageSize),
		grpc.MaxCallSendMsgSize(maxMessageSize),
		grpc.UseCompressor(xgrpc.ZstdName),
	}
	options := []grpc.DialOption{
		grpc.WithTransportCredentials(credentials),
		grpc.WithChainUnaryInterceptor(
			tokenInterceptor(endpoint.Token),
			timeoutInterceptor(endpoint.Timeout),
		),
	}
	if endpoint.Dialer != nil {
		// A custom dialer receives the target as written, so the target
		// names a scheme that skips name resolution.
		options = append(options, grpc.WithContextDialer(endpoint.Dialer))
	}
	if endpoint.WaitForReady {
		callOptions = append(callOptions, grpc.WaitForReady(true))
	}
	connection, err := grpc.NewClient(
		endpoint.Target,
		append(options, grpc.WithDefaultCallOptions(callOptions...))...,
	)
	if err != nil {
		return nil, fmt.Errorf("endpoint %s: %w", endpoint.Target, err)
	}
	return connection, nil
}

// tokenInterceptor attaches the authentication token to every call.
func tokenInterceptor(token string) grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		request, reply any,
		connection *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		options ...grpc.CallOption,
	) error {
		if token != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, TokenMetadataKey, token)
		}
		return invoker(ctx, method, request, reply, connection, options...)
	}
}

// timeoutInterceptor bounds every call by the timeout on its own; zero
// leaves a call unbounded.
func timeoutInterceptor(timeout time.Duration) grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		request, reply any,
		connection *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		options ...grpc.CallOption,
	) error {
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		return invoker(ctx, method, request, reply, connection, options...)
	}
}

// CallContext starts the context a capture, a replay or a comparison runs
// in and is cancelled when the caller is done. Nothing bounds the run as a
// whole: the timeout of the endpoint bounds every call on its own.
func (m Endpoint) CallContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(parent)
}
