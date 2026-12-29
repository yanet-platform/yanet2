// Package trafgen publishes paced Ethernet frame replay settings.
package trafgen

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
)

const (
	moduleName = "trafgen"
	agentName  = "trafgen-module"
)

type Option = modulebase.Option

// WithLog sets the logger for the trafgen module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the trafgen module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

type TrafgenModule struct {
	*modulebase.Base
}

// NewTrafgenModule uses a separate agent from the traffic generator device.
func NewTrafgenModule(cfg *Config, options ...Option) (*TrafgenModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, agentName, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	trafgenService := NewTrafgenService(NewBackend(base.NativeAgent()))
	base.AddService(trafgenfb.TrafgenService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		trafgenfb.RegisterTrafgenServiceServer(server, trafgenService)
	})

	return &TrafgenModule{Base: base}, nil
}
