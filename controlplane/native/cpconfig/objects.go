//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// InitObject prepares the header every object opens with, as
// cp_object_init does.
//
// The header names the dataplane object type it configures and itself.
// It holds its own memory context, a child of the agent's, and two
// counter registries: the object's own and the one each module link
// spawns its counters from. A type or name its field cannot hold whole is
// refused before the header is touched. No generation references the
// object until an update publishes it.
func InitObject(object *layout.CpObject, owner *agent.Agent, objectType, name string) error {
	if err := CheckObjectNames(objectType, name); err != nil {
		return err
	}
	*object = layout.CpObject{}
	index, ok := lookupDataplaneObject(owner.Instance.Dp, objectType)
	if !ok {
		return fmt.Errorf("%w: object type %q not found in dataplane config", ErrUnknownType, objectType)
	}
	object.DpObjectIdx = index
	shm.CopyString(object.Type[:], objectType)
	shm.CopyString(object.Name[:], name)

	object.Entity.Agent.Set(owner.Agent)
	shmalloc.ContextInitFrom(&object.Entity.MemoryContext, &owner.Agent.MemoryContext, name)
	counterRegistryInit(&object.CounterRegistry, &object.Entity.MemoryContext)
	counterRegistryInit(&object.LinkCounterRegistry, &object.Entity.MemoryContext)
	return nil
}

// FiniObject frees what an object header holds and unlinks its memory
// context from the agent's, as cp_object_fini does.
//
// An object's typed free runs it once the object's own body is freed and
// before the object's block is returned to the agent.
func FiniObject(object *layout.CpObject) {
	teardown.FiniCounterRegistry(&object.LinkCounterRegistry)
	teardown.FiniCounterRegistry(&object.CounterRegistry)
	object.Entity.Agent.Set(nil)
	shmalloc.ContextFini(&object.Entity.MemoryContext)
}

// FiniObjects frees what the headers of several objects of one agent hold,
// as FiniObject does for each, in time linear in them and the agent's other
// children.
//
// A typed free of many objects runs it once every body is freed, after
// reading the agent, and before any block is returned to the agent.
func FiniObjects(objects []*layout.CpObject) {
	contexts := make([]*layout.MemoryContext, len(objects))
	for idx, object := range objects {
		teardown.FiniCounterRegistry(&object.LinkCounterRegistry)
		teardown.FiniCounterRegistry(&object.CounterRegistry)
		object.Entity.Agent.Set(nil)
		contexts[idx] = &object.Entity.MemoryContext
	}
	shmalloc.ContextFiniMany(contexts)
}

// CheckObjectName checks the instance name before a typed builder allocates.
func CheckObjectName(name string) error {
	return checkNames("object", nameField{"name", name, len(layout.CpObject{}.Name)})
}

// CheckObjectNames refuses an object type or name its field cannot hold
// whole.
//
// A typed build checks them before it allocates its object, so a refused
// name leaves the agent untouched.
func CheckObjectNames(objectType, name string) error {
	if err := checkNames("object", nameField{"type", objectType, len(layout.CpObject{}.Type)}); err != nil {
		return err
	}
	return CheckObjectName(name)
}

// lookupDataplaneObject returns the index of the dataplane's object type
// of that name.
func lookupDataplaneObject(dp *layout.DpConfig, name string) (uint64, bool) {
	for idx, object := range registry.Slice(dp.DpObjects.Get(), dp.ObjectCount) {
		if shm.Equal(object.Name[:], name) {
			return uint64(idx), true
		}
	}
	return 0, false
}

// CheckLinkedObjectNames refuses an object type or name a module's object
// link cannot hold whole.
//
// A typed build checks the objects it links before it allocates anything.
func CheckLinkedObjectNames(objectType, name string) error {
	return checkNames(
		"linked object",
		nameField{"type", objectType, len(layout.CpModuleObject{}.Type)},
		nameField{"name", name, len(layout.CpModuleObject{}.Name)},
	)
}

