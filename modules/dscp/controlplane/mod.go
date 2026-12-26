package dscp

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
)

// Option configures the DscpModule constructor.
type Option = modulebase.Option

// WithLog sets the logger for the dscp module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the dscp module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

// DscpModule is a control-plane component of a module that is responsible for
// DSCP marking of packets.
type DscpModule struct {
	*modulebase.Base
}

func NewDSCPModule(cfg *Config, options ...Option) (*DscpModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, moduleType, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	dscpService := NewDscpService(NewBackend(base.NativeAgent()))
	base.AddService(dscpfb.DscpService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		dscpfb.RegisterDscpServiceServer(server, dscpService)
	})

	return &DscpModule{Base: base}, nil
}
