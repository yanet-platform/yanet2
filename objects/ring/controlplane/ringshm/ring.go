//go:build linux && (amd64 || arm64)

// Package ringshm builds the ring object in shared memory without cgo and
// reads its records.
//
// A ring object holds one record ring per dataplane worker: the worker's
// metadata, which the writer and the readers share, and its data area. The
// object is charged to its agent's memory context, its metadata array and
// data areas to the object's own.
package ringshm

import (
	"errors"
	"fmt"
	"math/bits"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

const (
	// ObjectType is the object type a ring is published as.
	ObjectType = "ring"

	// MaxNameLen is the size of an object name field, its terminating NUL
	// included, so the longest name is one byte shorter.
	MaxNameLen = len(layout.CpObject{}.Name)

	// DefaultPublishBatch is the publish batch a ring gets unless its
	// creator asks for another, and MaxPublishBatch the largest one.
	DefaultPublishBatch = uint32(layout.RingPublishBatchDefault)
	MaxPublishBatch     = uint32(layout.RingPublishBatchMax)

	// maxCapacity is the allocator's largest block, the largest data area.
	maxCapacity = uint32(layout.MemoryBlockAllocatorMaxSize)
	// maxWorkers is the largest worker count a ring's count field holds
	// short of its all-ones value.
	maxWorkers = 1<<16 - 2

	objectSize = unsafe.Sizeof(layout.RingObject{})
	workerSize = unsafe.Sizeof(layout.RingWorker{})
)

var (
	// ErrInvalidRing marks a capacity or publish batch a ring cannot have.
	ErrInvalidRing = errors.New("invalid ring")
	// ErrWorkerCount marks a dataplane whose worker count no ring can
	// serve.
	ErrWorkerCount = errors.New("dataplane worker count out of ring range")
)

// Ring is a ring object the control plane built, which it owns until it
// frees it.
type Ring struct {
	object *layout.RingObject
	name   string
}

// NewRing builds a ring of the name with one ring per dataplane worker,
// each of a data area of capacity bytes, whose writer publishes its
// records itself every publish batch records.
//
// An empty name or one its field cannot hold whole is refused as an
// invalid name; a capacity that is not a power of two from the record
// frame size up to the allocator's largest block and a publish batch
// outside 1 to MaxPublishBatch as an invalid ring; a dataplane of no
// workers or of more than a ring holds as a worker count refusal, all
// before anything is allocated. A later failure frees all the build took;
// an exhausted agent fails with the allocator's out-of-memory error.
func NewRing(owner *agent.Agent, name string, capacity, publishBatch uint32) (_ *Ring, err error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	if capacity < uint32(layout.RingRecordFrameSize) || bits.OnesCount32(capacity) != 1 || capacity > maxCapacity {
		return nil, fmt.Errorf(
			"%w: ring %q: capacity %d is not a power of two from %d to %d bytes",
			ErrInvalidRing, name, capacity, layout.RingRecordFrameSize, maxCapacity,
		)
	}
	if publishBatch == 0 || publishBatch > MaxPublishBatch {
		return nil, fmt.Errorf(
			"%w: ring %q: publish batch %d is not from 1 to %d records",
			ErrInvalidRing, name, publishBatch, MaxPublishBatch,
		)
	}
	workerCount := owner.Instance.Dp.WorkerCount
	if workerCount == 0 || workerCount > maxWorkers {
		return nil, fmt.Errorf("%w: ring %q: %d workers, not from 1 to %d", ErrWorkerCount, name, workerCount, maxWorkers)
	}

	agentContext := &owner.Agent.MemoryContext
	object := (*layout.RingObject)(shmalloc.ContextAlloc(agentContext, objectSize))
	if object == nil {
		return nil, fmt.Errorf("allocate ring %q: %w", name, shmalloc.ErrNoMemory)
	}
	*object = layout.RingObject{}
	if err := cpconfig.InitObject(&object.CpObject, owner, ObjectType, name); err != nil {
		shmalloc.ContextFree(agentContext, unsafe.Pointer(object), objectSize)
		return nil, err
	}
	// No registry or generation has seen the object, so a failure destroys
	// it at once: the walk frees only the data areas already taken.
	defer func() {
		if err != nil {
			destroy(object)
		}
	}()

	context := &object.CpObject.Entity.MemoryContext
	metadata := zeroed(context, workerSize*uintptr(workerCount))
	if metadata == nil {
		return nil, fmt.Errorf("allocate the metadata of ring %q for %d workers: %w", name, workerCount, shmalloc.ErrNoMemory)
	}
	object.Workers.Set((*layout.RingWorker)(metadata))
	object.WorkerCount = uint16(workerCount)
	object.Capacity = capacity
	array := workers(object)
	for idx := range array {
		worker := &array[idx]
		data := zeroed(context, uintptr(capacity))
		if data == nil {
			return nil, fmt.Errorf("allocate the data of ring %q for worker %d: %w", name, idx, shmalloc.ErrNoMemory)
		}
		initWorker(worker, capacity, publishBatch)
		worker.Local.Data.Set((*byte)(data))
	}
	object.PublishBatch = publishBatch
	return &Ring{object: object, name: name}, nil
}

// checkName refuses an empty name or one the object's name field cannot
// hold whole, so no two names can become one ring.
func checkName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: ring name is empty", cpconfig.ErrInvalidName)
	}
	return cpconfig.CheckObjectNames(ObjectType, name)
}

