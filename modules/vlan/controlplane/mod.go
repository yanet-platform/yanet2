// Package vlan publishes outer VLAN tag rewrites for packet processing chains.
package vlan

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
)

const (
	moduleName = "vlan"
	agentName  = "vlan-module"
)

type Option = modulebase.Option

// WithLog sets the logger for the vlan module.
func WithLog(log *zap.Logger) Option {
	return modulebase.WithLog(log)
}

// WithReadyDeadline bounds the vlan module's wait for the dataplane's
// instances when it attaches.
func WithReadyDeadline(deadline time.Time) Option {
	return modulebase.WithReadyDeadline(deadline)
}

type VlanModule struct {
	*modulebase.Base
}

// NewVlanModule attaches separately so the legacy VLAN device can coexist.
func NewVlanModule(cfg *Config, options ...Option) (*VlanModule, error) {
	base, err := modulebase.NewNativeBase(cfg.AttachConfig, agentName, cfg.Endpoint.Unwrap(), options...)
	if err != nil {
		return nil, err
	}

	vlanService := NewVlanService(NewBackend(base.NativeAgent()))
	base.AddService(vlanfb.VlanService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		vlanfb.RegisterVlanServiceServer(server, vlanService)
	})

	return &VlanModule{Base: base}, nil
}
