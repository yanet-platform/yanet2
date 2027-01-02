package fwstate

import (
	"fmt"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
)

type moduleHandle struct {
	module *layout.CpModule
}

// Free frees the config once no generation holds it.
//
// A refused free reports the config as still referenced and leaves the
// handle usable for a retry. Repeated calls after a success do nothing.
func (m *moduleHandle) Free() error {
	if m.module == nil {
		return nil
	}
	if err := fwstateshm.FreeModule(m.module); err != nil {
		return fmt.Errorf("failed to free fwstate config: %w", err)
	}
	m.module = nil
	return nil
}

// CounterView is a counter read back from one position at which a fwstate
// config is installed.
type CounterView struct {
	Position zone.ModulePosition
	Counter  zone.Counter
}

// backend is the real Backend implementation backed by shared memory,
// which it builds and publishes without cgo.
type backend struct {
	kind    string
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

// NewBackend creates a backend that operates on real shared memory
// through the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		kind:    moduleType,
		agent:   owner,
		options: options,
	}
}

// syncSettings converts a complete, validated snapshot to native settings.
func syncSettings(config *fwstatefb.SyncConfig) fwstateshm.SyncConfig {
	settings := fwstateshm.SyncConfig{
		Endpoints:           make([]fwstateshm.SyncEndpoint, config.EndpointsLength()),
		Listeners:           make([]fwstateshm.SyncListenEndpoint, config.ListenersLength()),
		TcpSynAck:           *config.TcpSynAck(),
		TcpSyn:              *config.TcpSyn(),
		TcpFin:              *config.TcpFin(),
		Tcp:                 *config.Tcp(),
		Udp:                 *config.Udp(),
		Default:             *config.Default(),
		SyncSuppressTimeout: *config.SyncSuppressTimeout(),
		SyncMTU:             uint16(*config.SyncMtu()),
	}
	var endpoint fwstatefb.SyncEndpoint
	var address commonfb.IPv6Address
	for idx := range settings.Endpoints {
		config.Endpoints(&endpoint, idx)
		settings.Endpoints[idx] = fwstateshm.SyncEndpoint{
			SrcAddr: endpoint.SrcAddr(&address).ToAddr().As16(),
			DstAddr: endpoint.DstAddr(&address).ToAddr().As16(),
			Port:    uint16(endpoint.Port()),
		}
		if config.EndpointTargetsLength() != 0 {
			var target fwstatefb.SyncTarget
			config.EndpointTargets(&target, idx)
			settings.Endpoints[idx].Device = string(target.Device())
			settings.Endpoints[idx].Mode = fwstateshm.SyncMode(target.Mode())
		}
	}
	var listener fwstatefb.SyncListenEndpoint
	for idx := range settings.Listeners {
		config.Listeners(&listener, idx)
		settings.Listeners[idx] = fwstateshm.SyncListenEndpoint{
			DstAddr: listener.DstAddr(&address).ToAddr().As16(),
			Port:    uint16(listener.Port()),
		}
	}
	return settings
}

func (m *backend) Update(name string, config *fwstatefb.ShowConfigResponse) (crud.Handle, error) {
	settings := syncSettings(config.SyncConfig(nil))
	build := fwstateshm.NewModule
	if m.kind == fwstateshm.ReceiverType {
		build = fwstateshm.NewReceiver
	}
	module, err := build(m.agent, name, &settings, string(config.MapNameV4()), string(config.MapNameV6()))
	if err != nil {
		return nil, fmt.Errorf("failed to build fwstate config: %w", err)
	}
	handle := &moduleHandle{module: module}
	err = cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{module}, m.options...)
	if err != nil {
		err = fmt.Errorf("failed to publish fwstate config: %w", err)
		if freeErr := handle.Free(); freeErr != nil {
			return nil, fmt.Errorf("%w; also failed to free the abandoned config: %w", err, freeErr)
		}
		return nil, err
	}
	return handle, nil
}

func (m *backend) Delete(name string) error {
	if err := cpconfig.DeleteModule(m.agent.Instance, m.kind, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete fwstate config %q: %w", name, err)
	}
	return nil
}

func (m *backend) ModuleCounters(names []string) ([]CounterView, error) {
	return zone.ReadCurrent(m.agent.Instance.Pin, func(generation *zone.Generation) ([]CounterView, error) {
		var views []CounterView
		for _, kind := range []string{moduleType, fwstateshm.ReceiverType} {
			for position := range generation.ModulePositions(kind) {
				counters, err := generation.ModuleCounters(position, names)
				if err != nil {
					return nil, err
				}
				for _, counter := range counters {
					views = append(views, CounterView{Position: position, Counter: counter})
				}
			}
		}
		return views, nil
	})
}

// Receiver shares the agent and delivery options with the local writer.
func (m *backend) Receiver() Backend {
	return &backend{kind: fwstateshm.ReceiverType, agent: m.agent, options: m.options}
}