// zeroed allocates a block of that many bytes from the context and zeroes
// it, or returns nil.
func zeroed(context *layout.MemoryContext, size uintptr) unsafe.Pointer {
	block := shmalloc.ContextAlloc(context, size)
	if block != nil {
		clear(unsafe.Slice((*byte)(block), size))
	}
	return block
}

// initWorker sets up the empty ring of a zeroed worker, as
// ring_worker_init does.
//
// The eviction chunk is a sixteenth of the ring, at most 4 KiB, rounded
// down to the record alignment.
func initWorker(worker *layout.RingWorker, capacity, publishBatch uint32) {
	worker.Local.Size = capacity
	worker.Local.Mask = capacity - 1
	chunk := min(capacity/uint32(layout.RingEvictChunkShare), uint32(layout.RingEvictChunkMax))
	worker.Local.EvictChunk = chunk &^ 3
	worker.Local.PublishBatch = publishBatch
}

// workers returns a ring object's metadata array, empty before it is
// allocated.
func workers(object *layout.RingObject) []layout.RingWorker {
	first := object.Workers.Get()
	if first == nil {
		return nil
	}
	return unsafe.Slice(first, object.WorkerCount)
}

// Object returns the ring's object, as an update publishes it.
func (m *Ring) Object() *layout.CpObject {
	if m.object == nil {
		return nil
	}
	return &m.object.CpObject
}

// Name returns the ring's name.
func (m *Ring) Name() string {
	return m.name
}

// Capacity returns the size of each worker's data area in bytes, or zero
// once the ring is freed.
func (m *Ring) Capacity() uint32 {
	if m.object == nil {
		return 0
	}
	return m.object.Capacity
}

// PublishBatch returns how many records a writer commits before it
// publishes them itself, or zero once the ring is freed.
func (m *Ring) PublishBatch() uint32 {
	if m.object == nil {
		return 0
	}
	return m.object.PublishBatch
}

// Workers returns the metadata of each worker's ring, indexed by worker,
// or none once the ring is freed.
func (m *Ring) Workers() []layout.RingWorker {
	if m.object == nil {
		return nil
	}
	return workers(m.object)
}

// Free frees a ring no generation holds.
//
// One a generation holds is refused as still referenced, nothing freed and
// the ring usable for a retry. The release of the agent's hold reclaims
// the agent when a later attach superseded it during the free. A freed
// ring is not freed again.
func (m *Ring) Free() error {
	if m.object == nil {
		return nil
	}
	if err := cpconfig.TryDestroyObject(&m.object.CpObject); err != nil {
		return err
	}
	owner := m.object.CpObject.Entity.Agent.Get()
	destroy(m.object)
	cpconfig.DestroyReleased(owner)
	m.object = nil
	return nil
}

