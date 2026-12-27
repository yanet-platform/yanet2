package route_mpls

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
)

const (
	moduleType = "route-mpls"
	agentName  = moduleType
)

// Option configures the RouteMPLSModule constructor.
type Option = modulebase.Option

// WithLog sets the logger for the route-mpls module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the route-mpls module's wait for the
// dataplane's instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

// RouteMPLSModule is the controlplane part of the route-mpls module that owns
// shared memory and exposes the routemplsfb.RouteMPLSService gRPC surface.
type RouteMPLSModule struct {
	*modulebase.Base
}

// NewRouteMPLSModule creates a new RouteMPLSModule.
func NewRouteMPLSModule(cfg *Config, options ...Option) (*RouteMPLSModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, agentName, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	service := NewRouteMPLSService(NewBackend(base.NativeAgent()), WithRouteMPLSServiceLog(base.Log()))
	base.AddService(routemplsfb.RouteMPLSService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		routemplsfb.RegisterRouteMPLSServiceServer(server, service)
	})

	return &RouteMPLSModule{Base: base}, nil
}
