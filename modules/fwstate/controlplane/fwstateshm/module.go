//go:build linux && (amd64 || arm64)

// Package fwstateshm builds fwstate module configurations in shared memory
// without cgo, as the fwstate module api did.
//
// A configuration holds the sync settings with its endpoint and listener
// arrays, a stash read position per dataplane worker, the ids of its
// counters and the indices of its links to the fwstate maps it inserts
// synced states into, which it names and never owns.
package fwstateshm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

const (
	moduleType   = "fwstate"
	configSize   = unsafe.Sizeof(layout.FwstateModuleConfig{})
	endpointSize = unsafe.Sizeof(layout.FwstateSyncEndpoint{})
	listenerSize = unsafe.Sizeof(layout.FwstateSyncListenEndpoint{})
	positionSize = unsafe.Sizeof(layout.FwstateStashPosition{})
	// cacheLine is the alignment and size granule of the read positions.
	cacheLine = 64
)

// ErrInvalidConfig marks a configuration the build cannot take.
var ErrInvalidConfig = errors.New("invalid fwstate configuration")

// counters are the counters a configuration registers, in its order, each
// of its values: packets and bytes, or packets alone.
var counters = []struct {
	Name string
	Size uint64
	ID   func(config *layout.FwstateModuleConfig) *uint64
}{
	{"fwstate_sync", 2, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncPacketsCounterId }},
	{"fwstate_passthrough", 2, func(config *layout.FwstateModuleConfig) *uint64 { return &config.PassthroughCounterId }},
	{"fwstate_sync_v4_inserted", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncV4InsertedCounterId }},
	{"fwstate_sync_v6_inserted", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncV6InsertedCounterId }},
	{"fwstate_sync_v4_insert_failed", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncV4InsertFailedCounterId }},
	{"fwstate_sync_v6_insert_failed", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncV6InsertFailedCounterId }},
	{"fwstate_sync_v4_suppressed", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncV4SuppressedCounterId }},
	{"fwstate_sync_v6_suppressed", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncV6SuppressedCounterId }},
	{"fwstate_external_dropped", 2, func(config *layout.FwstateModuleConfig) *uint64 { return &config.ExternalDroppedCounterId }},
	{"fwstate_internal_forwarded", 2, func(config *layout.FwstateModuleConfig) *uint64 { return &config.InternalForwardedCounterId }},
	{"fwstate_sync_alloc_failed", 1, func(config *layout.FwstateModuleConfig) *uint64 { return &config.SyncAllocFailedCounterId }},
}

