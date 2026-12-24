//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"fmt"
	"strings"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// NewBlackhole builds a blackhole module configuration in the agent's
// memory: a module header and nothing else, since the blackhole dataplane
// reads no configuration of its own.
func NewBlackhole(owner *agent.Agent, name string) (*layout.CpModule, error) {
	if err := CheckModuleNames("blackhole", name); err != nil {
		return nil, err
	}
	context := &owner.Agent.MemoryContext
	module := shmalloc.AllocNode[layout.CpModule](context, 0)
	if module == nil {
		return nil, fmt.Errorf("allocate blackhole module %q: %w", name, errAgentMemory)
	}
	if err := initModule(module, owner, "blackhole", name); err != nil {
		shmalloc.FreeNode(context, module, 0)
		return nil, err
	}
	return module, nil
}

// FreeBlackhole frees a blackhole module configuration no generation
// holds, as the C module frees do: cp_module_try_destroy, cp_module_fini,
// the block's free and agent_destroy_released.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeBlackhole(module *layout.CpModule) error {
	if err := TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	FiniModule(module)
	shmalloc.FreeNode(&owner.MemoryContext, module, 0)
	DestroyReleased(owner)
	return nil
}

// InitModule prepares the header every module configuration opens with,
// as cp_module_init does.
//
// The header names the dataplane module it configures and itself, and
// holds its own memory context under the agent's, the counters every
// module has and the link to the device named "". A type or name its
// field cannot hold whole is refused before the header is touched; a
// failed header is finalised again, its memory context unlinked from the
// agent's.
func InitModule(module *layout.CpModule, owner *agent.Agent, moduleType, name string) error {
	if err := CheckModuleNames(moduleType, name); err != nil {
		return err
	}
	return initModule(module, owner, moduleType, name)
}

// initModule prepares a module header of a type and name already
// checked.
func initModule(module *layout.CpModule, owner *agent.Agent, moduleType, name string) error {
	*module = layout.CpModule{}
	index, ok := lookupDataplaneModule(owner.Instance.Dp, moduleType)
	if !ok {
		return fmt.Errorf("%w: module type %q not found in dataplane config", ErrUnknownType, moduleType)
	}
	module.DpModuleIdx = index
	shm.CopyString(module.Type[:], moduleType)
	shm.CopyString(module.Name[:], name)

	initEntity(&module.Entity, owner, name)

	if err := initModuleCounters(module); err != nil {
		FiniModule(module)
		return err
	}
	return nil
}

// ErrInvalidName marks a type or name its field cannot hold whole.
var ErrInvalidName error = &refusal{"invalid name", ErrInvalidInput}

// nameField is a type or name given for a C character field of that
// size.
type nameField struct {
	Kind  string
	Value string
	Size  int
}

// checkNames refuses a type or name its field cannot hold whole.
//
// C would cut it short, and a NUL would end it early, so the entity would
// answer to another identity and a link would not find its own copy.
func checkNames(entity string, fields ...nameField) error {
	for _, field := range fields {
		if len(field.Value) >= field.Size {
			return fmt.Errorf(
				"%w: %s %s %q is longer than %d bytes",
				ErrInvalidName, entity, field.Kind, field.Value, field.Size-1,
			)
		}
		if strings.IndexByte(field.Value, 0) >= 0 {
			return fmt.Errorf("%w: %s %s %q contains a NUL byte", ErrInvalidName, entity, field.Kind, field.Value)
		}
	}
	return nil
}

// CheckModuleName validates the instance name before a typed builder
// allocates the root that supplies its registered type.
func CheckModuleName(name string) error {
	return checkNames("module", nameField{"name", name, len(layout.CpModule{}.Name)})
}

// CheckModuleNames refuses a module type or name its field cannot hold
// whole.
//
// A typed build checks them before it allocates its configuration, so a
// refused name leaves the agent untouched.
func CheckModuleNames(moduleType, name string) error {
	if err := checkNames("module", nameField{"type", moduleType, len(layout.CpModule{}.Type)}); err != nil {
		return err
	}
	return CheckModuleName(name)
}

