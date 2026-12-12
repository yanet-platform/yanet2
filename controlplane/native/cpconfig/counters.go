//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	// counterPoolSize is the number of counter value sizes a registry
	// pools (COUNTER_POOL_SIZE).
	counterPoolSize = len(layout.CounterRegistry{}.Counts)
	// counterMaxSize is the largest number of values one counter holds.
	counterMaxSize = 1 << (counterPoolSize - 1)
	// counterNameSize is the capacity of a counter name, counting its
	// terminating NUL (COUNTER_NAME_LEN).
	counterNameSize = len(layout.Counter{}.Name)
	// counterUnplaced is the value offset of a counter not linked yet.
	counterUnplaced = ^uint64(0)
)

var (
	// errAgentMemory reports that an agent's arenas have no room left.
	errAgentMemory = fmt.Errorf("agent memory: %w", shmalloc.ErrNoMemory)
	// errZoneMemory reports that the control-plane zone has no room left.
	errZoneMemory = fmt.Errorf("control-plane zone: %w", shmalloc.ErrNoMemory)
)

func counterRegistryInit(counters *layout.CounterRegistry, context *layout.MemoryContext) {
	counters.MemoryContext.Set(context)
	counters.Count = 0
	for idx := range counterPoolSize {
		counters.Counts[idx] = 0
		counters.FreeSlots[idx].Set(nil)
		counters.FreeCounts[idx] = 0
		counters.FreeCapacities[idx] = 0
	}
	counters.NameChunkCount = 0
	counters.NameChunkCapacity = 0
	counters.NameChunks.Set(nil)
	registry.StrInit(&counters.StrIndex, context)
}

// counterName returns the reader of a registry's names its string index
// compares keys with.
func counterName(counters *layout.CounterRegistry) func(index uint32) []byte {
	return func(index uint32) []byte {
		return shm.Bytes(counters.Counter(uint64(index)).Name[:])
	}
}

// counterLookup returns the index of the counter of that name, or the
// invalid index.
func counterLookup(counters *layout.CounterRegistry, name string) uint32 {
	return registry.StrLookup(&counters.StrIndex, name, counterNameSize, counterName(counters))
}

// addCounterNameChunk adds one name chunk, doubling the chunk directory
// when it is full; existing records never move.
func addCounterNameChunk(counters *layout.CounterRegistry) error {
	context := counters.MemoryContext.Get()
	chunk, ok := shmalloc.AllocArray[layout.Counter](context, layout.CounterNameChunkLen)
	if !ok {
		return fmt.Errorf("allocate counter names: %w", shmalloc.ErrNoMemory)
	}
	chunks := registry.Slice(counters.NameChunks.Get(), counters.NameChunkCapacity)
	count := counters.NameChunkCount
	if count == counters.NameChunkCapacity {
		capacity := max(counters.NameChunkCapacity*2, 1)
		grown, ok := shmalloc.AllocArray[shm.Ptr[layout.Counter]](context, capacity)
		if !ok {
			shmalloc.FreeArray(context, chunk)
			return fmt.Errorf("allocate counter name directory: %w", shmalloc.ErrNoMemory)
		}
		for idx := range count {
			grown[idx].Set(chunks[idx].Get())
		}
		counters.NameChunks.Set(&grown[0])
		counters.NameChunkCapacity = capacity
		shmalloc.FreeArray(context, chunks)
		chunks = grown
	}
	chunks[count].Set(&chunk[0])
	counters.NameChunkCount++
	return nil
}

// counterInsert adds a counter name to a registry, growing it as
// counter_registry_insert does, and returns its index.
func counterInsert(counters *layout.CounterRegistry, name string, size uint64, age uint32) (uint64, error) {
	if counters.Count/layout.CounterNameChunkLen == counters.NameChunkCount {
		if err := addCounterNameChunk(counters); err != nil {
			return counterUnplaced, err
		}
	}
	if !registry.StrInsert(&counters.StrIndex, name, counterNameSize, uint32(counters.Count), counterName(counters)) {
		return counterUnplaced, fmt.Errorf("index counter %q: %w", name, shmalloc.ErrNoMemory)
	}
	counter := counters.Counter(counters.Count)
	shm.CopyString(counter.Name[:], name)
	counter.Size = size
	counter.Age = age
	counter.Offset = counterUnplaced
	counter.Flags = 0
	counters.Count++
	return counters.Count - 1, nil
}

// CheckCounterName refuses a counter name a counter registry cannot hold
// whole.
//
// A typed build checks the counters it registers before it allocates
// anything.
func CheckCounterName(name string) error {
	return checkNames("counter", nameField{"name", name, counterNameSize})
}

// RegisterCounter registers a counter of that many values in a module's
// or an object's counter registry, as counter_registry_register does.
//
// It returns the counter's index. A name registered already restarts its
// age and returns its index, or is refused when its size differs.
func RegisterCounter(counters *layout.CounterRegistry, name string, size uint64) (uint64, error) {
	switch {
	case size == 0:
		return counterUnplaced, fmt.Errorf("counter %q: zero size", name)
	case size > counterMaxSize:
		return counterUnplaced, fmt.Errorf("counter %q: size %d, at most %d", name, size, counterMaxSize)
	}
	if err := CheckCounterName(name); err != nil {
		return counterUnplaced, err
	}
	if index := counterLookup(counters, name); index != registry.Invalid {
		counter := counters.Counter(uint64(index))
		// Registering a carried name again restarts its age.
		counter.Age = 0
		if counter.Size != size {
			return counterUnplaced, fmt.Errorf("counter %q: size %d, registered as %d", name, size, counter.Size)
		}
		return uint64(index), nil
	}
	return counterInsert(counters, name, size, 0)
}

// LookupCounter returns a counter's index, or the invalid counter id for
// an invalid or unregistered name.
//
// The caller keeps the owning configuration alive throughout lookup,
// either through its owning handle or by pinning the generation from
// which the registry was borrowed.
func LookupCounter(counters *layout.CounterRegistry, name string) uint64 {
	if CheckCounterName(name) != nil {
		return uint64(layout.CounterInvalid)
	}
	index := counterLookup(counters, name)
	if index == registry.Invalid {
		return uint64(layout.CounterInvalid)
	}
	return uint64(index)
}
