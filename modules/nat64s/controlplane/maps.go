package nat64s

import (
	"fmt"
	"sync"

	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/modules/nat64s/bindings/go/cnat64s"
)

// ErrMapReserved reports a session map another config already links. It is
// a failed precondition: the request is valid but conflicts with the
// published configuration.
var ErrMapReserved = fmt.Errorf(
	"%w: session map is linked by another config",
	ffi.ErrFailedPrecondition,
)

// MapRegistry reserves session maps across concurrent updates of this
// control plane while each update builds and publishes its config.
//
// A map holds the tables of at most one instance, since its session keys
// name no instance and two configs on one map would translate through each
// other's pool address and prefix. Published links are read from the
// published configuration in shared memory, which is the authority across
// restarts and overlapping control planes; this registry only bridges the
// window before an in-flight update is published, so two configs in this
// process cannot claim one free map at once. Two control planes reserving
// one free map at the same moment both pass this check, and the later
// publication is refused under the configuration lock.
type MapRegistry struct {
	agent *ffi.Agent
	mu    sync.Mutex
	// holders maps each map with an in-flight update on it to the config
	// reserving it and the number of its updates not finished, at most
	// one config per map.
	holders map[string]mapHolder
}

// mapHolder is one config's in-flight claim on a map.
//
// The fields are exported for the registry's methods alone: the type is
// unexported and never leaves this package.
type mapHolder struct {
	Config string
	Count  int
}

// NewMapRegistry creates an empty registry over the agent's shared memory.
func NewMapRegistry(agent *ffi.Agent) *MapRegistry {
	return &MapRegistry{
		agent:   agent,
		holders: map[string]mapHolder{},
	}
}

// MapOf returns the map the config holds in flight, or "" when it holds
// none or more than one.
func (m *MapRegistry) MapOf(config string) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var held string
	for name, holder := range m.holders {
		if holder.Config != config {
			continue
		}
		if held != "" {
			return ""
		}
		held = name
	}
	return held
}

// Acquire reserves the named map for the config while its update is in
// flight.
//
// It fails with ErrMapReserved while another config holds an in-flight
// reservation here or links the map in the published configuration. Each
// successful Acquire must be paired with a matching Release once the update
// finishes, whether it succeeds or fails, so published ownership is always
// read from the published configuration.
func (m *MapRegistry) Acquire(config, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if holder, ok := m.holders[name]; ok {
		if holder.Config != config {
			return fmt.Errorf(
				"%w: %q is linked by config %q",
				ErrMapReserved,
				name,
				holder.Config,
			)
		}
		holder.Count++
		m.holders[name] = holder
		return nil
	}
	holder, found, err := cnat64s.MapHolder(m.agent, name, config)
	if err != nil {
		return fmt.Errorf(
			"failed to tell which config links session map %q: %w",
			name,
			err,
		)
	}
	if found {
		return fmt.Errorf(
			"%w: %q is linked by config %q",
			ErrMapReserved,
			name,
			holder,
		)
	}
	m.holders[name] = mapHolder{Config: config, Count: 1}
	return nil
}

// Release drops one in-flight reservation of the named map held by the
// config.
func (m *MapRegistry) Release(config, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	holder, ok := m.holders[name]
	if !ok || holder.Config != config {
		return
	}
	holder.Count--
	if holder.Count == 0 {
		delete(m.holders, name)
		return
	}
	m.holders[name] = holder
}
