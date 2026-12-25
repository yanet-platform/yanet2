package forward

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
)

const moduleType = "forward"

// Option configures the ForwardModule constructor.
type Option = modulebase.Option

// WithLog sets the logger for the forward module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the forward module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

// ForwardModule is a control-plane component of a module that is responsible for
// forwarding traffic between devices.
type ForwardModule struct {
	*modulebase.Base
}

func NewForwardModule(cfg *Config, options ...Option) (*ForwardModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, moduleType, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	forwardService := NewForwardService(NewBackend(base.NativeAgent()))
	metricsService := NewMetricsService(forwardService)
	base.AddService(forwardpb.ForwardService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		forwardpb.RegisterForwardServiceServer(server, forwardService)
	})
	base.AddService(forwardfb.MetricsService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		forwardfb.RegisterMetricsServiceServer(server, metricsService)
	})

	return &ForwardModule{Base: base}, nil
}
