package nat64s

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/modules/nat64s/bindings/go/cnat64s"
)

var _ crud.Handle = (*cnat64s.ModuleConfig)(nil)

// Backend abstracts shared-memory operations.
type Backend interface {
	// Update builds a module config from the decoded one and publishes
	// it to the dataplane.
	Update(name string, config *NAT64sConfig) (crud.Handle, error)
	// Delete removes a module config.
	Delete(name string) error
}

type backend struct {
	agent *ffi.Agent
	maps  *MapRegistry
}

// NewBackend creates a Backend that operates on real shared memory.
func NewBackend(agent *ffi.Agent, maps *MapRegistry) Backend {
	return &backend{
		agent: agent,
		maps:  maps,
	}
}

func (m *backend) Update(name string, config *NAT64sConfig) (crud.Handle, error) {
	// Hold an in-flight reservation while this update builds and publishes.
	//
	// The reservation is dropped whether the publish succeeds or fails:
	// once published, the published configuration in shared memory is the
	// sole authority on who links what. The map itself is not created here;
	// one the dataplane does not hold fails the publish as a failed
	// precondition.
	if config.MapName != "" {
		if err := m.maps.Acquire(name, config.MapName); err != nil {
			return nil, fmt.Errorf("failed to reserve the session map: %w", err)
		}
		defer m.maps.Release(name, config.MapName)
	}

	return m.publish(name, config)
}

// publish builds a module config from the decoded one and publishes it to
// the dataplane, through the module's own publication: the one that
// refuses a second config on the session map.
func (m *backend) publish(name string, config *NAT64sConfig) (crud.Handle, error) {
	module, err := cnat64s.NewModuleConfig(m.agent, name)
	if err != nil {
		return nil, fmt.Errorf("failed to create module config: %w", err)
	}

	update := cnat64s.ModuleUpdate{
		Prefixes: config.Prefixes,
		Timeout:  cnat64s.SessionTimeout(config.Timeout),
		MTUv4:    uint16(config.MTU.IPv4MTU),
		MTUv6:    uint16(config.MTU.IPv6MTU),
		PortLo:   config.PortRange.Lo,
		PortHi:   config.PortRange.Hi,
		MapName:  config.MapName,
	}
	update.Pool = config.Pool[:]

	build := func(module *cnat64s.ModuleConfig) error {
		if err := module.Update(update); err != nil {
			return fmt.Errorf("failed to update module config: %w", err)
		}
		return nil
	}
	if err := crud.PublishModuleThrough(module, build, func(module *cnat64s.ModuleConfig) error {
		return module.Publish(m.agent)
	}); err != nil {
		return nil, err
	}

	return module, nil
}

func (m *backend) Delete(name string) error {
	// The map stays where it is: a standalone object, the map service's.
	return m.agent.DeleteModuleConfig(moduleType, name)
}