// destroy frees a ring object's data areas, its metadata array, its header
// and its block.
//
// Only the data areas taken are freed, so an object whose build failed
// part way takes the same walk.
func destroy(object *layout.RingObject) {
	context := &object.CpObject.Entity.MemoryContext
	if array := workers(object); array != nil {
		for idx := range array {
			if data := array[idx].Local.Data.Get(); data != nil {
				shmalloc.ContextFree(context, unsafe.Pointer(data), uintptr(object.Capacity))
			}
		}
		shmalloc.ContextFree(context, unsafe.Pointer(&array[0]), workerSize*uintptr(len(array)))
	}
	object.Workers.Set(nil)
	object.WorkerCount = 0

	owner := object.CpObject.Entity.Agent.Get()
	cpconfig.FiniObject(&object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
}

// Exists reports whether the generation the instance publishes now holds a
// ring of the name.
//
// A name no ring can have is never found. The answer is the one of a
// pinned snapshot: a concurrent update may publish or remove the ring
// right after.
func Exists(instance *zone.Instance, name string) (bool, error) {
	if checkName(name) != nil {
		return false, nil
	}
	generation, err := instance.Pin()
	if err != nil {
		return false, err
	}
	defer generation.Release()
	return generation.LookupObject(ObjectType, name) != nil, nil
}

// errFreed is returned by a read of a ring Free destroyed.
var errFreed = errors.New("ring object already freed")

// Sources returns the record source of each worker's ring, indexed by
// worker.
//
// A stream reading the ring opens its readers over these sources, from
// the write position. A freed ring has none.
func (m *Ring) Sources() ([]RecordSource, error) {
	if m.object == nil {
		return nil, errFreed
	}
	return Sources(&m.object.CpObject)
}

// OpenReaders opens one reader for each worker's ring, indexed by worker.
//
// Each reader starts at the oldest readable record of its ring and keeps
// its own read position, so a second call opens readers that do not
// affect the first ones. Every record a reader returns carries its
// worker index.
func (m *Ring) OpenReaders() ([]*Reader, error) {
	sources, err := m.Sources()
	if err != nil {
		return nil, err
	}
	readers := make([]*Reader, 0, len(sources))
	for idx, source := range sources {
		reader, err := NewReader(uint16(idx), m.object.Capacity, source)
		if err != nil {
			return nil, err
		}
		readers = append(readers, reader)
	}
	return readers, nil
}

// Sources returns the record source of each worker's ring of a ring
// object, as a generation publishes it, indexed by worker.
//
// A source loads the positions the writer publishes atomically and copies
// out of the worker's data area through the ring's mask. An object of no
// workers, or a worker without a data area, is refused.
func Sources(object *layout.CpObject) ([]RecordSource, error) {
	if object == nil {
		return nil, errFreed
	}
	array := workers(ringObject(object))
	if len(array) == 0 {
		return nil, errors.New("ring object has no worker rings")
	}
	sources := make([]RecordSource, 0, len(array))
	for idx := range array {
		worker := &array[idx]
		data := worker.Local.Data.Get()
		if data == nil {
			return nil, fmt.Errorf("worker %d has no data area", idx)
		}
		sources = append(sources, &shmSource{
			writeIdx:    &worker.Published.WriteIdx,
			readableIdx: &worker.Published.ReadableIdx,
			data:        unsafe.Slice(data, worker.Local.Size),
			mask:        uint64(worker.Local.Mask),
		})
	}
	return sources, nil
}

// ringObject returns the ring object an object header opens.
func ringObject(object *layout.CpObject) *layout.RingObject {
	offset := unsafe.Offsetof(layout.RingObject{}.CpObject)
	return (*layout.RingObject)(unsafe.Add(unsafe.Pointer(object), -int(offset)))
}
