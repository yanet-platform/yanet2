//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// ErrStillReferenced marks the free of a configuration a generation still
// holds; C refuses it as busy, and nothing is freed.
var ErrStillReferenced = errors.New("still referenced by a live generation")

// TryDestroyModule takes a module configuration no generation holds out
// of circulation for its typed free, as cp_module_try_destroy does.
//
// On success the module's agent is held for the free, and the caller
// returns that hold with DestroyReleased once the module is freed.
func TryDestroyModule(module *layout.CpModule) error {
	// The identity is read before the gate: past it, a generation's last
	// release may free the memory the module lives in.
	moduleType, name := shm.String(module.Type[:]), shm.String(module.Name[:])
	if err := TryDestroyEntity(nil, &module.Entity); err != nil {
		return fmt.Errorf("module %s:%s: %w", moduleType, name, err)
	}
	return nil
}

// TryDestroyObject takes an object no generation holds out of circulation
// for its typed free, as cp_object_try_destroy does.
//
// On success the object's agent is held for the free, and the caller
// returns that hold with DestroyReleased once the object is freed.
func TryDestroyObject(object *layout.CpObject) error {
	// The identity is read before the gate, as for a module.
	objectType, name := shm.String(object.Type[:]), shm.String(object.Name[:])
	if err := TryDestroyEntity(nil, &object.Entity); err != nil {
		return fmt.Errorf("object %s:%s: %w", objectType, name, err)
	}
	return nil
}

// TryDestroyEntity holds the agent for a typed free if no generation
// references the entity. A non-nil instance must own the entity.
//
// The reference count is read under the configuration and agent locks:
// once they are released, a generation's last release may drop the
// entity's registries and a sweep may reclaim the agent's memory. Like
// every hold of those locks, it sweeps the superseded agents before
// leaving.
func TryDestroyEntity(instance *zone.Instance, entity *layout.CpEntity) error {
	return TryDestroyEntityContext(context.Background(), instance, entity)
}

// TryDestroyEntityContext leaves the entity untouched if the caller stops waiting.
func TryDestroyEntityContext(ctx context.Context, instance *zone.Instance, entity *layout.CpEntity) error {
	owner := entity.Agent.Get()
	var cp *layout.CpConfig
	if owner != nil {
		cp = owner.CpConfig.Get()
	}
	if cp != nil {
		if instance != nil && instance.Cp != cp {
			return errors.New("entity belongs to a different instance")
		}
		// Cancellation stops waiting, but an uncontended rollback must
		// still return the rejected candidate to its arena.
		lock := shm.LockPidWhile(&cp.ConfigLock, int32(os.Getpid()), func() bool {
			return ctx.Err() == nil
		})
		if lock == nil {
			return ctx.Err()
		}
		defer lock.Unlock()
		if !atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1) && !instance.LockContext(ctx, &cp.AgentLock.Locked) {
			return ctx.Err()
		}
		defer shm.UnlockSpin(&cp.AgentLock.Locked)
		defer teardown.SweepAgentsLocked(cp)
	}
	if atomic.LoadUint64(&entity.ConfigItem.Refcnt) != 0 {
		return ErrStillReferenced
	}
	if owner != nil {
		atomic.AddUint64(&owner.LoadedEntityCount, 1)
	}
	return nil
}

// DestroyReleased returns the hold a typed free took on an agent, as
// agent_destroy_released does.
//
// The return that leaves the agent unreferenced sweeps the superseded
// agents itself, so a free that outlived its agent's supersession
// reclaims it at once. The caller does not hold the agent lock.
func DestroyReleased(owner *layout.Agent) {
	DestroyReleasedIn(nil, owner)
}

// DestroyReleasedIn drops the hold even if owner loss prevents a sweep.
func DestroyReleasedIn(instance *zone.Instance, owner *layout.Agent) {
	DestroyReleasedContext(context.Background(), instance, owner)
}

// DestroyReleasedContext always drops the hold. A cancelled request can
// leave the sweep to the next attachment or publication.
func DestroyReleasedContext(ctx context.Context, instance *zone.Instance, owner *layout.Agent) {
	if owner == nil {
		return
	}
	// The zone is read first: once the count drops to zero, a sweep may
	// reclaim the agent.
	cp := owner.CpConfig.Get()
	if atomic.AddUint64(&owner.LoadedEntityCount, ^uint64(0)) != 0 || cp == nil {
		return
	}
	if instance != nil && instance.Cp != cp {
		return
	}
	if !instance.LockContext(ctx, &cp.AgentLock.Locked) {
		return
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	teardown.SweepAgentsLocked(cp)
}

// Retirement records unreferenced entities of a serialized writer. The writer
// keeps its PinOwner hold until all typed frees have finished.
type Retirement struct {
	ready map[*layout.CpEntity]bool
}

// Retired rechecks unpublished candidates together. An entity still referenced
// during the first pass can wait for the next publication.
func Retired(ctx context.Context, instance *zone.Instance, owner *layout.Agent, modules []*layout.CpModule, objects []*layout.CpObject) Retirement {
	var m Retirement
	add := func(entity *layout.CpEntity) {
		if entity.Agent.Get() == owner && atomic.LoadUint64(&entity.ConfigItem.Refcnt) == 0 {
			if m.ready == nil {
				m.ready = map[*layout.CpEntity]bool{}
			}
			m.ready[entity] = true
		}
	}
	for _, module := range modules {
		add(&module.Entity)
	}
	for _, object := range objects {
		add(&object.Entity)
	}
	if len(m.ready) == 0 || owner == nil || owner.CpConfig.Get() != instance.Cp {
		return Retirement{}
	}
	cp := instance.Cp
	lock := shm.LockPidWhile(&cp.ConfigLock, int32(os.Getpid()), func() bool { return ctx.Err() == nil })
	if lock == nil {
		return Retirement{}
	}
	defer lock.Unlock()
	if !atomic.CompareAndSwapUint32(&cp.AgentLock.Locked, 0, 1) && !instance.LockContext(ctx, &cp.AgentLock.Locked) {
		return Retirement{}
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	for entity := range m.ready {
		if entity.Agent.Get() != owner || atomic.LoadUint64(&entity.ConfigItem.Refcnt) != 0 {
			delete(m.ready, entity)
		}
	}
	teardown.SweepAgentsLocked(cp)
	return m
}

// Take authorizes a single typed free outside the publication locks.
func (m Retirement) Take(entity *layout.CpEntity) bool {
	if !m.ready[entity] {
		return false
	}
	delete(m.ready, entity)
	return true
}
