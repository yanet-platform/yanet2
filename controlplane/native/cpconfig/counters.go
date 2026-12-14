//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unsafe"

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
		if uint64(index) >= counters.Count {
			return nil
		}
		return shm.Bytes(counters.Counter(uint64(index)).Name[:])
	}
}

func validCounterChunks(counters *layout.CounterRegistry) bool {
	return !counters.NameChunks.IsNil() && counters.NameChunkCount <= counters.NameChunkCapacity &&
		counters.NameChunkCapacity <= shmalloc.MaxSize/uint64(unsafe.Sizeof(shm.Ptr[layout.Counter]{}))
}

// counterLookup returns the index of the counter of that name, or the
// invalid index.
func counterLookup(counters *layout.CounterRegistry, name string) uint32 {
	if !validCounterChunks(counters) || counters.Count > counters.NameChunkCount*layout.CounterNameChunkLen || uint64(counters.StrIndex.Size) != counters.Count ||
		counters.Count > shmalloc.MaxSize/uint64(unsafe.Sizeof(layout.Counter{})) {
		return registry.Invalid
	}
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

// reserveCounterRange makes room for count names in all. It installs
// the new chunks and directory only after every allocation has
// succeeded, so a failed range leaves the registry intact.
func reserveCounterRange(counters *layout.CounterRegistry, count uint64) error {
	context := counters.MemoryContext.Get()
	have := counters.NameChunkCount
	need := (count + layout.CounterNameChunkLen - 1) / layout.CounterNameChunkLen
	fresh := make([][]layout.Counter, 0, max(need, have)-have)
	release := func() {
		for _, chunk := range fresh {
			shmalloc.FreeArray(context, chunk)
		}
	}
	for range max(need, have) - have {
		chunk, ok := shmalloc.AllocArray[layout.Counter](context, layout.CounterNameChunkLen)
		if !ok {
			release()
			return fmt.Errorf("allocate counter names: %w", shmalloc.ErrNoMemory)
		}
		fresh = append(fresh, chunk)
	}
	chunks := registry.Slice(counters.NameChunks.Get(), counters.NameChunkCapacity)
	var grown []shm.Ptr[layout.Counter]
	if need > counters.NameChunkCapacity {
		var ok bool
		grown, ok = shmalloc.AllocArray[shm.Ptr[layout.Counter]](context, max(counters.NameChunkCapacity*2, need))
		if !ok {
			release()
			return fmt.Errorf("allocate counter name directory: %w", shmalloc.ErrNoMemory)
		}
	}
	if !registry.StrReserve(&counters.StrIndex, count, counterNameSize, counterName(counters)) {
		shmalloc.FreeArray(context, grown)
		release()
		return fmt.Errorf("allocate counter index: %w", shmalloc.ErrNoMemory)
	}
	if grown != nil {
		for idx := range have {
			grown[idx].Set(chunks[idx].Get())
		}
		counters.NameChunks.Set(&grown[0])
		counters.NameChunkCapacity = uint64(len(grown))
		shmalloc.FreeArray(context, chunks)
		chunks = grown
	}
	for idx, chunk := range fresh {
		chunks[have+uint64(idx)].Set(&chunk[0])
	}
	counters.NameChunkCount += uint64(len(fresh))
	return nil
}

// ReserveCounters avoids repeated copying and rehashing while building a
// private registry. The normal growth rule still applies to carried names.
func ReserveCounters(counters *layout.CounterRegistry, count uint64) error {
	if count == 0 {
		return nil
	}
	const limit = shmalloc.MaxSize / uint64(unsafe.Sizeof(layout.Counter{}))
	if count > limit {
		return shmalloc.ErrNoMemory
	}
	return reserveCounterRange(counters, count)
}

// RegisterPairGroup appends a base pair and its slash-separated children
// to a reserved private registry. Discard the candidate on error.
func RegisterPairGroup(counters *layout.CounterRegistry, base []byte, suffixes []string) (uint64, error) {
	if err := CheckCounterName(string(base)); err != nil {
		return counterUnplaced, err
	}
	start := counters.Count
	capacity := counters.NameChunkCount * layout.CounterNameChunkLen
	if start != uint64(counters.StrIndex.Size) || start >= capacity ||
		uint64(len(suffixes)) >= capacity-start || !validCounterChunks(counters) {
		return counterUnplaced, fmt.Errorf("counter group %q not reserved", base)
	}
	end := start + 1 + uint64(len(suffixes))
	for idx := range end - start {
		counter := counters.Counter(start + idx)
		length := copy(counter.Name[:], base)
		if idx != 0 {
			suffix := suffixes[idx-1]
			if len(suffix) >= counterNameSize-length-1 || strings.IndexByte(suffix, 0) >= 0 {
				return counterUnplaced, fmt.Errorf("%w: invalid counter suffix for %q", ErrInvalidName, base)
			}
			counter.Name[length] = '/'
			length += 1 + copy(counter.Name[length+1:], suffix)
		}
		counter.Name[length] = 0
		counter.Size, counter.Offset, counter.Flags, counter.Age = 2, counterUnplaced, 0, 0
	}
	counters.Count = end
	if !registry.StrAppendGroup(&counters.StrIndex, base, end, counterName(counters)) {
		counters.Count = uint64(counters.StrIndex.Size)
		return counterUnplaced, fmt.Errorf("could not index distinct counter group %q", base)
	}
	return start, nil
}

// counterInsert adds a counter name to a registry, growing it as
// counter_registry_insert does, and returns its index.
func counterInsert(counters *layout.CounterRegistry, name string, size uint64, age uint32) (uint64, error) {
	if counters.Count/layout.CounterNameChunkLen == counters.NameChunkCount {
		if err := addCounterNameChunk(counters); err != nil {
			return counterUnplaced, err
		}
	}
	if !registry.StrReserve(&counters.StrIndex, counters.Count+1, counterNameSize, counterName(counters)) {
		return counterUnplaced, fmt.Errorf("index counter %q: %w", name, shmalloc.ErrNoMemory)
	}
	return placeCounter(counters, name, size, age), nil
}

// placeCounter appends a known-unique name after reservation.
func placeCounter(counters *layout.CounterRegistry, name string, size uint64, age uint32) uint64 {
	registry.StrPlace(&counters.StrIndex, name, counterNameSize, uint32(counters.Count))
	counter := counters.Counter(counters.Count)
	shm.CopyString(counter.Name[:], name)
	counter.Size = size
	counter.Age = age
	counter.Offset = counterUnplaced
	counter.Flags = 0
	counters.Count++
	return counters.Count - 1
}

// CheckCounterName refuses a counter name a counter registry cannot hold
// whole.
//
// A typed build checks the counters it registers before it allocates
// anything.
func CheckCounterName(name string) error {
	return checkNames("counter", nameField{"name", name, counterNameSize})
}

func checkCounter(name string, size uint64) error {
	switch {
	case size == 0:
		return fmt.Errorf("counter %q: zero size", name)
	case size > counterMaxSize:
		return fmt.Errorf("counter %q: size %d, at most %d", name, size, counterMaxSize)
	}
	return CheckCounterName(name)
}

// ManagePairs reserves private accounting words for the registered pairs.
// Call before linking. A managed module accounts for its own rx, tx and drop.
func ManagePairs(counters *layout.CounterRegistry) {
	for idx := range counters.Count {
		counter := counters.Counter(idx)
		if counter.Size == 2 {
			counter.Flags |= uint32(layout.CounterManagedPair)
		}
	}
}

// RegisterCounter registers a counter of that many values in a module's
// or an object's counter registry, as counter_registry_register does.
//
// It returns the counter's index. A name registered already restarts its
// age and returns its index, or is refused when its size differs.
func RegisterCounter(counters *layout.CounterRegistry, name string, size uint64) (uint64, error) {
	if err := checkCounter(name, size); err != nil {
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

// RegisterCounterRange registers independent counters with consecutive
// IDs and returns the first ID.
//
// Each name is the prefix followed by its zero-based decimal index in
// the range. An existing name rejects the entire range. An empty range
// returns the next ID without reserving any space.
func RegisterCounterRange(counters *layout.CounterRegistry, prefix string, count int, size uint64) (uint64, error) {
	base := counters.Count
	if count == 0 {
		return base, nil
	}
	const counterBytes = uint64(unsafe.Sizeof(layout.Counter{}))
	const maxCounters = shmalloc.MaxSize / counterBytes
	if count < 0 || base > maxCounters || uint64(count) > maxCounters-base {
		return counterUnplaced, fmt.Errorf("cannot add %d counters to %d existing counters", count, base)
	}
	if len(prefix) >= counterNameSize-len(strconv.Itoa(count-1)) {
		return counterUnplaced, fmt.Errorf("%w: counter range name exceeds %d bytes", ErrInvalidName, counterNameSize-1)
	}
	if err := checkCounter(prefix, size); err != nil {
		return counterUnplaced, err
	}
	var buffer [counterNameSize]byte
	start := buffer[:len(prefix)]
	copy(start, prefix)
	if err := checkCounterCollisions(counters, start, count); err != nil {
		return counterUnplaced, err
	}

	if err := reserveCounterRange(counters, base+uint64(count)); err != nil {
		return counterUnplaced, err
	}
	for idx := range count {
		name := strconv.AppendUint(start, uint64(idx), 10)
		placeCounter(counters, string(name), size, 0)
	}
	return base, nil
}

// checkCounterCollisions walks the smaller of the two sets of names.
func checkCounterCollisions(counters *layout.CounterRegistry, prefix []byte, count int) error {
	if counters.Count < uint64(count) {
		for idx := range counters.Count {
			name := shm.Bytes(counters.Counter(idx).Name[:])
			if suffix, ok := bytes.CutPrefix(name, prefix); ok && counterSuffixInRange(suffix, count) {
				return fmt.Errorf("counter %q already registered", name)
			}
		}
		return nil
	}
	for idx := range count {
		name := strconv.AppendUint(prefix, uint64(idx), 10)
		if counterLookup(counters, string(name)) != registry.Invalid {
			return fmt.Errorf("counter %q already registered", string(name))
		}
	}
	return nil
}

// counterSuffixInRange accepts only canonical decimal indices. Stopping
// at the registry limit bounds the arithmetic even on a long suffix.
func counterSuffixInRange(suffix []byte, count int) bool {
	if len(suffix) == 0 || len(suffix) > 1 && suffix[0] == '0' {
		return false
	}
	value := 0
	for _, digit := range suffix {
		if digit < '0' || digit > '9' {
			return false
		}
		value = value*10 + int(digit-'0')
		if value >= count {
			return false
		}
	}
	return true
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
