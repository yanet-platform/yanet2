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

// MapRegistry reserves the session maps among the configs of this control
// plane: a map holds the tables of exactly one instance, since its session
// keys name no instance and two configs on one map would translate through
// each other's pool address and prefix.
//
// The maps are standalone objects of their own, created and rotated through
// the fwstate map service; a config links one by name, and the dataplane
// refuses a config naming a map that does not exist.
//
// A config published by an earlier control plane holds no record here. Its
// reservation is read from the published configuration instead, which is
// the authority on who links what, whoever published it. Two control
// planes reserving one free map at the same moment both succeed, since
// each reads the configuration before either publishes.
type MapRegistry struct {
	agent *ffi.Agent
	mu    sync.Mutex
	// users maps each reserved map to the config holding it, at most one.
	// A config moving to another map holds both until the config linking
	// the new one is published.
	users map[string]string
}

// NewMapRegistry creates an empty registry over the agent's shared memory.
func NewMapRegistry(agent *ffi.Agent) *MapRegistry {
	return &MapRegistry{
		agent: agent,
		users: map[string]string{},
	}
}

// MapOf returns the map the config holds, or "" when it holds none. A
// config in the middle of moving to another map holds two, and "" again.
func (m *MapRegistry) MapOf(config string) string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var held string
	for name, user := range m.users {
		if user != config {
			continue
		}
		if held != "" {
			return ""
		}
		held = name
	}
	return held
}

// Acquire reserves the named map for the config, and reports whether the
// config held it already.
//
// It fails with ErrMapReserved while another config holds the map: one of
// this control plane, or one a published config of any control plane
// shows. The record is taken under the lock the check holds, so two
// configs cannot reserve one map at once.
func (m *MapRegistry) Acquire(config, name string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if other, ok := m.users[name]; ok {
		if other != config {
			return false, fmt.Errorf(
				"%w: %q is linked by config %q",
				ErrMapReserved,
				name,
				other,
			)
		}
		return true, nil
	}
	holder, found, err := cnat64s.MapHolder(m.agent, name, config)
	if err != nil {
		return false, fmt.Errorf(
			"failed to tell which config links session map %q: %w",
			name,
			err,
		)
	}
	if found {
		return false, fmt.Errorf(
			"%w: %q is linked by config %q",
			ErrMapReserved,
			name,
			holder,
		)
	}
	m.users[name] = config
	return false, nil
}

// Release drops the config's reservation of the named map.
func (m *MapRegistry) Release(config, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.users[name] == config {
		delete(m.users, name)
	}
}

// KeepOnly drops every reservation of the config but the named one.
func (m *MapRegistry) KeepOnly(config, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for held, user := range m.users {
		if user == config && held != name {
			delete(m.users, held)
		}
	}
}
