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

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
)

// Freer is a shared-memory configuration or object released after use.
//
// An owning handle must refuse release while a live generation references it.
// Any error leaves ownership with the tracker, which retries until success.
type Freer interface {
	Free() error
}

// Agent is what Objects needs of an agent to take objects out of the
// configuration.
//
// Deletion of an absent entry returns nil or an error matching
// cpconfig.ErrNotFound through errors.Is. Every other error is retried.
type Agent interface {
	DeleteObject(objectType, objectName string) error
	DeleteModuleConfig(moduleType, configName string) error
}

// Objects frees the shared-memory items of one module backend once no live
// configuration generation references them: superseded handles, and the
// published objects of one type that leave the configuration.
//
// Methods serialize tracker state, not publication by other callers. All
// publishers must serialize changes to tracked object and module names with
// retirement and reclamation. Hold that external lock from replacement
// publication through Displace; a failed publication leaves retirement intact.
// Calls must not hold locks that dataplane delivery or readers need.
// Each handle transfers once, after backend readers can no longer reach it.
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

	// ModuleTypes holds unfinished deletions of same-name module configs.
	ModuleTypes []string
}

// NewObjects tracks one backend's handles and objects of the given type.
func NewObjects(agent Agent, objectType string) *Objects {
	return &Objects{
		agent:      agent,
		objectType: objectType,
	}
}

// ParkOrFree attempts release, retaining item for Reclaim on any error.
//
// A nil interface carries no owned handle and needs no release.
func (m *Objects) ParkOrFree(item Freer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.parkOrFree(item)
}

// parkOrFree releases an unreferenced handle with the tracker lock held.
func (m *Objects) parkOrFree(item Freer) {
	if item == nil {
		return
	}
	if err := item.Free(); err != nil {
		m.deferred = append(m.deferred, item)
	}
}

// Retire takes the object name out of the configuration and frees object
// once nothing references it; a refused deletion is retried by Reclaim.
//
// An optional module type names the module config of the same name to delete
// first. For an object owned by another agent, pass a nil interface or a
// handle whose free does nothing. Its owner reclaims the memory once nothing
// references it. Repeated names keep one pending object deletion and retain
// all unfinished module deletions.
func (m *Objects) Retire(name string, object Freer, moduleType string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	retirement := retirement{Name: name, Object: object}
	if idx := m.retirementIndex(name); idx >= 0 {
		previous := m.retiring[idx]
		retirement.ModuleTypes = previous.ModuleTypes
		m.retiring = slices.Delete(m.retiring, idx, idx+1)
		m.parkOrFree(previous.Object)
	}
	if moduleType != "" && !slices.Contains(retirement.ModuleTypes, moduleType) {
		retirement.ModuleTypes = append(retirement.ModuleTypes, moduleType)
	}
	if !m.step(&retirement) {
		m.retiring = append(m.retiring, retirement)
	}
}

// Displace cancels retirement after a replacement is successfully published.
//
// The caller holds its publication lock across publication and this call,
// excluding every retirement or reclamation that could delete the new name.
func (m *Objects) Displace(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if idx := m.retirementIndex(name); idx >= 0 {
		object := m.retiring[idx].Object
		m.retiring = slices.Delete(m.retiring, idx, idx+1)
		m.parkOrFree(object)
	}
}

// Pending reports whether name has a retirement that has not landed yet.
func (m *Objects) Pending(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.retirementIndex(name) >= 0
}

// Reclaim retries deferred frees and pending retirements once per call.
//
// The caller excludes publication through its corresponding displacement,
// including publication by other agents sharing the tracked names.
func (m *Objects) Reclaim() {
	m.mu.Lock()
	defer m.mu.Unlock()

	kept := m.deferred[:0]
	for _, item := range m.deferred {
		if err := item.Free(); err != nil {
			kept = append(kept, item)
		}
	}
	clear(m.deferred[len(kept):])
	m.deferred = kept

	keptRetirements := m.retiring[:0]
	for _, retirement := range m.retiring {
		if !m.step(&retirement) {
			keptRetirements = append(keptRetirements, retirement)
		}
	}
	clear(m.retiring[len(keptRetirements):])
	m.retiring = keptRetirements
}

// step runs a retirement once and reports whether it landed.
//
// Each pending module deletion is attempted even when another is refused.
// An absent object counts as deleted and still releases its handle.
// The caller holds the tracker lock.
func (m *Objects) step(retirement *retirement) bool {
	kept := retirement.ModuleTypes[:0]
	for _, moduleType := range retirement.ModuleTypes {
		err := m.agent.DeleteModuleConfig(moduleType, retirement.Name)
		if err != nil && !errors.Is(err, cpconfig.ErrNotFound) {
			kept = append(kept, moduleType)
		}
	}
	clear(retirement.ModuleTypes[len(kept):])
	retirement.ModuleTypes = kept
	if len(kept) != 0 {
		return false
	}

	err := m.agent.DeleteObject(m.objectType, retirement.Name)
	if err != nil && !errors.Is(err, cpconfig.ErrNotFound) {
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
