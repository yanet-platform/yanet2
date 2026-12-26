package unrdup

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
)

// Option configures the UnrdupModule constructor.
type Option = modulebase.Option

// WithLog sets the logger for the unrdup module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the unrdup module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

// UnrdupModule is the control-plane component of the unrdup module.
type UnrdupModule struct {
	*modulebase.Base
}

func NewUnrdupModule(cfg *Config, options ...Option) (*UnrdupModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, moduleType, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	unrdupService := NewUnrdupService(NewBackend(base.NativeAgent()))
	base.AddService(unrdupfb.UnrdupService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		unrdupfb.RegisterUnrdupServiceServer(server, unrdupService)
	})

	return &UnrdupModule{Base: base}, nil
}
