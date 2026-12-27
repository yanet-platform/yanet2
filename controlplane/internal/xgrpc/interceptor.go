package xgrpc

import (
	"context"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/internal/auth/core"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// AccessLogInterceptor logs sanitized requests and unary RPC completion.
//
// Completion records identity, duration, handler status, and how the call
// arrived: transport (tls, plain or memory), peer address and user agent.
// Credential introspection failures omit parser details that may contain
// token fragments.
func AccessLogInterceptor(log *zap.Logger) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		now := time.Now()

		if entry := log.Check(zap.DebugLevel, "started gRPC execution"); entry != nil {
			method := zap.String("method", info.FullMethod)
			if message, ok := req.(zapcore.ObjectMarshaler); ok {
				entry.Write(method, zap.Object("request", message))
			} else {
				entry.Write(method)
			}
		}

		resp, err := handler(ctx, req)
		logCompletion(log, ctx, info.FullMethod, now, err)

		return resp, err
	}
}

// StreamAccessLogInterceptor logs streaming RPC completion without inspecting
// message contents or changing the handler outcome.
//
// Completion carries the same identity, transport, peer and user agent
// fields as the unary access log.
func StreamAccessLogInterceptor(log *zap.Logger) grpc.StreamServerInterceptor {
	return func(
		server any,
		stream grpc.ServerStream,
		info *grpc.StreamServerInfo,
		handler grpc.StreamHandler,
	) error {
		now := time.Now()
		err := handler(server, stream)
		logCompletion(log, stream.Context(), info.FullMethod, now, err)
		return err
	}
}

func logCompletion(
	log *zap.Logger,
	ctx context.Context,
	method string,
	started time.Time,
	err error,
) {
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}

	fields := []zap.Field{
		zap.String("method", method),
		zap.String("status", st.Code().String()),
		zap.Duration("duration", time.Since(started)),
	}
	if principal := core.FromContext(ctx); principal != nil {
		fields = append(fields,
			zap.String("user", principal.User),
			zap.String("auth_method", principal.AuthMethod),
			zap.Bool("is_anonymous", principal.IsAnonymous),
		)
	}
	fields = append(fields, connectionFields(ctx)...)

	if err != nil {
		// Credential parsing errors may contain fragments of the supplied token.
		if method != ynfb.AuthService_IntrospectToken_FullMethodName {
			fields = append(fields, zap.Error(err))
		}
		log.Error("failed to execute gRPC", fields...)
	} else {
		log.Info("completed gRPC execution", fields...)
	}
}

// connectionFields describes how a call arrived, as received from the peer.
//
// A call over an in-process memory listener, a bufconn one in the gateway,
// is reported as memory, never plain, so plain entries are exactly the calls
// served on a plaintext gRPC listener. HTTP requests reach every service
// through such a listener and are logged as memory.
func connectionFields(ctx context.Context) []zap.Field {
	transport, address := "plain", ""
	if info, ok := peer.FromContext(ctx); ok && info.Addr != nil {
		address = info.Addr.String()
		switch {
		case isTLS(info.AuthInfo):
			transport = "tls"
		case info.Addr.Network() == "bufconn":
			transport = "memory"
		}
	}

	userAgent := ""
	if values := metadata.ValueFromIncomingContext(ctx, "user-agent"); len(values) > 0 {
		userAgent = values[0]
	}

	return []zap.Field{
		zap.String("transport", transport),
		zap.String("peer", address),
		zap.String("user_agent", userAgent),
	}
}

// isTLS reports whether the peer's authentication came from a TLS handshake.
func isTLS(authInfo credentials.AuthInfo) bool {
	_, ok := authInfo.(credentials.TLSInfo)
	return ok
}