// initModuleCounters registers the counters every module has and links
// the device named "".
func initModuleCounters(module *layout.CpModule) error {
	counterRegistryInit(&module.CounterRegistry, &module.Entity.MemoryContext)
	counters := []struct {
		Name string
		ID   *uint64
	}{
		{"rx", &module.RxCounterId},
		{"tx", &module.TxCounterId},
		{"drop", &module.DropCounterId},
		{"reschedule", &module.RescheduleCounterId},
	}
	for _, counter := range counters {
		id, err := RegisterCounter(&module.CounterRegistry, counter.Name, 2)
		*counter.ID = id
		if err != nil {
			return fmt.Errorf(
				"register %q counter for module %q: %w",
				counter.Name, shm.String(module.Name[:]), err,
			)
		}
	}
	// Forward and mirror let rules use any module counter name, including
	// "cycles". Reserve the first runtime registry for their timing.
	timing := &module.CounterRegistry
	switch shm.String(module.Type[:]) {
	case "forward", "mirror":
		var err error
		timing, _, err = ModuleCounterRegistry(module, "timing")
		if err != nil {
			return err
		}
	}
	if _, err := RegisterCounter(timing, "cycles", 2); err != nil {
		return fmt.Errorf("register cycles counter: %w", err)
	}
	_, err := linkDevice(module, "")
	return err
}

// FiniModule frees what a module header holds and unlinks its memory
// context from the agent's, as cp_module_fini does.
//
// A typed free or a failed typed build runs it once the module's own
// data is gone and before the module's block is returned to the agent.
func FiniModule(module *layout.CpModule) {
	context := &module.Entity.MemoryContext
	teardown.FiniCounterRegistry(&module.CounterRegistry)
	registries := runtimeRegistries(module)
	for idx := range registries {
		entry := registries[idx].Get()
		teardown.FiniCounterRegistry(&entry.Registry)
		shmalloc.FreeNode(context, entry, 0)
	}
	shmalloc.FreeArray(context, registries)
	module.RuntimeCounterRegistries.Set(nil)
	module.RuntimeCounterRegistryCount = 0

	shmalloc.FreeArray(context, registry.Slice(module.Devices.Get(), module.DeviceCount))
	module.Devices.Set(nil)
	module.DeviceCount = 0

	shmalloc.FreeArray(context, registry.Slice(module.Objects.Get(), module.ObjectCount))
	module.Objects.Set(nil)
	module.ObjectCount = 0

	finiEntity(&module.Entity)
}

// ModuleCounterRegistry returns the module's runtime counter registry of
// a tag and its index among the module's runtime registries, adding an
// empty one when missing, as cp_module_counter_registry does.
//
// Each registry lives in a block of its own, since it holds
// self-relative offsets, so adding one only moves the array of pointers
// to them; a failed addition leaves the array as it was. A tag its field
// cannot hold whole is refused before the module is touched.
func ModuleCounterRegistry(module *layout.CpModule, tag string) (*layout.CounterRegistry, uint64, error) {
	err := checkNames("counter registry", nameField{"tag", tag, len(layout.CpModuleCounterRegistry{}.Tag)})
	if err != nil {
		return nil, 0, err
	}
	registries := runtimeRegistries(module)
	for idx := range registries {
		if entry := registries[idx].Get(); shm.Equal(entry.Tag[:], tag) {
			return &entry.Registry, uint64(idx), nil
		}
	}

	context := &module.Entity.MemoryContext
	entry := newNode[layout.CpModuleCounterRegistry](context, 0)
	if entry == nil {
		return nil, 0, fmt.Errorf(
			"allocate counter registry %q of module %s:%s: %w",
			tag, shm.String(module.Type[:]), shm.String(module.Name[:]), errAgentMemory,
		)
	}
	shm.CopyString(entry.Tag[:], tag)
	counterRegistryInit(&entry.Registry, context)

	count := module.RuntimeCounterRegistryCount
	grown, ok := shmalloc.AllocArray[shm.Ptr[layout.CpModuleCounterRegistry]](context, count+1)
	if !ok {
		teardown.FiniCounterRegistry(&entry.Registry)
		shmalloc.FreeNode(context, entry, 0)
		return nil, 0, fmt.Errorf(
			"allocate counter registries of module %s:%s: %w",
			shm.String(module.Type[:]), shm.String(module.Name[:]), errAgentMemory,
		)
	}
	// A pointer is relative to its own place, so each is set anew.
	for idx := range registries {
		grown[idx].Set(registries[idx].Get())
	}
	grown[count].Set(entry)
	shmalloc.FreeArray(context, registries)
	module.RuntimeCounterRegistries.Set(&grown[0])
	module.RuntimeCounterRegistryCount = count + 1
	return &entry.Registry, count, nil
}

