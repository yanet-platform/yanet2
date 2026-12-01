//go:build linux && (amd64 || arm64)

// Package fwstatemapshm builds the fwstate maps in shared memory without
// cgo, as the fwstate map object api does, grows and reclaims their layer
// chains and reads their tables and stashes.
//
// A map is a published state object of one address family: its table of
// layers and a stash of sync records per worker, which ACL appends and
// fwstate configurations consume. All of it is charged to the object's own
// memory context.
package fwstatemapshm

import (
	"errors"
	"fmt"
	"iter"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

const (
	// DefaultIndexSize and DefaultExtraBucketCount size a layer whose
	// configuration leaves them zero.
	DefaultIndexSize        = 1 << 20
	DefaultExtraBucketCount = 1024

	// DefaultStashSize is the stash a map whose configuration leaves it
	// zero takes per worker, MinStashSize the smallest, one record, and
	// MaxStashSize the largest.
	DefaultStashSize = layout.FwstateStashDefaultSize
	MinStashSize     = layout.FwstateStashMinSize
	MaxStashSize     = layout.FwstateStashMaxSize

	// objectSize is the size of a map object of either family.
	objectSize = unsafe.Sizeof(mapObject{})
	slotSize   = unsafe.Sizeof(layout.FwstateStashSlot{})
	// cacheLine is the alignment and size granule of a stash block.
	cacheLine = 64
)

// mapObject is a map object of either family.
//
// The IPv4 and IPv6 objects share one layout: they differ only in the
// keys of their layers.
type mapObject = layout.FwstateMapV4Object

// ErrInvalidMap marks a map or layer the build cannot take.
var ErrInvalidMap = errors.New("invalid fwstate map")

// Kind is the address family of a map.
type Kind uint8

const (
	// KindV4 is a map of IPv4 states.
	KindV4 Kind = iota
	// KindV6 is a map of IPv6 states.
	KindV6
)

// String returns the family's short name.
func (m Kind) String() string {
	switch m {
	case KindV4:
		return "v4"
	case KindV6:
		return "v6"
	default:
		return "unknown"
	}
}

// ObjectType returns the object type a map of the family is published as.
func (m Kind) ObjectType() string {
	if m == KindV6 {
		return "fwstate_map_v6"
	}
	return "fwstate_map_v4"
}

// Config sizes a map's first layer and its per-worker stash.
type Config struct {
	// IndexSize and ExtraBucketCount size the layer; zero selects
	// DefaultIndexSize and DefaultExtraBucketCount.
	IndexSize        uint32
	ExtraBucketCount uint32
	// WorkerCount is how many workers the layer counts for and the stash
	// holds slots for.
	WorkerCount uint16
	// StashSize is each worker's stash in bytes; zero selects
	// DefaultStashSize.
	StashSize uint64
}

// Map is a map object the control plane built, which it owns until it
// frees it.
type Map struct {
	object *mapObject
	kind   Kind
	name   string
}

// NewMap builds a map of the family in the agent's memory, as
// _config_new and _create of the object api do: the object, then its
// stash, slot headers before each worker's buffer, then its first layer.
//
// A name its field cannot hold whole is refused as an invalid name, an
// unknown family, no workers, a stash size outside MinStashSize and
// MaxStashSize and a layer the table cannot take as an invalid map, all
// before anything is allocated. The stash blocks are zeroed and rounded
// up to the cache line. A later failure frees all the build took; an
// exhausted agent fails with the allocator's out-of-memory error.
func NewMap(owner *agent.Agent, name string, kind Kind, config Config) (_ *Map, err error) {
	if kind != KindV4 && kind != KindV6 {
		return nil, fmt.Errorf("%w: unknown family %d", ErrInvalidMap, kind)
	}
	objectType := kind.ObjectType()
	if err := cpconfig.CheckObjectNames(objectType, name); err != nil {
		return nil, err
	}
	if config.StashSize == 0 {
		config.StashSize = DefaultStashSize
	}
	if config.StashSize < MinStashSize || config.StashSize > MaxStashSize {
		return nil, fmt.Errorf(
			"%w: map %q: stash of %d bytes outside [%d, %d]",
			ErrInvalidMap, name, config.StashSize, MinStashSize, MaxStashSize,
		)
	}
	layer := layerConfig(kind, config.IndexSize, config.ExtraBucketCount, config.WorkerCount)
	if err := checkLayer(layer); err != nil {
		return nil, fmt.Errorf("map %q: %w", name, err)
	}

	agentContext := &owner.Agent.MemoryContext
	object := (*mapObject)(shmalloc.ContextAlloc(agentContext, objectSize))
	if object == nil {
		return nil, fmt.Errorf("allocate fwstate map %q: %w", name, shmalloc.ErrNoMemory)
	}
	*object = mapObject{}
	if err := cpconfig.InitObject(&object.CpObject, owner, objectType, name); err != nil {
		shmalloc.ContextFree(agentContext, unsafe.Pointer(object), objectSize)
		return nil, err
	}
	// No registry or generation has seen the object, so a failure destroys
	// it at once: every free of the walk is safe on a part left zeroed.
	defer func() {
		if err != nil {
			destroy(object)
		}
	}()

	if err := newStash(object, config.WorkerCount, config.StashSize); err != nil {
		return nil, fmt.Errorf("fwstate map %q: %w", name, err)
	}
	if err := statemap.InsertLayer(&object.Table, &object.CpObject.Entity.MemoryContext, layer); err != nil {
		return nil, fmt.Errorf("fwstate map %q: first layer: %w", name, err)
	}
	object.Generation++
	return &Map{object: object, kind: kind, name: name}, nil
}

// layerConfig returns the configuration of a layer of the family, with
// fwstate's defaults for the sizes left zero, as map_init_common_config
// and the family's key initialiser do.
//
// The seed is drawn from the system's entropy.
func layerConfig(kind Kind, index, extra uint32, workers uint16) statemap.Config {
	if index == 0 {
		index = DefaultIndexSize
	}
	if extra == 0 {
		extra = DefaultExtraBucketCount
	}
	config := statemap.Config{
		KeySize:              uint16(unsafe.Sizeof(layout.Fw4StateKey{})),
		ValueSize:            uint16(unsafe.Sizeof(layout.FwStateValue{})),
		WorkerCount:          workers,
		IndexSize:            index,
		ExtraBucketCount:     extra,
		HashFunction:         layout.FwmapHashFnv1a,
		KeyEqualFunction:     layout.FwmapKeyEqualFw4,
		RandFunction:         layout.FwmapRandSecure,
		CopyKeyFunction:      layout.FwmapCopyKeyFw4,
		UpdateValueFunction:  layout.FwmapUpdateValueFwstate,
		PromoteValueFunction: layout.FwmapPromoteValueFwstate,
	}
	if kind == KindV6 {
		config.KeySize = uint16(unsafe.Sizeof(layout.Fw6StateKey{}))
		config.KeyEqualFunction = layout.FwmapKeyEqualFw6
		config.CopyKeyFunction = layout.FwmapCopyKeyFw6
	}
	return config
}

// checkLayer refuses a layer the table cannot take as an invalid map.
func checkLayer(config statemap.Config) error {
	if err := statemap.CheckConfig(config); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMap, err)
	}
	return nil
}

