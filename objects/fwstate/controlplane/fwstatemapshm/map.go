//go:build linux && (amd64 || arm64)

// Package fwstatemapshm builds the fwstate maps in shared memory without
// cgo, grows and reclaims their layer chains and reads their tables and
// stashes.
//
// A map of an address family is a published state object: its table of
// layers and a stash of sync records per worker, which ACL appends and
// fwstate configurations consume. A nat64 map holds the two session tables
// of one stateful NAT64 instance instead, keyed by the IPv6 and by the
// IPv4 side of its sessions. Everything but the object block is charged to
// the object's own memory context, the block to its agent's.
package fwstatemapshm

import (
	"errors"
	"fmt"
	"iter"
	"os"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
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

	// objectSize is the size of a map object of either family, and
	// nat64ObjectSize of a nat64 map object.
	objectSize      = unsafe.Sizeof(mapObject{})
	nat64ObjectSize = unsafe.Sizeof(layout.FwstateMapNat64Object{})
	slotSize        = unsafe.Sizeof(layout.FwstateStashSlot{})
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

// ErrNoFirewallState marks an operation of the firewall-state tables on a
// nat64 map, whose tables hold sessions instead.
var ErrNoFirewallState = errors.New("a nat64 map holds sessions, not firewall state")

// Kind is the kind of tables a map holds.
type Kind uint8

const (
	// KindV4 is a map of IPv4 states.
	KindV4 Kind = iota
	// KindV6 is a map of IPv6 states.
	KindV6
	// KindNAT64 is a map of the sessions of one stateful NAT64 instance.
	KindNAT64
)

// String returns the kind's short name.
func (m Kind) String() string {
	switch m {
	case KindV4:
		return "v4"
	case KindV6:
		return "v6"
	case KindNAT64:
		return "nat64"
	default:
		return "unknown"
	}
}

// ObjectType returns the object type a map of the kind is published as.
func (m Kind) ObjectType() string {
	switch m {
	case KindV6:
		return "fwstate_map_v6"
	case KindNAT64:
		return "nat64state_map"
	default:
		return "fwstate_map_v4"
	}
}

// Config sizes the first layer of each of a map's tables and its
// per-worker stash.
type Config struct {
	// IndexSize and ExtraBucketCount size the layers; zero selects
	// DefaultIndexSize and DefaultExtraBucketCount.
	IndexSize        uint32
	ExtraBucketCount uint32
	// WorkerCount is how many workers the layers count for and the stash
	// holds slots for.
	WorkerCount uint16
	// StashSize is each worker's stash in bytes; zero selects
	// DefaultStashSize.
	StashSize uint64
}

// Map is a map object the control plane built, which it owns until it
// frees it.
type Map struct {
	instance *zone.Instance
	views    statemap.Views
	// One of the two is set, by kind: the object of a map of an address
	// family, or of a nat64 map.
	object *mapObject
	nat64  *layout.FwstateMapNat64Object
	kind   Kind
	name   string
}

// cpObject returns the map's object header, as an update publishes it.
func (m *Map) cpObject() *layout.CpObject {
	if m.kind == KindNAT64 {
		return &m.nat64.CpObject
	}
	return &m.object.CpObject
}

// memoryContext returns the context the map's parts are charged to.
func (m *Map) memoryContext() *layout.MemoryContext {
	return &m.cpObject().Entity.MemoryContext
}

// tables returns the map's tables in their order: the one of an address
// family, the lan and the wan one of a nat64 map.
func (m *Map) tables() []*layout.Fwtable {
	if m.kind == KindNAT64 {
		return []*layout.Fwtable{&m.nat64.Lan, &m.nat64.Wan}
	}
	return []*layout.Fwtable{&m.object.Table}
}

// stash returns the map's per-worker stash.
func (m *Map) stash() *layout.FwstateStash {
	if m.kind == KindNAT64 {
		return &m.nat64.Stash
	}
	return &m.object.Stash
}

// block returns the map's object block and its size.
func (m *Map) block() (unsafe.Pointer, uintptr) {
	if m.kind == KindNAT64 {
		return unsafe.Pointer(m.nat64), nat64ObjectSize
	}
	return unsafe.Pointer(m.object), objectSize
}

// NewMap builds a map of the kind in the agent's memory: the object, then
// its stash, slot headers before each worker's buffer, then the first layer
// of each of its tables.
//
// A name its field cannot hold whole is refused as an invalid name, an
// unknown kind, no workers, a stash size outside MinStashSize and
// MaxStashSize and a layer the table cannot take as an invalid map, all
// before anything is allocated. The stash blocks are zeroed and rounded
// up to the cache line. A later failure frees all the build took; an
// exhausted agent fails with the allocator's out-of-memory error.
func NewMap(owner *agent.Agent, name string, kind Kind, config Config) (_ *Map, err error) {
	switch kind {
	case KindV4, KindV6, KindNAT64:
	default:
		return nil, fmt.Errorf("%w: unknown kind %d", ErrInvalidMap, kind)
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
	layers := layerConfigs(kind, config.IndexSize, config.ExtraBucketCount, config.WorkerCount)
	for _, layer := range layers {
		if err := checkLayer(layer); err != nil {
			return nil, fmt.Errorf("map %q: %w", name, err)
		}
	}

	agentContext := &owner.Agent.MemoryContext
	size := objectSizeOf(kind)
	allocated := shmalloc.ContextAlloc(agentContext, size)
	if allocated == nil {
		return nil, fmt.Errorf("allocate fwstate map %q: %w", name, shmalloc.ErrNoMemory)
	}
	m := &Map{instance: owner.Instance, kind: kind, name: name}
	switch kind {
	case KindNAT64:
		m.nat64 = (*layout.FwstateMapNat64Object)(allocated)
		*m.nat64 = layout.FwstateMapNat64Object{}
	default:
		m.object = (*mapObject)(allocated)
		*m.object = mapObject{}
	}
	if err := cpconfig.InitObject(m.cpObject(), owner, objectType, name); err != nil {
		shmalloc.ContextFree(agentContext, allocated, size)
		return nil, err
	}
	// No registry or generation has seen the object, so a failure destroys
	// it at once: every free of the walk is safe on a part left zeroed.
	defer func() {
		if err != nil {
			m.release()
		}
	}()

	if err := newStash(m.stash(), m.memoryContext(), config.WorkerCount, config.StashSize); err != nil {
		return nil, fmt.Errorf("fwstate map %q: %w", name, err)
	}
	for idx, table := range m.tables() {
		layers[idx].PageSize = m.cpObject().Entity.Vmaps.PageSize
		if err := statemap.InsertLayer(table, m.memoryContext(), layers[idx]); err != nil {
			return nil, fmt.Errorf("fwstate map %q: first layer: %w", name, err)
		}
	}
	// A fresh nat64 map rests at the stable even generation zero: its
	// counter is a seqlock, which a publication alone moves.
	if kind != KindNAT64 {
		atomic.AddUint64(&m.object.Generation, 1)
	}
	return m, nil
}

// objectSizeOf returns the size of the object block of a map of the kind.
func objectSizeOf(kind Kind) uintptr {
	if kind == KindNAT64 {
		return nat64ObjectSize
	}
	return objectSize
}

// layerConfigs returns the configurations of the layers of a map of the
// kind, one per table in their order.
func layerConfigs(kind Kind, index, extra uint32, workers uint16) []statemap.Config {
	switch kind {
	case KindNAT64:
		return []statemap.Config{
			nat64LayerConfig(true, index, extra, workers),
			nat64LayerConfig(false, index, extra, workers),
		}
	default:
		return []statemap.Config{layerConfig(kind, index, extra, workers)}
	}
}

// nat64LayerConfig returns the configuration of a layer of the lan table or
// of the wan one.
//
// The two tables share the session value and differ in their keys: the lan
// key names the IPv6 flow, the wan key the translated IPv4 one. The sizes
// left zero take the defaults, and the seed is drawn from the system's
// entropy.
func nat64LayerConfig(lan bool, index, extra uint32, workers uint16) statemap.Config {
	if index == 0 {
		index = DefaultIndexSize
	}
	if extra == 0 {
		extra = DefaultExtraBucketCount
	}
	config := statemap.Config{
		ValueSize:            uint16(unsafe.Sizeof(layout.Nat64stateValue{})),
		WorkerCount:          workers,
		IndexSize:            index,
		ExtraBucketCount:     extra,
		HashFunction:         layout.FwmapHashNat64stateLan,
		KeyEqualFunction:     layout.FwmapKeyEqualNat64stateLan,
		RandFunction:         layout.FwmapRandSecure,
		CopyKeyFunction:      layout.FwmapCopyKeyDefault,
		UpdateValueFunction:  layout.FwmapUpdateValueNat64state,
		PromoteValueFunction: layout.FwmapPromoteValueNat64state,
	}
	if lan {
		config.KeySize = uint16(unsafe.Sizeof(layout.Nat64stateLanKey{}))
		return config
	}
	config.KeySize = uint16(unsafe.Sizeof(layout.Nat64stateWanKey{}))
	config.HashFunction = layout.FwmapHashNat64stateWan
	config.KeyEqualFunction = layout.FwmapKeyEqualNat64stateWan
	return config
}

// layerConfig returns the configuration of a layer of the family, with
// fwstate's defaults for the sizes left zero and the family's key
// callbacks.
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
// each worker's zeroed buffer of size bytes, from the map's memory context.
func newStash(stash *layout.FwstateStash, context *layout.MemoryContext, workers uint16, size uint64) error {
	slots := (*layout.FwstateStashSlot)(stashAlloc(context, slotSize*uintptr(workers)))
	if slots == nil {
		return fmt.Errorf("allocate %d stash slots: %w", workers, shmalloc.ErrNoMemory)
	}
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

// stashAlloc returns size bytes rounded up to the cache line, zeroed, or
// nil.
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
	return m.cpObject()
}

// Name returns the map's name.
func (m *Map) Name() string {
	return m.name
}

// Kind returns the kind of tables the map holds.
func (m *Map) Kind() Kind {
	return m.kind
}

// Tables returns the map's tables in their order: the one of an address
// family, the lan and the wan one of a nat64 map.
func (m *Map) Tables() []*layout.Fwtable {
	return m.tables()
}

// Table returns the map's table of layers: of a nat64 map, its lan one.
func (m *Map) Table() *layout.Fwtable {
	return m.tables()[0]
}

// Stash returns the map's per-worker stash.
func (m *Map) Stash() *layout.FwstateStash {
	return m.stash()
}

// Generation returns the map's generation counter: of a map of an
// address family, how often its layer chain changed.
//
// It counts the build's first layer, each inserted layer and each unlink
// round. The counter of a nat64 map is a seqlock instead, which the build
// leaves at zero and every publication of its tables moves twice, once on
// either side. A reader samples it before and after a walk: the walk is
// stable when both samples are the same even value; an odd one, or a
// value that moved, has it read again.
func (m *Map) Generation() uint64 {
	if m.kind == KindNAT64 {
		return atomic.LoadUint64(&m.nat64.Generation)
	}
	return atomic.LoadUint64(&m.object.Generation)
}

// InsertLayer prepends a new layer to each of the map's tables as the one
// workers write to.
//
// No workers and a layer the table cannot take are refused as an invalid
// map before anything is allocated; an exhausted object fails with the
// allocator's out-of-memory error. A failure leaves the chains as they
// were.
func (m *Map) InsertLayer(index, extra uint32, workers uint16, options ...cpconfig.UpdateOption) error {
	configs := layerConfigs(m.kind, index, extra, workers)
	for _, config := range configs {
		if err := checkLayer(config); err != nil {
			return fmt.Errorf("fwstate map %q: %w", m.name, err)
		}
	}
	context := m.memoryContext()
	layers := make([]*layout.Fwmap, len(configs))
	free := func() {
		for _, layer := range layers {
			statemap.FreeLayer(context, layer)
		}
	}
	for idx, config := range configs {
		config.PageSize = m.cpObject().Entity.Vmaps.PageSize
		layer, err := statemap.NewLayer(context, config)
		if err != nil {
			free()
			return fmt.Errorf("fwstate map %q: insert a layer: %w", m.name, err)
		}
		layers[idx] = layer
	}

	if m.instance.Cp == nil {
		// Standalone tables have no worker contexts to refresh.
		finish := m.stage(layers)
		finish(true)
		return nil
	}
	stage := func() func(bool) { return m.stage(layers) }
	if err := cpconfig.RefreshObject(m.instance, m.cpObject(), stage, options...); err != nil {
		free()
		return fmt.Errorf("fwstate map %q: mount a layer: %w", m.name, err)
	}
	return nil
}

// stage exposes the new heads only to preparation. Until all workers switch,
// both contexts use the previous heads.
func (m *Map) stage(layers []*layout.Fwmap) func(bool) {
	tables := m.tables()
	for idx, table := range tables {
		layers[idx].Next.Set(table.Head.Get())
		table.Pending.Set(layers[idx])
	}
	return func(accepted bool) {
		for _, table := range tables {
			table.Pending.Set(nil)
		}
		if !accepted {
			return
		}
		if m.kind == KindNAT64 {
			atomic.AddUint64(&m.nat64.Generation, 1)
			defer atomic.AddUint64(&m.nat64.Generation, 1)
		}
		for idx, table := range tables {
			table.Head.Store(layers[idx])
		}
		if m.kind != KindNAT64 {
			atomic.AddUint64(&m.object.Generation, 1)
		}
	}
}

// UnlinkStaleLayers moves the oldest layer behind the head of each table
// to that table's stale chain when it expired by that time, and counts
// the round in the generation.
//
// Each layer stays allocated until FreeStaleLayers.
func (m *Map) UnlinkStaleLayers(now uint64) {
	// Keep the assigner's snapshot stable while moving the tail.
	if cp := m.instance.Cp; cp != nil {
		lock := shm.LockPid(&cp.ConfigLock, int32(os.Getpid()))
		defer lock.Unlock()
	}
	tables := m.tables()
	if m.kind == KindNAT64 {
		// The seqlock bracket of the round.
		atomic.AddUint64(&m.nat64.Generation, 1)
	}
	for _, table := range tables {
		statemap.UnlinkStale(table, now)
	}
	if m.kind == KindNAT64 {
		// The bracket closes unconditionally.
		//
		// A round that moved one table and not the other is exactly the
		// mixed state a reader discards on finding the counter moved.
		atomic.AddUint64(&m.nat64.Generation, 1)
		return
	}
	atomic.AddUint64(&m.object.Generation, 1)
}

// FreeStaleLayers frees the layers UnlinkStaleLayers moved to the stale
// chains.
//
// It is safe only once every worker has run a generation published after
// the unlink.
func (m *Map) FreeStaleLayers() {
	for _, table := range m.tables() {
		m.views.Release(table.Stale.Get())
		statemap.FreeStale(table, m.memoryContext())
	}
}

// StaleLayerCount returns how many layers await their release, every
// table of the map counted.
func (m *Map) StaleLayerCount() uint32 {
	var count uint32
	for _, table := range m.tables() {
		count += statemap.StaleCount(table)
	}
	return count
}

// HasReclaimable reports whether a reclamation round would do anything at
// that time.
func (m *Map) HasReclaimable(now uint64) bool {
	for _, table := range m.tables() {
		if statemap.HasReclaimable(table, now) {
			return true
		}
	}
	return false
}

// Free frees a map no generation holds.
//
// One a generation holds is refused as still referenced, nothing freed and
// the map usable for a retry. The release of the agent's hold reclaims the
// agent when a later attach superseded it during the free. A freed map is
// not freed again.
func (m *Map) Free() error {
	if m.object == nil && m.nat64 == nil {
		return nil
	}
	if err := cpconfig.TryDestroyObject(m.cpObject()); err != nil {
		return err
	}
	owner := m.cpObject().Entity.Agent.Get()
	m.release()
	cpconfig.DestroyReleased(owner)
	m.object, m.nat64 = nil, nil
	return nil
}

// release frees a map's stale chains, its head chains, its stash buffers
// and slot headers, its header and its block.
//
// Every free is safe on a part left zeroed, so a map whose build failed
// part way takes the same walk.
func (m *Map) release() {
	context := m.memoryContext()
	for _, table := range m.tables() {
		m.views.Release(table.Stale.Get())
		m.views.Release(table.Head.Get())
		statemap.FreeStale(table, context)
		for layer := table.Head.Get(); layer != nil; {
			next := layer.Next.Get()
			statemap.FreeLayer(context, layer)
			layer = next
		}
		table.Head.Set(nil)
	}

	stash := m.stash()
	for _, slot := range stashSlots(stash) {
		if buffer := slot.Buffer.Get(); buffer != nil {
			shmalloc.ContextFree(context, unsafe.Pointer(buffer), stashBlockSize(uintptr(stash.Size)))
		}
	}
	if slots := stash.Slots.Get(); slots != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(slots), stashBlockSize(slotSize*uintptr(stash.WorkerCount)))
	}
	*stash = layout.FwstateStash{}

	block, size := m.block()
	owner := m.cpObject().Entity.Agent.Get()
	cpconfig.FiniObject(m.cpObject())
	shmalloc.ContextFree(&owner.MemoryContext, block, size)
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
