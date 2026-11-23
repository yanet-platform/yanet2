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
	// Sessions returns one page of the named config's sessions and the
	// cursor to resume from. The zero cursor starts at the beginning; an
	// empty page ends the dump.
	//
	// Every page is judged at the instant the caller passes, and walks up
	// to the end the first page took, so the pages of one dump agree on
	// which sessions are live and the dump ends where the table ended at
	// its start.
	Sessions(name string, cursor cnat64s.SessionCursor, now uint64, count uint32) ([]cnat64s.Session, cnat64s.SessionCursor, error)
	// DataplaneTime returns the dataplane's clock, or false when the
	// dataplane is not running.
	DataplaneTime() (uint64, bool)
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
	// A config holds its map from before the config linking it publishes
	// and for as long as it stays published. A config moving to another
	// map holds both until the new one is published, and gives the new
	// one back on a failure: no map is reserved for a config that does
	// not link it.
	//
	// The map itself is not created here. One the dataplane does not hold
	// fails the publish as a failed precondition.
	held := false
	if config.MapName != "" {
		var err error
		held, err = m.maps.Acquire(name, config.MapName)
		if err != nil {
			return nil, fmt.Errorf("failed to reserve the session map: %w", err)
		}
	}

	module, err := m.publish(name, config)
	if err != nil {
		if config.MapName != "" && !held {
			m.maps.Release(name, config.MapName)
		}
		return nil, err
	}

	m.maps.KeepOnly(name, config.MapName)
	return module, nil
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
	if err := m.agent.DeleteModuleConfig(moduleType, name); err != nil {
		return err
	}
	// The map stays where it is: a standalone object, the map service's.
	// A config this control plane has no record of, one its predecessor
	// published, holds no reservation here either.
	m.maps.KeepOnly(name, "")
	return nil
}

// ErrNoSessionMap reports a config that links no session map.
var ErrNoSessionMap = cnat64s.ErrNoSessionMap

func (m *backend) Sessions(
	name string, cursor cnat64s.SessionCursor, now uint64, count uint32,
) ([]cnat64s.Session, cnat64s.SessionCursor, error) {
	// A dump creates nothing: it reads the map the published config
	// links, and a config that links none has no sessions to show.
	return cnat64s.ReadSessions(m.agent, name, cursor, now, count)
}

func (m *backend) DataplaneTime() (uint64, bool) {
	return m.agent.DPConfig().CurrentTime()
}