// newStash allocates a stash of zeroed slot headers, one per worker, then
// each worker's zeroed buffer of size bytes, from the object's memory
// context, as map_stash_create does.
func newStash(object *mapObject, workers uint16, size uint64) error {
	context := &object.CpObject.Entity.MemoryContext
	slots := (*layout.FwstateStashSlot)(stashAlloc(context, slotSize*uintptr(workers)))
	if slots == nil {
		return fmt.Errorf("allocate %d stash slots: %w", workers, shmalloc.ErrNoMemory)
	}
	stash := &object.Stash
	stash.WorkerCount = workers
	stash.Size = size
	stash.Slots.Set(slots)
	for idx, slot := range stashSlots(stash) {
		buffer := (*byte)(stashAlloc(context, uintptr(size)))
		if buffer == nil {
			return fmt.Errorf("allocate the stash of worker %d: %w", idx, shmalloc.ErrNoMemory)
		}
		slot.Buffer.Set(buffer)
	}
	return nil
}

// stashSlots yields the stash's slot headers with their worker indices.
func stashSlots(stash *layout.FwstateStash) iter.Seq2[int, *layout.FwstateStashSlot] {
	return func(yield func(int, *layout.FwstateStashSlot) bool) {
		first := stash.Slots.Get()
		if first == nil {
			return
		}
		slots := unsafe.Slice(first, stash.WorkerCount)
		for idx := range slots {
			if !yield(idx, &slots[idx]) {
				return
			}
		}
	}
}

// stashAlloc returns size bytes rounded up to the cache line, zeroed, as
// fwstate_stash_zalloc does, or nil.
//
// A block is aligned to its size rounded up to a power of two, so a block
// of whole cache lines starts on one.
func stashAlloc(context *layout.MemoryContext, size uintptr) unsafe.Pointer {
	size = stashBlockSize(size)
	block := shmalloc.ContextAlloc(context, size)
	if block != nil {
		clear(unsafe.Slice((*byte)(block), size))
	}
	return block
}

// stashBlockSize returns size rounded up to the cache line.
func stashBlockSize(size uintptr) uintptr {
	return (size + cacheLine - 1) &^ (cacheLine - 1)
}

// Object returns the map's object, as an update publishes it.
func (m *Map) Object() *layout.CpObject {
	return &m.object.CpObject
}

