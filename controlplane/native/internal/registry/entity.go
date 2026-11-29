//go:build linux && (amd64 || arm64)

package registry

import (
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// Function returns the function an item of a function registry belongs
// to.
func Function(item *layout.RegistryItem) *layout.CpFunction {
	return Container[layout.CpFunction](item, unsafe.Offsetof(layout.CpFunction{}.ConfigItem))
}

// Pipeline returns the pipeline an item of a pipeline registry belongs
// to.
func Pipeline(item *layout.RegistryItem) *layout.CpPipeline {
	return Container[layout.CpPipeline](item, unsafe.Offsetof(layout.CpPipeline{}.ConfigItem))
}

// Owner returns the agent an item of an entity registry belongs to.
func Owner(item *layout.RegistryItem) *layout.Agent {
	return Container[layout.CpEntity](item, 0).Agent.Get()
}

// PipelineMatch matches the pipeline of a name already cut to its field.
func PipelineMatch(key string) Match {
	return func(item *layout.RegistryItem) bool {
		return shm.Equal(Pipeline(item).Name[:], key)
	}
}

// LookupPipeline returns the pipeline of a name in the registry, or nil,
// as cp_pipeline_registry_lookup does.
func LookupPipeline(pipelines *layout.CpPipelineRegistry, name string) *layout.CpPipeline {
	key := FieldKey(name, len(layout.CpPipeline{}.Name))
	index, found := Lookup(&pipelines.Registry, HashName(key), PipelineMatch(key))
	if !found {
		return nil
	}
	return Pipeline(Item(&pipelines.Registry, index))
}

// FunctionMatch matches the function of a name already cut to its field.
func FunctionMatch(key string) Match {
	return func(item *layout.RegistryItem) bool {
		return shm.Equal(Function(item).Name[:], key)
	}
}

// LookupFunction returns the function of a name in the registry, or nil,
// as cp_function_registry_lookup does.
func LookupFunction(functions *layout.CpFunctionRegistry, name string) *layout.CpFunction {
	key := FieldKey(name, len(layout.CpFunction{}.Name))
	index, found := Lookup(&functions.Registry, HashName(key), FunctionMatch(key))
	if !found {
		return nil
	}
	return Function(Item(&functions.Registry, index))
}

// ModuleKeyHash hashes a module's type and name as the module registry's
// index does.
func ModuleKeyHash(moduleType, name string) uint64 {
	return HashNamePair(
		FieldKey(name, len(layout.CpModule{}.Name)),
		FieldKey(moduleType, len(layout.CpModule{}.Type)),
	)
}

// ModuleMatch matches the module of a type and name.
func ModuleMatch(moduleType, name string) Match {
	return func(item *layout.RegistryItem) bool {
		module := Container[layout.CpModule](item, 0)
		return shm.Equal(module.Name[:], FieldKey(name, len(module.Name))) &&
			shm.Equal(module.Type[:], FieldKey(moduleType, len(module.Type)))
	}
}

// LookupModule returns the module of a type and name in the registry, or
// nil, as cp_module_registry_lookup does.
func LookupModule(modules *layout.CpModuleRegistry, moduleType, name string) *layout.CpModule {
	entities := &modules.EntityRegistry.Registry
	index, found := Lookup(entities, ModuleKeyHash(moduleType, name), ModuleMatch(moduleType, name))
	if !found {
		return nil
	}
	return Container[layout.CpModule](Item(entities, index), 0)
}

// ObjectKeyHash hashes an object's type and name as the object registry's
// index does.
func ObjectKeyHash(objectType, name string) uint64 {
	return HashNamePair(
		FieldKey(name, len(layout.CpObject{}.Name)),
		FieldKey(objectType, len(layout.CpObject{}.Type)),
	)
}

// ObjectMatch matches the object of a type and name.
func ObjectMatch(objectType, name string) Match {
	return func(item *layout.RegistryItem) bool {
		object := Container[layout.CpObject](item, 0)
		return shm.Equal(object.Name[:], FieldKey(name, len(object.Name))) &&
			shm.Equal(object.Type[:], FieldKey(objectType, len(object.Type)))
	}
}

// LookupObjectIndex returns the registry slot of the object of a type and
// name, as cp_object_registry_lookup_index does.
func LookupObjectIndex(objects *layout.CpObjectRegistry, objectType, name string) (uint64, bool) {
	return Lookup(&objects.EntityRegistry.Registry, ObjectKeyHash(objectType, name), ObjectMatch(objectType, name))
}

// LookupObject returns the object of a type and name in the registry, or
// nil, as cp_object_registry_lookup does.
func LookupObject(objects *layout.CpObjectRegistry, objectType, name string) *layout.CpObject {
	index, found := LookupObjectIndex(objects, objectType, name)
	if !found {
		return nil
	}
	return Container[layout.CpObject](Item(&objects.EntityRegistry.Registry, index), 0)
}

// DeviceKeyHash hashes a device's type and name as the device registry's
// index does.
func DeviceKeyHash(deviceType, name string) uint64 {
	return HashNamePair(
		FieldKey(name, len(layout.CpDevice{}.Name)),
		FieldKey(deviceType, len(layout.CpDevice{}.Type)),
	)
}

// DeviceMatch matches the device of a type and name.
func DeviceMatch(deviceType, name string) Match {
	return func(item *layout.RegistryItem) bool {
		device := Container[layout.CpDevice](item, 0)
		return shm.Equal(device.Name[:], FieldKey(name, len(device.Name))) &&
			shm.Equal(device.Type[:], FieldKey(deviceType, len(device.Type)))
	}
}

// DeviceNameMatch matches a device of a name, whatever its type, as
// cp_device_registry_name_cmp does.
func DeviceNameMatch(name string) Match {
	return func(item *layout.RegistryItem) bool {
		device := Container[layout.CpDevice](item, 0)
		return shm.Equal(device.Name[:], FieldKey(name, len(device.Name)))
	}
}

// LookupDevice returns the device of a type and name in the registry, or
// nil, as cp_device_registry_lookup does.
func LookupDevice(devices *layout.CpDeviceRegistry, deviceType, name string) *layout.CpDevice {
	entities := &devices.EntityRegistry.Registry
	index, found := Lookup(entities, DeviceKeyHash(deviceType, name), DeviceMatch(deviceType, name))
	if !found {
		return nil
	}
	return Container[layout.CpDevice](Item(entities, index), 0)
}

// CopyEntities copies an entity registry and counts each copied item
// into its agent's loaded entities, as cp_entity_registry_copy does.
func CopyEntities(context *layout.MemoryContext, hash ItemHash, fresh, old *layout.CpEntityRegistry) bool {
	if !Copy(context, hash, &fresh.Registry, &old.Registry) {
		return false
	}
	fresh.MemoryContext.Set(context)
	for _, item := range Items(&fresh.Registry) {
		countOwner(item, 1)
	}
	return true
}

// ReplaceEntity replaces an entity, or deletes it for a nil item, and
// moves the loaded-entity counts of the agents of the new and the
// displaced item.
//
// It moves them as cp_entity_registry_replace does.
func ReplaceEntity(
	registry *layout.CpEntityRegistry,
	hash ItemHash,
	keyHash uint64,
	match Match,
	item *layout.RegistryItem,
) bool {
	var old *layout.RegistryItem
	if index, found := Lookup(&registry.Registry, keyHash, match); found {
		old = Item(&registry.Registry, index)
	}
	if !Replace(&registry.Registry, hash, keyHash, match, item, nil) {
		return false
	}
	if item != nil {
		countOwner(item, 1)
	}
	if old != nil {
		countOwner(old, -1)
	}
	return true
}

// DeleteScannedEntity deletes the first item that matches, in slot order,
// and drops the loaded-entity count of its agent.
//
// It is cp_entity_registry_replace's delete for a match the index is not
// built on, which finds the item by a scan of the slots. It fails when no
// item matches.
func DeleteScannedEntity(registry *layout.CpEntityRegistry, hash ItemHash, match Match) bool {
	index, found := Scan(&registry.Registry, match)
	if !found {
		return false
	}
	old := Item(&registry.Registry, index)
	put(&registry.Registry, hash, index, nil, nil)
	countOwner(old, -1)
	return true
}

// FiniEntities finalises an entity registry and then drops its items'
// agents' loaded counts, as cp_entity_registry_fini does.
//
// The counts drop last: a zero count makes an agent reclaimable, and its
// items live in its arenas.
func FiniEntities(registry *layout.CpEntityRegistry) {
	if registry.Registry.Items.IsNil() {
		return
	}
	// Registries hold few items; a larger one moves the snapshot to the
	// heap.
	var snapshot [16]*layout.Agent
	owners := snapshot[:0]
	for _, item := range Items(&registry.Registry) {
		owners = append(owners, Owner(item))
	}
	Fini(&registry.Registry, nil)
	for _, owner := range owners {
		if owner != nil {
			atomic.AddUint64(&owner.LoadedEntityCount, ^uint64(0))
		}
	}
}

// countOwner moves the loaded-entity count of an item's agent.
func countOwner(item *layout.RegistryItem, delta int64) {
	if owner := Owner(item); owner != nil {
		atomic.AddUint64(&owner.LoadedEntityCount, uint64(delta))
	}
}
