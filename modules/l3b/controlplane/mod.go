// Package l3b implements the l3b control plane.
package l3b

import (
	"time"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// Option configures the module's attachment.
type Option = modulebase.Option

// WithLog sets the module logger.
func WithLog(log *zap.Logger) Option { return modulebase.WithLog(log) }

// WithReadyDeadline bounds the wait for dataplane readiness.
func WithReadyDeadline(deadline time.Time) Option { return modulebase.WithReadyDeadline(deadline) }

// L3BModule hosts the service on a native agent.
type L3BModule struct{ *modulebase.Base }

func NewL3BModule(cfg *Config, options ...Option) (*L3BModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, "l3b", cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}
	service := NewL3BService(NewBackend(base.NativeAgent()))
	base.AddService(l3bpb.L3BService_ServiceDesc.ServiceName, func(server *grpc.Server) { l3bpb.RegisterL3BServiceServer(server, service) })
	return &L3BModule{Base: base}, nil
}
