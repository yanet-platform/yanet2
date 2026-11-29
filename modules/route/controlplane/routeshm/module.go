//go:build linux && (amd64 || arm64)

// Package routeshm builds route configurations in shared memory without
// cgo, and reads them back.
//
// A configuration is two entities published under one name: a module that
// links a route table object by that name, holds the device table the
// table's nexthops name devices by and counts what it forwards and drops,
// and the table object, prefix trees over route lists over nexthops, which
// a table update publishes alone.
package routeshm

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	moduleType = "route"
	moduleSize = unsafe.Sizeof(layout.RouteModuleConfig{})
	// counterSize is the count of values of every route counter: packets
	// and bytes.
	counterSize = 2
)

// ModuleCounters are the names of the counters every route module
// registers in its module counter registry, in registration order.
var ModuleCounters = []string{
	"route_forwarded_v4",
	"route_forwarded_v6",
	"route_drop_no_route_v4",
	"route_drop_no_route_v6",
	"route_drop_ttl_expired_v4",
	"route_drop_ttl_expired_v6",
	"route_drop_non_ip",
	"route_drop_empty_route_list_v4",
	"route_drop_empty_route_list_v6",
	"route_drop_device_unresolved_v4",
	"route_drop_device_unresolved_v6",
}

// moduleCounterIDs returns where a module keeps the index of each module
// counter, in the order of the module counters.
func moduleCounterIDs(config *layout.RouteModuleConfig) []*uint64 {
	return []*uint64{
		&config.CountersV4.Forwarded,
		&config.CountersV6.Forwarded,
		&config.CountersV4.DropNoRoute,
		&config.CountersV6.DropNoRoute,
		&config.CountersV4.DropTtlExpired,
		&config.CountersV6.DropTtlExpired,
		&config.DropNonIpCounterId,
		&config.CountersV4.DropEmptyRouteList,
		&config.CountersV6.DropEmptyRouteList,
		&config.CountersV4.DropDeviceUnresolved,
		&config.CountersV6.DropDeviceUnresolved,
	}
}

// NewModule builds a route module in the agent's memory, as
// route_module_config_new and the device links after it do, and returns
// it with its device table by index.
//
// The module links the route table object of its own name and registers
// the module counters, then links the devices in order; an empty name is
// the module's own any-device entry and is skipped, and a name linked
// already keeps its index. The module name, the linked object name and
// every device name are checked before anything is allocated: one its
// field cannot hold whole is refused as an invalid name. A later failure
// frees what the build took and unlinks its memory context; an exhausted
// agent fails with the allocator's out-of-memory error.
func NewModule(owner *agent.Agent, name string, devices []string) (_ *layout.CpModule, _ []string, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, nil, err
	}
	if err := cpconfig.CheckLinkedObjectNames(objectType, name); err != nil {
		return nil, nil, err
	}
	for _, device := range devices {
		if err := cpconfig.CheckDeviceName(device); err != nil {
			return nil, nil, fmt.Errorf("route module %q: %w", name, err)
		}
	}

	context := &owner.Agent.MemoryContext
	config := (*layout.RouteModuleConfig)(shmalloc.ContextAlloc(context, moduleSize))
	if config == nil {
		return nil, nil, fmt.Errorf("allocate route module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.RouteModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(config), moduleSize)
		return nil, nil, err
	}
	// No registry or generation has seen the module, so a failure
	// destroys it at once: every free of the walk is safe on a part the
	// build left zeroed.
	defer func() {
		if err != nil {
			destroyModule(config)
		}
	}()

	module := &config.CpModule
	if config.FibLinkIdx, err = cpconfig.LinkObject(module, objectType, name); err != nil {
		return nil, nil, fmt.Errorf("route module %q: link the table: %w", name, err)
	}
	ids := moduleCounterIDs(config)
	for idx, counter := range ModuleCounters {
		if *ids[idx], err = cpconfig.RegisterCounter(&module.CounterRegistry, counter, counterSize); err != nil {
			return nil, nil, fmt.Errorf("route module %q: register counter %q: %w", name, counter, err)
		}
	}
	for _, device := range devices {
		if device == "" {
			continue
		}
		if _, err := cpconfig.LinkDevice(module, device); err != nil {
			return nil, nil, fmt.Errorf("route module %q: link device %q: %w", name, device, err)
		}
	}
	return module, deviceTable(module), nil
}

// deviceTable returns the names of a module's devices by index, the index
// a table's nexthops name a device by.
func deviceTable(module *layout.CpModule) []string {
	linked := sliceOf(module.Devices.Get(), module.DeviceCount)
	devices := make([]string, len(linked))
	for idx := range linked {
		devices[idx] = shm.String(linked[idx].Name[:])
	}
	return devices
}

// sliceOf returns the count items of an array, none for a nil array.
func sliceOf[T any](first *T, count uint64) []T {
	if first == nil {
		return nil
	}
	return unsafe.Slice(first, count)
}

// FreeModule frees a route module no generation holds, as
// route_module_config_free does.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeModule(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroyModule(moduleOf(module))
	cpconfig.DestroyReleased(owner)
	return nil
}

// moduleOf returns the route module a module header opens.
func moduleOf(module *layout.CpModule) *layout.RouteModuleConfig {
	offset := unsafe.Offsetof(layout.RouteModuleConfig{}.CpModule)
	return (*layout.RouteModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroyModule frees a route module's header and its block, as
// route_module_config_destroy does.
func destroyModule(config *layout.RouteModuleConfig) {
	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), moduleSize)
}
