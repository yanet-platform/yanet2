//go:build linux && (amd64 || arm64)

package agent

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// ErrNotFound reports that no agent is attached under the requested name.
var ErrNotFound = errors.New("agent is not attached")

// ErrFailedPrecondition reports an agent without its own allocator.
var ErrFailedPrecondition = errors.New("agent draws memory from the controlplane pool and cannot be extended")

// ErrInvalidArgument reports an extension that cannot be represented.
var ErrInvalidArgument = errors.New("invalid agent extension")

// Extend grows the latest attachment under the requested name and returns
// its new limit.
//
// Lookup, growth and reclamation share the registry lock. A failed growth
// leaves the existing arenas intact and returns every new allocation.
// Sizes round up to allocator granularity; zero leaves the limit unchanged.
func Extend(instance *zone.Instance, name string, size uint64) (uint64, error) {
	if atomic.LoadUint64(&instance.Dp.ReadyMagic) != layout.DpConfigReadyMagic {
		return 0, fmt.Errorf("%w: instance %d", zone.ErrNotReady, instance.Index)
	}
	if strings.IndexByte(name, 0) >= 0 {
		return 0, fmt.Errorf("failed to extend agent %q: name contains NUL byte", name)
	}
	cp := instance.Cp
	shm.LockSpin(&cp.AgentLock.Locked)
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	defer teardown.SweepAgentsLocked(cp)

	agents := cp.AgentRegistry.Get()
	if agents != nil {
		for attached := range registry.Pointees(agents.Agents(int(agents.Count))) {
			if shm.Equal(attached.Name[:], name) {
				if err := extendLocked(cp, attached, size); err != nil {
					return 0, fmt.Errorf("extend agent %q: %w", name, err)
				}
				return atomic.LoadUint64(&attached.MemoryLimit), nil
			}
		}
	}
	return 0, ErrNotFound
}

// extendLocked reserves every new block before changing the live agent.
//
// The caller holds the registry lock throughout.
func extendLocked(cp *layout.CpConfig, attached *layout.Agent, size uint64) error {
	if attached.MemoryContext.BlockAllocator.Get() != &attached.BlockAllocator {
		return ErrFailedPrecondition
	}
	const padding = (1 << shmalloc.MinBits) - 1
	if size > math.MaxUint64-padding {
		return fmt.Errorf("%w: agent cannot grow by %d bytes", ErrInvalidArgument, size)
	}
	needed := (size + padding) &^ uint64(padding)
	if needed == 0 {
		return nil
	}
	if needed > math.MaxUint64-atomic.LoadUint64(&attached.MemoryLimit) {
		return fmt.Errorf("%w: agent memory limit would overflow", ErrInvalidArgument)
	}

	added := (needed-1)/shmalloc.MaxSize + 1
	count := attached.ArenaCount
	arenaSize := unsafe.Sizeof(layout.AgentArena{})
	if count > math.MaxUint64-added || count+added > math.MaxUint64/uint64(arenaSize) {
		return fmt.Errorf("%w: arena table size would overflow", ErrInvalidArgument)
	}
	tableSize := arenaSize * uintptr(count+added)
	table := zeroed(&cp.MemoryContext, tableSize)
	if table == nil {
		return fmt.Errorf("allocate arena table: %w", ErrNoMemory)
	}
	arenas := unsafe.Slice((*layout.AgentArena)(table), count+added)
	left := needed
	for offset := range added {
		idx := count + offset
		reserved := min(left, shmalloc.MaxSize)
		data := shmalloc.ContextAlloc(&cp.MemoryContext, uintptr(reserved))
		if data == nil {
			for previous := range offset {
				rollback := count + previous
				shmalloc.ContextFree(&cp.MemoryContext, unsafe.Pointer(arenas[rollback].Data.Get()), uintptr(arenas[rollback].Size))
			}
			shmalloc.ContextFree(&cp.MemoryContext, table, tableSize)
			return fmt.Errorf("allocate arena %d of %d: %w", offset+1, added, ErrNoMemory)
		}
		arenas[idx].Data.Set((*byte)(data))
		arenas[idx].Size = reserved
		left -= reserved
	}

	old := attached.Arenas.Get()
	previous := registry.Slice(old, count)
	for idx := range previous {
		arenas[idx].Data.Set(previous[idx].Data.Get())
		arenas[idx].Size = previous[idx].Size
	}
	attached.Arenas.Set(&arenas[0])
	attached.ArenaCount = count + added
	atomic.AddUint64(&attached.MemoryLimit, needed)
	for offset := range added {
		idx := count + offset
		shmalloc.PutArena(&attached.BlockAllocator, unsafe.Pointer(arenas[idx].Data.Get()), uintptr(arenas[idx].Size))
	}
	shmalloc.ContextFree(&cp.MemoryContext, unsafe.Pointer(old), arenaSize*uintptr(count))
	return nil
}