// chainRunningModule returns the name of the first chain of a function of
// a pipeline that an entry of a device of the generation runs and that
// runs the named module, with its function's and pipeline's names, and
// reports whether any does.
//
// It is the delete's side of the rule the contexts' build applies: a
// module gets an execution context exactly while a chain of a function of
// a pipeline a device runs names it, as every device of the generation
// builds its entries. The names compare as the chain's fields keep them,
// as the chain's context looks the module up. The report is separate
// from the names, as a chain's, a function's or a pipeline's name may be
// empty.
func chainRunningModule(gen *layout.CpConfigGen, moduleType, name string) (chain, function, pipeline string, ran bool) {
	typeKey := registry.FieldKey(moduleType, len(layout.CpChainModule{}.Type))
	nameKey := registry.FieldKey(name, len(layout.CpChainModule{}.Name))
	for _, item := range registry.Items(&gen.DeviceRegistry.EntityRegistry.Registry) {
		device := registry.Container[layout.CpDevice](item, 0)
		for _, entry := range []*layout.CpDeviceEntry{device.InputPipelines.Get(), device.OutputPipelines.Get()} {
			if entry == nil {
				continue
			}
			for _, named := range entry.Pipelines(int(entry.PipelineCount)) {
				runPipeline := registry.LookupPipeline(&gen.PipelineRegistry, shm.String(named.Name[:]))
				if runPipeline == nil {
					continue
				}
				for _, run := range runPipeline.Functions(int(runPipeline.Length)) {
					fn := registry.LookupFunction(&gen.FunctionRegistry, shm.String(run.Name[:]))
					if fn == nil {
						continue
					}
					// The chains are indexed, not copied by range: a
					// chain handle is self-relative, so it resolves only
					// from the function's own array.
					chains := fn.Chains(int(fn.ChainCount))
					for idx := range chains {
						cpChain := chains[idx].CpChain.Get()
						for _, chained := range cpChain.Modules(int(cpChain.Length)) {
							if shm.Equal(chained.Type[:], typeKey) && shm.Equal(chained.Name[:], nameKey) {
								return shm.String(cpChain.Name[:]), shm.String(fn.Name[:]), shm.String(runPipeline.Name[:]), true
							}
						}
					}
				}
			}
		}
	}
	return "", "", "", false
}

// lookupDataplaneModule returns the index of the dataplane's module type
// of that name.
func lookupDataplaneModule(dp *layout.DpConfig, name string) (uint64, bool) {
	for idx, module := range registry.Slice(dp.DpModules.Get(), dp.ModuleCount) {
		if shm.Equal(module.Name[:], name) {
			return uint64(idx), true
		}
	}
	return 0, false
}

// LinkDevice returns the index of the named device among the module's
// devices, appending it when missing, as cp_module_link_device does.
//
// The module's handler finds the device's targets at that index in its
// context. A name its field cannot hold whole is refused before the
// module is touched.
func LinkDevice(module *layout.CpModule, name string) (uint64, error) {
	if err := CheckDeviceName(name); err != nil {
		return 0, err
	}
	return linkDevice(module, name)
}

// CheckDeviceName refuses a device name a module's device link cannot hold
// whole.
//
// A typed build checks the devices it links before it allocates anything.
func CheckDeviceName(name string) error {
	return checkNames("device", nameField{"name", name, len(layout.CpModuleDevice{}.Name)})
}

// linkDevice is LinkDevice for a name already checked.
func linkDevice(module *layout.CpModule, name string) (uint64, error) {
	for idx, device := range registry.Slice(module.Devices.Get(), module.DeviceCount) {
		if shm.Equal(device.Name[:], registry.FieldKey(name, len(device.Name))) {
			return uint64(idx), nil
		}
	}
	context := &module.Entity.MemoryContext
	devices := registry.Slice(module.Devices.Get(), module.DeviceCount)
	grown, ok := shmalloc.AllocArray[layout.CpModuleDevice](context, module.DeviceCount+1)
	if !ok {
		return 0, fmt.Errorf("grow devices of module %q: %w", shm.String(module.Name[:]), errAgentMemory)
	}
	copy(grown, devices)
	shmalloc.FreeArray(context, devices)
	index := module.DeviceCount
	shm.CopyString(grown[index].Name[:], name)
	module.Devices.Set(&grown[0])
	module.DeviceCount++
	return index, nil
}