// Name returns the map's name.
func (m *Map) Name() string {
	return m.name
}

// Kind returns the map's address family.
func (m *Map) Kind() Kind {
	return m.kind
}

// Table returns the map's table of layers.
func (m *Map) Table() *layout.Fwtable {
	return &m.object.Table
}

// Stash returns the map's per-worker stash.
func (m *Map) Stash() *layout.FwstateStash {
	return &m.object.Stash
}

// Generation returns how often the map's layer chain changed: it counts
// the build's first layer, each inserted layer and each unlink round.
func (m *Map) Generation() uint64 {
	return m.object.Generation
}

// InsertLayer prepends a new layer to the map's table as the one workers
// write to, as _insert_layer of the object api does.
//
// No workers and a layer the table cannot take are refused as an invalid
// map before anything is allocated; an exhausted object fails with the
// allocator's out-of-memory error. A failure leaves the chain as it was.
func (m *Map) InsertLayer(index, extra uint32, workers uint16) error {
	config := layerConfig(m.kind, index, extra, workers)
	if err := checkLayer(config); err != nil {
		return fmt.Errorf("fwstate map %q: %w", m.name, err)
	}
	if err := statemap.InsertLayer(&m.object.Table, &m.object.CpObject.Entity.MemoryContext, config); err != nil {
		return fmt.Errorf("fwstate map %q: insert a layer: %w", m.name, err)
	}
	m.object.Generation++
	return nil
}

// UnlinkStaleLayers moves the oldest layer behind the head to the stale
// chain when it expired by that time, as _unlink_stale_layers of the
// object api does, and counts the round in the generation.
//
// The layer stays allocated until FreeStaleLayers.
func (m *Map) UnlinkStaleLayers(now uint64) {
	statemap.UnlinkStale(&m.object.Table, now)
	m.object.Generation++
}

// FreeStaleLayers frees the layers UnlinkStaleLayers moved to the stale
// chain.
//
// It is safe only once every worker has run a generation published after
// the unlink.
func (m *Map) FreeStaleLayers() {
	statemap.FreeStale(&m.object.Table, &m.object.CpObject.Entity.MemoryContext)
}

// StaleLayerCount returns how many layers await their release.
func (m *Map) StaleLayerCount() uint32 {
	return statemap.StaleCount(&m.object.Table)
}

// HasReclaimable reports whether a reclamation round would do anything at
// that time.
func (m *Map) HasReclaimable(now uint64) bool {
	return statemap.HasReclaimable(&m.object.Table, now)
}

// Free frees a map no generation holds, as _config_free of the object api
// does.
//
// One a generation holds is refused as still referenced, nothing freed and
// the map usable for a retry. The release of the agent's hold reclaims the
// agent when a later attach superseded it during the free. A freed map is
// not freed again.
func (m *Map) Free() error {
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

// destroy frees a map object's stale chain, its head chain, its stash
// buffers and slot headers, its header and its block, as the object api's
// finalisation does.
//
// Every free is safe on a part left zeroed, so an object whose build
// failed part way takes the same walk.
func destroy(object *mapObject) {
	context := &object.CpObject.Entity.MemoryContext
	statemap.FreeStale(&object.Table, context)
	for layer := object.Table.Head.Get(); layer != nil; {
		next := layer.Next.Get()
		statemap.FreeLayer(context, layer)
		layer = next
	}
	object.Table.Head.Set(nil)

	stash := &object.Stash
	for _, slot := range stashSlots(stash) {
		if buffer := slot.Buffer.Get(); buffer != nil {
			shmalloc.ContextFree(context, unsafe.Pointer(buffer), stashBlockSize(uintptr(stash.Size)))
		}
	}
	if slots := stash.Slots.Get(); slots != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(slots), stashBlockSize(slotSize*uintptr(stash.WorkerCount)))
	}
	*stash = layout.FwstateStash{}

	owner := object.CpObject.Entity.Agent.Get()
	cpconfig.FiniObject(&object.CpObject)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(object), objectSize)
}

// stashSlot returns a worker's stash slot, or an invalid map error for a
// worker the stash has none for.
func stashSlot(stash *layout.FwstateStash, worker uint16) (*layout.FwstateStashSlot, error) {
	if worker >= stash.WorkerCount {
		return nil, fmt.Errorf("%w: worker %d of %d stash slots", ErrInvalidMap, worker, stash.WorkerCount)
	}
	return &unsafe.Slice(stash.Slots.Get(), stash.WorkerCount)[worker], nil
}

// recordAt returns the bytes of a record in a slot's buffer.
func recordAt(slot *layout.FwstateStashSlot, idx uint32) []byte {
	offset := uintptr(idx) * uintptr(layout.FwstateSyncRecordSize)
	return unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(slot.Buffer.Get()), offset)), layout.FwstateSyncRecordSize)
}