// LinkObject returns the index of the object of a type and name among
// those the module links, appending it when missing, as
// cp_module_link_object does.
//
// The module's handler reaches the object's context at that index. A
// type or name its field cannot hold whole is refused before the module
// is touched.
func LinkObject(module *layout.CpModule, objectType, name string) (uint64, error) {
	if err := CheckLinkedObjectNames(objectType, name); err != nil {
		return 0, err
	}
	links := registry.Slice(module.Objects.Get(), module.ObjectCount)
	for idx := range links {
		if shm.Equal(links[idx].Type[:], objectType) && shm.Equal(links[idx].Name[:], name) {
			return uint64(idx), nil
		}
	}
	index := module.ObjectCount
	if err := appendLinks(module, objectType, []string{name}); err != nil {
		return 0, err
	}
	return index, nil
}

// LinkObjects returns the index of the object of a type and each name
// among those the module links, as LinkObject does for each name in order,
// in time linear in the names and the module's links.
//
// A name linked before, or named twice, returns its first index, and the
// others are appended in their order. A type or name its field cannot hold
// whole, or a batch the agent has no memory for, is refused before the
// module is touched.
func LinkObjects(module *layout.CpModule, objectType string, names []string) ([]uint64, error) {
	if err := checkNames("linked object", nameField{"type", objectType, len(layout.CpModuleObject{}.Type)}); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := checkNames("linked object", nameField{"name", name, len(layout.CpModuleObject{}.Name)}); err != nil {
			return nil, err
		}
	}
	if len(names) == 0 {
		return nil, nil
	}

	// Each distinct name has a slot holding its first index, so the scan of
	// the module's links only looks names up and makes no strings.
	const unlinked = ^uint64(0)
	slots := make(map[string]int, len(names))
	first := make([]uint64, 0, len(names))
	for _, name := range names {
		if _, ok := slots[name]; !ok {
			slots[name] = len(first)
			first = append(first, unlinked)
		}
	}
	links := registry.Slice(module.Objects.Get(), module.ObjectCount)
	for idx := range links {
		if !shm.Equal(links[idx].Type[:], objectType) {
			continue
		}
		if slot, ok := slots[string(shm.Bytes(links[idx].Name[:]))]; ok && first[slot] == unlinked {
			first[slot] = uint64(idx)
		}
	}

	indexes := make([]uint64, len(names))
	var added []string
	for idx, name := range names {
		slot := slots[name]
		if first[slot] == unlinked {
			first[slot] = module.ObjectCount + uint64(len(added))
			added = append(added, name)
		}
		indexes[idx] = first[slot]
	}
	if err := appendLinks(module, objectType, added); err != nil {
		return nil, err
	}
	return indexes, nil
}

// appendLinks appends a link to the object of a type and each name, in one
// allocation, keeping the module's links as they were when the agent has
// no memory for them.
func appendLinks(module *layout.CpModule, objectType string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	links := registry.Slice(module.Objects.Get(), module.ObjectCount)
	context := &module.Entity.MemoryContext
	grown, ok := shmalloc.AllocArray[layout.CpModuleObject](context, module.ObjectCount+uint64(len(names)))
	if !ok {
		return fmt.Errorf(
			"grow objects of module %s:%s: %w",
			shm.String(module.Type[:]), shm.String(module.Name[:]), errAgentMemory,
		)
	}
	copy(grown, links)
	shmalloc.FreeArray(context, links)
	for idx, name := range names {
		link := &grown[len(links)+idx]
		shm.CopyString(link.Type[:], objectType)
		shm.CopyString(link.Name[:], name)
	}
	module.Objects.Set(&grown[0])
	module.ObjectCount += uint64(len(names))
	return nil
}

// UpdateObjects publishes a generation in which the objects replace those
// of their types and names, as cp_config_update_objects does.
//
// It returns once every worker runs the generation, with no timeout, as C
// does. A nil object, an object whose agent was superseded and an object
// named twice are refused, and nothing is published. The caller passes
// objects built for the update; one whose update failed is freed, not
// passed again, and only the object currently published may be passed
// again.
func UpdateObjects(instance *zone.Instance, objects []*layout.CpObject, options ...UpdateOption) error {
	for idx, object := range objects {
		if object == nil {
			return fmt.Errorf("object %d of the update is nil", idx)
		}
	}
	return publish(instance, options, change{
		Kind:  "object",
		Count: len(objects),
		Entity: func(idx int) entityRef {
			object := objects[idx]
			return entityRef{
				Owner: object.Entity.Agent.Get(),
				Type:  shm.String(object.Type[:]),
				Name:  shm.String(object.Name[:]),
			}
		},
		Put: func(m *build) error {
			for _, object := range objects {
				if err := m.upsertObject(object); err != nil {
					return fmt.Errorf("upsert object %s:%s: %w", shm.String(object.Type[:]), shm.String(object.Name[:]), err)
				}
			}
			return nil
		},
	})
}

