// Package cpobject keeps the lifetime of the shared-memory items a module
// backend owns: the handles a live configuration generation still
// references, and the published objects on their way out of the
// configuration.
//
// It also finds the object a published module config links, which a
// restarted backend adopts, and takes configs and objects out of the
// configuration natively.
package cpobject

import (
	"errors"
	"slices"
	"sync"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
)

// Freer is a shared-memory configuration or object released after use.
//
// Any Free error leaves ownership with the tracker, which retries until success.
type Freer interface {
	Free() error
}

// Agent is what Objects needs of an agent to take objects out of the
// configuration.
type Agent interface {
	DeleteObject(objectType, objectName string) error
	DeleteModuleConfig(moduleType, configName string) error
}

// Objects frees the shared-memory items of one module backend once no live
// configuration generation references them: superseded handles, and the
// published objects of one type that leave the configuration.
//
// It is safe for concurrent use. A backend hands it an item only once its
// own lookups can no longer reach that item, so a free never races a read
// through the backend's handles, and it calls the tracker without holding the
// lock those reads take: a retirement is a configuration update that waits
// on the dataplane.
// Each handle transfers to the tracker once, even when names are reused.
type Objects struct {
	agent      Agent
	objectType string

	// mu serializes every method, and with them the configuration updates
	// a retirement issues.
	mu sync.Mutex

	// deferred owns handles whose release failed; Reclaim retries them.
	deferred []Freer

	// retiring holds published objects whose deletion from the
	// configuration was refused; Reclaim retries them.
	retiring []retirement
}

// retirement is one published object on its way out of the configuration.
type retirement struct {
	Name   string
	Object Freer

	// ModuleType, when set, names the module config of the same name the
	// retirement deletes first: the object deletion is refused while a
	// published module links the object.
	ModuleType string
}

// NewObjects tracks one backend's handles and objects of the given type.
func NewObjects(agent Agent, objectType string) *Objects {
	return &Objects{
		agent:      agent,
		objectType: objectType,
	}
}

// ParkOrFree attempts release, retaining item for Reclaim on any error.
func (m *Objects) ParkOrFree(item Freer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.parkOrFree(item)
}

// parkOrFree releases an unreferenced handle with the tracker lock held.
func (m *Objects) parkOrFree(item Freer) {
	if err := item.Free(); err != nil {
		m.deferred = append(m.deferred, item)
	}
}

// Retire takes the object name out of the configuration and frees object
// once nothing references it; a refused deletion is retried by Reclaim.
//
// An optional module type names the module config of the same name to delete
// first. An object that another agent owns is retired through a handle whose
// free does nothing: that agent's memory, the object's included, is
// reclaimed once nothing references it.
func (m *Objects) Retire(name string, object Freer, moduleType string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	retirement := retirement{Name: name, Object: object, ModuleType: moduleType}
	if !m.step(retirement) {
		m.retiring = append(m.retiring, retirement)
	}
}

// Displace drops all pending retirements of name after a fresh object replaces
// them in the configuration, then releases or parks each displaced handle.
//
// A retirement left pending would otherwise delete the fresh object by its
// name.
func (m *Objects) Displace(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	kept := m.retiring[:0]
	for _, retirement := range m.retiring {
		if retirement.Name == name {
			m.parkOrFree(retirement.Object)
		} else {
			kept = append(kept, retirement)
		}
	}
	clear(m.retiring[len(kept):])
	m.retiring = kept
}

// Pending reports whether name has a retirement that has not landed yet.
func (m *Objects) Pending(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.retirementIndex(name) >= 0
}

// Reclaim retries every pending retirement and deferred free, dropping the
// ones that landed and keeping the rest.
func (m *Objects) Reclaim() {
	m.mu.Lock()
	defer m.mu.Unlock()

	keptRetirements := m.retiring[:0]
	for _, retirement := range m.retiring {
		if !m.step(retirement) {
			keptRetirements = append(keptRetirements, retirement)
		}
	}
	clear(m.retiring[len(keptRetirements):])
	m.retiring = keptRetirements

	kept := m.deferred[:0]
	for _, item := range m.deferred {
		if err := item.Free(); err != nil {
			kept = append(kept, item)
		}
	}
	clear(m.deferred[len(kept):])
	m.deferred = kept
}

// step runs a retirement once and reports whether it landed. An object the
// configuration no longer carries counts as deleted, so a retirement whose
// object is already gone still frees it. The caller holds the tracker lock.
func (m *Objects) step(retirement retirement) bool {
	if retirement.ModuleType != "" {
		err := m.agent.DeleteModuleConfig(retirement.ModuleType, retirement.Name)
		if err != nil && !errors.Is(err, cerrors.NotFound) {
			return false
		}
	}

	err := m.agent.DeleteObject(m.objectType, retirement.Name)
	if err != nil && !errors.Is(err, cerrors.NotFound) {
		return false
	}

	m.parkOrFree(retirement.Object)
	return true
}

// retirementIndex returns the position of name's pending retirement, or -1
// when it has none. The caller holds the tracker lock.
func (m *Objects) retirementIndex(name string) int {
	return slices.IndexFunc(m.retiring, func(retirement retirement) bool {
		return retirement.Name == name
	})
}
