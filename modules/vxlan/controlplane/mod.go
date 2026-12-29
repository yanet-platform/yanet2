// Package vxlan publishes VXLAN encapsulation and termination settings.
package vxlan

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
)

const (
	moduleName = "vxlan"
	agentName  = "vxlan-module"
)

type Option = modulebase.Option

// WithLog sets the logger for the vxlan module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the vxlan module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

type VxlanModule struct {
	*modulebase.Base
}

// NewVxlanModule attaches separately so the legacy VXLAN device can coexist.
func NewVxlanModule(cfg *Config, options ...Option) (*VxlanModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, agentName, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	vxlanService := NewVxlanService(NewBackend(base.NativeAgent()))
	base.AddService(vxlanfb.VxlanService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		vxlanfb.RegisterVxlanServiceServer(server, vxlanService)
	})

	return &VxlanModule{Base: base}, nil
}