// upsertObject puts an object into the generation's registry, as
// cp_object_registry_upsert does.
//
// It replaces the object of its type and name, whose counters and link
// counters it continues. The caller holds the instance's configuration
// lock and the object's agent current.
func (m *build) upsertObject(object *layout.CpObject) error {
	objectType, name := shm.String(object.Type[:]), shm.String(object.Name[:])
	var oldCounters, oldLinkCounters *layout.CounterRegistry
	if old := registry.LookupObject(&m.gen.ObjectRegistry, objectType, name); old != nil {
		oldCounters, oldLinkCounters = &old.CounterRegistry, &old.LinkCounterRegistry
	}
	if err := linkCounters(&object.CounterRegistry, oldCounters); err != nil {
		return fmt.Errorf("link counter registry: %w", err)
	}
	if err := linkCounters(&object.LinkCounterRegistry, oldLinkCounters); err != nil {
		return fmt.Errorf("link the link counter registry: %w", err)
	}
	if !registry.ReplaceEntity(
		&m.gen.ObjectRegistry.EntityRegistry, objectHash, registry.ObjectKeyHash(objectType, name),
		registry.ObjectMatch(objectType, name), &object.Entity.ConfigItem,
	) {
		return fmt.Errorf("replace object %s:%s in registry: %w", objectType, name, errZoneMemory)
	}
	return nil
}

// DeleteObject removes the object of a type and name from the published
// generation, as cp_config_delete_object does.
//
// The same rules for in-place removal apply as for [DeleteObjects].
// A type or name its field cannot hold whole is refused
// before the instance is touched. An object the published generation does
// not hold is refused as not found, and one a published module links as
// linked, before anything is built or removed.
func DeleteObject(instance *zone.Instance, objectType, name string, options ...UpdateOption) error {
	return DeleteObjects(instance, objectType, []string{name}, options...)
}

// DeleteObjectIfCurrent removes an object only if the published entry still
// refers to the expected allocation.
//
// The caller keeps the expected object alive in the instance's mapping.
// The check and the removal run under the same configuration lock.
func DeleteObjectIfCurrent(instance *zone.Instance, objectType, name string, expected *layout.CpObject, options ...UpdateOption) error {
	if expected == nil {
		return fmt.Errorf("missing expected object: %w", ErrInvalidInput)
	}
	return deleteObjects(instance, objectType, []string{name}, expected, options...)
}

// DeleteObjects removes the objects of a type and the names given from
// the published generation, as cp_config_delete_objects does.
//
// Unlinked objects leave the registry in place only if no reader pins the
// generation and no option requires a check, reservation or publication
// callback. Otherwise the delete publishes a generation without them and
// waits for every worker to run it.
//
// Nothing is removed for no names. A type or name its field cannot
// hold whole, and a name given twice, are refused before the instance is
// touched. An object the published generation does not hold is refused
// as not found, and one a published module links as linked, before
// anything is built or removed. A refusal deletes none of the objects.
func DeleteObjects(instance *zone.Instance, objectType string, names []string, options ...UpdateOption) error {
	return deleteObjects(instance, objectType, names, nil, options...)
}

func deleteObjects(instance *zone.Instance, objectType string, names []string, expected *layout.CpObject, options ...UpdateOption) error {
	if len(names) == 0 {
		return nil
	}
	deleted := make(map[string]struct{}, len(names))
	for _, name := range names {
		if err := CheckObjectNames(objectType, name); err != nil {
			return err
		}
		if _, ok := deleted[name]; ok {
			return fmt.Errorf("delete object %s:%s: %w", objectType, name, ErrRepeated)
		}
		deleted[name] = struct{}{}
	}
	return publish(instance, options, removeObjects(objectType, names, deleted, expected))
}