// NewModule builds a fwstate configuration in the agent's memory, as the
// fwstate module api did.
//
// It installs the default sync settings, then the timeouts, suppression
// window and MTU of the given ones, if any; registers its counters;
// allocates a zeroed read position per dataplane worker; copies the
// endpoints, then the listeners, ports in network byte order; and links
// the IPv4 map, then the IPv6 one, each only when named. The names
// resolve when the configuration is published.
//
// A module or map name its field cannot hold whole is refused as an
// invalid name and a zero port as an invalid configuration, before
// anything is allocated. A later failure frees what the build took; an
// exhausted agent fails with the allocator's out-of-memory error.
func NewModule(owner *agent.Agent, name string, sync *SyncConfig, mapV4, mapV6 string) (_ *layout.CpModule, err error) {
	if err := checkConfig(name, sync, mapV4, mapV6); err != nil {
		return nil, err
	}

	agentContext := &owner.Agent.MemoryContext
	config := (*layout.FwstateModuleConfig)(shmalloc.ContextAlloc(agentContext, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate fwstate module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.FwstateModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(agentContext, unsafe.Pointer(config), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure
	// destroys it at once: every free of the walk is safe on a part left
	// zeroed.
	defer func() {
		if err != nil {
			destroy(config)
		}
	}()

	config.V4ObjectLinkIdx = layout.FwstateObjectLinkNone
	config.V6ObjectLinkIdx = layout.FwstateObjectLinkNone
	installSettings(&config.SyncConfig, sync)
	for _, counter := range counters {
		id, err := cpconfig.RegisterCounter(&config.CpModule.CounterRegistry, counter.Name, counter.Size)
		if err != nil {
			return nil, fmt.Errorf("fwstate module %q: register counter %q: %w", name, counter.Name, err)
		}
		*counter.ID(config) = id
	}
	if err := newPositions(config, owner.Instance.Dp.WorkerCount); err != nil {
		return nil, fmt.Errorf("fwstate module %q: %w", name, err)
	}
	if sync != nil {
		if err := copyEndpoints(config, sync); err != nil {
			return nil, fmt.Errorf("fwstate module %q: %w", name, err)
		}
	}
	links := []struct {
		Kind fwstatemapshm.Kind
		Name string
		Idx  *uint64
	}{
		{fwstatemapshm.KindV4, mapV4, &config.V4ObjectLinkIdx},
		{fwstatemapshm.KindV6, mapV6, &config.V6ObjectLinkIdx},
	}
	for _, link := range links {
		if link.Name == "" {
			continue
		}
		if *link.Idx, err = cpconfig.LinkObject(&config.CpModule, link.Kind.ObjectType(), link.Name); err != nil {
			return nil, fmt.Errorf("fwstate module %q: link map %q: %w", name, link.Name, err)
		}
	}
	return &config.CpModule, nil
}

// checkConfig refuses a module or map name its field cannot hold whole
// and a zero endpoint or listener port, before anything is allocated.
func checkConfig(name string, sync *SyncConfig, mapV4, mapV6 string) error {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return err
	}
	for _, link := range []struct {
		Kind fwstatemapshm.Kind
		Name string
	}{{fwstatemapshm.KindV4, mapV4}, {fwstatemapshm.KindV6, mapV6}} {
		if link.Name == "" {
			continue
		}
		if err := cpconfig.CheckLinkedObjectNames(link.Kind.ObjectType(), link.Name); err != nil {
			return err
		}
	}
	if sync == nil {
		return nil
	}
	for idx, endpoint := range sync.Endpoints {
		if endpoint.Port == 0 {
			return fmt.Errorf("%w: fwstate module %q: endpoint %d: zero port", ErrInvalidConfig, name, idx)
		}
	}
	for idx, listener := range sync.Listeners {
		if listener.Port == 0 {
			return fmt.Errorf("%w: fwstate module %q: listener %d: zero port", ErrInvalidConfig, name, idx)
		}
	}
	return nil
}

// installSettings installs the default sync settings, then the timeouts,
// suppression window and MTU of the given ones, if any.
func installSettings(settings *layout.FwstateSyncConfig, sync *SyncConfig) {
	defaults := DefaultSyncConfig()
	if sync == nil {
		sync = &defaults
	}
	*settings = layout.FwstateSyncConfig{
		Timeouts: layout.FwstateTimeouts{
			TcpSynAck: sync.TcpSynAck,
			TcpSyn:    sync.TcpSyn,
			TcpFin:    sync.TcpFin,
			Tcp:       sync.Tcp,
			Udp:       sync.Udp,
			Default:   sync.Default,
		},
		SyncSuppressTimeout: sync.SyncSuppressTimeout,
		SyncMtu:             sync.SyncMTU,
	}
}

// newPositions allocates one zeroed stash read position per dataplane
// worker from the module's memory context, none without workers.
func newPositions(config *layout.FwstateModuleConfig, workers uint64) error {
	if workers == 0 {
		return nil
	}
	size := positionsSize(workers)
	positions := (*layout.FwstateStashPosition)(shmalloc.ContextAlloc(&config.CpModule.Entity.MemoryContext, size))
	if positions == nil {
		return fmt.Errorf("allocate %d stash read positions: %w", workers, shmalloc.ErrNoMemory)
	}
	clear(unsafe.Slice((*byte)(unsafe.Pointer(positions)), size))
	config.WorkerCount = workers
	config.Positions.Set(positions)
	return nil
}

// positionsSize returns the bytes of the read positions of that many
// workers, rounded up to the cache line.
func positionsSize(workers uint64) uintptr {
	return (positionSize*uintptr(workers) + cacheLine - 1) &^ (cacheLine - 1)
}

// copyEndpoints copies the endpoints, then the listeners, into arrays of
// their exact size in the module's memory context.
func copyEndpoints(config *layout.FwstateModuleConfig, sync *SyncConfig) error {
	context := &config.CpModule.Entity.MemoryContext
	settings := &config.SyncConfig
	if count := len(sync.Endpoints); count > 0 {
		endpoints, ok := shmalloc.AllocArray[layout.FwstateSyncEndpoint](context, uint64(count))
		if !ok {
			return fmt.Errorf("allocate %d endpoints: %w", count, shmalloc.ErrNoMemory)
		}
		for idx, endpoint := range sync.Endpoints {
			endpoints[idx] = layout.FwstateSyncEndpoint{SrcAddr: endpoint.SrcAddr, DstAddr: endpoint.DstAddr, Port: networkOrder(endpoint.Port)}
		}
		settings.Endpoints.Set(&endpoints[0])
		settings.EndpointCount = uint32(count)
	}
	if count := len(sync.Listeners); count > 0 {
		listeners, ok := shmalloc.AllocArray[layout.FwstateSyncListenEndpoint](context, uint64(count))
		if !ok {
			return fmt.Errorf("allocate %d listeners: %w", count, shmalloc.ErrNoMemory)
		}
		for idx, listener := range sync.Listeners {
			listeners[idx] = layout.FwstateSyncListenEndpoint{DstAddr: listener.DstAddr, Port: networkOrder(listener.Port)}
		}
		settings.Listeners.Set(&listeners[0])
		settings.ListenerCount = uint32(count)
	}
	return nil
}

// networkOrder returns a port as a field holding it in network byte order
// reads.
func networkOrder(port uint16) uint16 {
	return binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, port))
}

// FreeModule frees a fwstate configuration no generation holds, as the
// fwstate module api did.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeModule(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroy(configOf(module))
	cpconfig.DestroyReleased(owner)
	return nil
}

// configOf returns the fwstate configuration a module header opens.
func configOf(module *layout.CpModule) *layout.FwstateModuleConfig {
	offset := unsafe.Offsetof(layout.FwstateModuleConfig{}.CpModule)
	return (*layout.FwstateModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// destroy frees a fwstate configuration's endpoints, listeners and read
// positions, its header and its block, as the module api's destroy did.
//
// Every free is safe on a part left zeroed, so a configuration whose
// build failed part way takes the same walk. The linked maps are not the
// configuration's.
func destroy(config *layout.FwstateModuleConfig) {
	context := &config.CpModule.Entity.MemoryContext
	settings := &config.SyncConfig
	shmalloc.ContextFree(context, unsafe.Pointer(settings.Endpoints.Get()), endpointSize*uintptr(settings.EndpointCount))
	shmalloc.ContextFree(context, unsafe.Pointer(settings.Listeners.Get()), listenerSize*uintptr(settings.ListenerCount))
	shmalloc.ContextFree(context, unsafe.Pointer(config.Positions.Get()), positionsSize(config.WorkerCount))
	config.Positions.Set(nil)
	config.WorkerCount = 0

	owner := config.CpModule.Entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}
