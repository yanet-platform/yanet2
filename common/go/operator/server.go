package operator

import (
	"context"
	"fmt"
	"net"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

type grpcServerOptions struct {
	Log *zap.Logger
}

func newGRPCServerOptions() *grpcServerOptions {
	return &grpcServerOptions{
		Log: zap.NewNop(),
	}
}

type GRPCServerOption func(*grpcServerOptions)

// WithGRPCLog sets the logger used by the gRPC server wrapper.
func WithGRPCLog(log *zap.Logger) GRPCServerOption {
	return func(o *grpcServerOptions) {
		o.Log = log
	}
}

// GRPCServer wraps a grpc.Server with the operator's service set.
type GRPCServer struct {
	server *grpc.Server
	log    *zap.Logger
}

// NewGRPCServer constructs a GRPCServer with the supplied service
// registrars applied to a fresh grpc.Server and returns registered
// service names.
func NewGRPCServer(
	cfg GRPCServerConfig,
	services []ServiceRegistrar,
	options ...GRPCServerOption,
) (*GRPCServer, []string) {
	opts := newGRPCServerOptions()
	for _, o := range options {
		o(opts)
	}

	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(xgrpc.ResponseCompressionUnaryInterceptor(), xgrpc.ValidateUnaryInterceptor()),
		grpc.ChainStreamInterceptor(xgrpc.ResponseCompressionStreamInterceptor(), xgrpc.ValidateStreamInterceptor()),
	)
	serviceNames := make([]string, len(services))
	for idx, register := range services {
		serviceNames[idx] = register(server)
	}

	return &GRPCServer{
		server: server,
		log:    opts.Log,
	}, serviceNames
}

// Run serves until cancellation or a serving failure, then stops the server.
//
// It joins active handlers and serving before returning the original serving error.
func (m *GRPCServer) Run(ctx context.Context, listener net.Listener) error {
	serveDone := make(chan struct{})
	var serveErr error
	go func() {
		defer close(serveDone)
		m.log.Info("exposing gRPC server",
			zap.Stringer("addr", listener.Addr()),
		)
		serveErr = m.server.Serve(listener)
	}()

	select {
	case <-ctx.Done():
	case <-serveDone:
	}

	m.log.Info("stopping gRPC server", zap.Stringer("addr", listener.Addr()))
	defer m.log.Info("stopped gRPC server", zap.Stringer("addr", listener.Addr()))

	xgrpc.StopGracefully(m.server, xgrpc.GracefulStopTimeout, func() {
		m.log.Warn("graceful stop timed out, forcing shutdown",
			zap.Duration("grace_period", xgrpc.GracefulStopTimeout),
		)
	},
	)
	<-serveDone
	if serveErr != nil {
		return fmt.Errorf("failed to serve gRPC: %w", serveErr)
	}
	return nil
}