// DeleteObjectsIfCurrent removes a set of pinned objects of different types
// in one generation. The caller retains the pin until the call returns.
func DeleteObjectsIfCurrent(instance *zone.Instance, objects []*layout.CpObject, options ...UpdateOption) error {
	if len(objects) == 0 {
		return nil
	}
	changes := make([]change, 0, len(objects))
	seen := map[*layout.CpObject]bool{}
	for _, object := range objects {
		if object == nil {
			return fmt.Errorf("missing expected object: %w", ErrInvalidInput)
		}
		if seen[object] {
			return ErrRepeated
		}
		seen[object] = true
		objectType, name := shm.String(object.Type[:]), shm.String(object.Name[:])
		if err := CheckObjectNames(objectType, name); err != nil {
			return err
		}
		changes = append(changes, removeObjects(objectType, []string{name}, map[string]struct{}{name: {}}, object))
	}
	return publish(instance, options, change{
		Check: func(old *layout.CpConfigGen) error {
			for _, removal := range changes {
				if err := removal.Check(old); err != nil {
					return err
				}
			}
			return nil
		},
		Put: func(m *build) error {
			for _, removal := range changes {
				if err := removal.Put(m); err != nil {
					return err
				}
			}
			return nil
		},
	})
}

func removeObjects(objectType string, names []string, deleted map[string]struct{}, expected *layout.CpObject) change {
	// The same removal serves the copy a publication builds and the
	// published generation a cut empties.
	remove := func(gen *layout.CpConfigGen) error {
		for _, name := range names {
			if !registry.ReplaceEntity(
				&gen.ObjectRegistry.EntityRegistry, objectHash, registry.ObjectKeyHash(objectType, name),
				registry.ObjectMatch(objectType, name), nil,
			) {
				return fmt.Errorf("delete object %s:%s from registry", objectType, name)
			}
		}
		return nil
	}
	return change{
		Check: func(old *layout.CpConfigGen) error {
			for _, name := range names {
				current := registry.LookupObject(&old.ObjectRegistry, objectType, name)
				if current == nil {
					return fmt.Errorf("object %s:%s: %w", objectType, name, ErrNotFound)
				}
				if expected != nil && current != expected {
					return fmt.Errorf("object %s:%s: %w", objectType, name, ErrObjectReplaced)
				}
			}
			if module, name := linkingModule(old, objectType, deleted); module != nil {
				return fmt.Errorf(
					"object %s:%s: %w: module %s:%s",
					objectType, name, ErrObjectLinked, shm.String(module.Type[:]), shm.String(module.Name[:]),
				)
			}
			return nil
		},
		Put: func(m *build) error { return remove(m.gen) },
		Cut: remove,
	}
}

// linkingModule returns the first module of the generation that links an
// object of a type and one of the names given, and that name, or nil.
//
// It is the delete's side of the rule linkedObjectSlots applies to the
// build: an object has an execution context exactly while a delete refuses
// it as linked.
func linkingModule(gen *layout.CpConfigGen, objectType string, names map[string]struct{}) (*layout.CpModule, string) {
	for _, item := range registry.Items(&gen.ModuleRegistry.EntityRegistry.Registry) {
		module := registry.Container[layout.CpModule](item, 0)
		links := registry.Slice(module.Objects.Get(), module.ObjectCount)
		for idx := range links {
			if !shm.Equal(links[idx].Type[:], objectType) {
				continue
			}
			if _, ok := names[string(shm.Bytes(links[idx].Name[:]))]; ok {
				return module, shm.String(links[idx].Name[:])
			}
		}
	}
	return nil, ""
}

// linkedObjectSlots reports, per slot of the generation's object registry,
// whether a module configuration of the generation links the object in it.
//
// It is the build's side of the rule linkingModule applies to a delete: an
// object gets an execution context exactly while a delete refuses it as
// linked, whichever module links it, reached by a device or not. Each link
// is looked up in the object registry, as the build of a module's context
// looks it up, so a link naming no published object marks nothing.
func linkedObjectSlots(gen *layout.CpConfigGen) []bool {
	linked := make([]bool, gen.ObjectRegistry.EntityRegistry.Registry.Capacity)
	for _, item := range registry.Items(&gen.ModuleRegistry.EntityRegistry.Registry) {
		module := registry.Container[layout.CpModule](item, 0)
		for _, link := range registry.Slice(module.Objects.Get(), module.ObjectCount) {
			objectType, objectName := shm.String(link.Type[:]), shm.String(link.Name[:])
			if index, ok := registry.LookupObjectIndex(&gen.ObjectRegistry, objectType, objectName); ok {
				linked[index] = true
			}
		}
	}
	return linked
}
