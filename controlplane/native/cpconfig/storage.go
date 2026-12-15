//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"encoding/binary"
	"fmt"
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

const (
	// counterPageSize is the size of one page of counter values.
	counterPageSize = uint64(unsafe.Sizeof(layout.CounterStoragePage{}))
	// counterStaggerUnit is the unit a pool of counter values is
	// staggered by inside its pages (COUNTER_STORAGE_LINE_SIZE).
	//
	// A property of what is stored rather than of the machine: C builds
	// storages on either cache line size and must place a counter
	// identically.
	counterStaggerUnit = uint64(64)
	// counterPageTail is the bytes at the end of a page no pool starts
	// its values in (COUNTER_STORAGE_PAGE_TAIL).
	//
	// A worker reaches the counters of an item in a row behind the handle
	// of the first, the six of each entry of a device from the first of
	// its pool, and the pages of a pool are separate blocks.
	counterPageTail = uint64(192)
	// maxTagCount is the number of tags a counter storage carries
	// (MAX_TAG_COUNT).
	maxTagCount = len(layout.CpCounterStorage{}.Tags)
	// storageRegistryPrealloc is the initial capacity of a worker's
	// counter storage registry (COUNTER_REGISTRY_PREALLOC).
	storageRegistryPrealloc = 8
	maxStorageCapacity      = shmalloc.MaxSize / uint64(unsafe.Sizeof(layout.CpCounterStorage{}))
)

// spawnStorage returns the worker's storage of a counter registry's
// values, as counter_storage_spawn does.
//
// It continues the storage the previous generation had at the same place:
// the registry that storage was built for shares it whole; another one
// shares its value pages and adds pages for counters beyond them. A
// registry of no counters takes no pages. A failed storage frees what it
// built.
func (m *build) spawnStorage(old *layout.CounterStorage, counters *layout.CounterRegistry) (*layout.CounterStorage, error) {
	if old != nil && old.Registry.Get() == counters {
		atomic.AddUint64(&old.Refcnt, 1)
		return old, nil
	}
	context := &m.cp.CounterStorageMemoryContext
	storage := newNode[layout.CounterStorage](context, 0)
	if storage == nil {
		return nil, fmt.Errorf("allocate storage: %w", errZoneMemory)
	}
	storage.MemoryContext.Set(context)
	storage.Registry.Set(counters)
	storage.Refcnt = 1
	// A registry of no counters gives the storage no value handles, so no
	// worker reaches a page through it: the storage takes no pages, and the
	// old storage's pages stay with the generations holding it.
	var lines [counterPoolSize]uint64
	if counters.Count > 0 {
		for pool := range storage.Pools {
			line, err := m.fillPool(storage, old, counters, pool)
			if err != nil {
				teardown.FreeCounterStorage(storage)
				return nil, err
			}
			lines[pool] = line
		}
	}

	handles, ok := allocArray[shm.Ptr[byte]](context, counters.Count, stale)
	if !ok {
		teardown.FreeCounterStorage(storage)
		return nil, fmt.Errorf("allocate value handles: %w", errZoneMemory)
	}
	for idx := range counters.Count {
		counter := counters.Counter(idx)
		pool := logUp(counterSlotWords(counter))
		blocks := registry.Slice(storage.Pools[pool].Blocks.Get(), storage.Pools[pool].BlockCount)
		// Behind the line its pool starts at, so a counter keeps its
		// address when another generation continues the pages.
		at := lines[pool] + counter.Offset
		page := blocks[at/counterPageSize].Get().Pages.Get()
		values := page.Values[at%counterPageSize/8:][:1<<pool]
		if counter.Flags&counterFlagClearSlot != 0 {
			// No published worker writes a released slot any more: the
			// new name starts from zero.
			// A pinned reader may still inspect the retired name.
			for word := range values {
				atomic.StoreUint64(&values[word], 0)
			}
		}
		handles[idx].Set(byteView(&values[0]))
	}
	if len(handles) > 0 {
		storage.CounterValueHandles.Set(&handles[0])
	}
	return storage, nil
}

// fillPool gives a fresh storage the value pages of one pool: those of
// the previous storage, shared, then new ones for counters beyond them
// and for the line its values start at.
//
// The pool holds each page as it takes it, so freeing the storage frees
// a pool filled part-way. The line is returned for the caller to place
// the counters by; a pool without pages starts at zero.
func (m *build) fillPool(storage, old *layout.CounterStorage, counters *layout.CounterRegistry, pool int) (uint64, error) {
	context := &m.cp.CounterStorageMemoryContext
	size := counters.Counts[pool] * (8 << pool)
	count := (size + counterPageSize - 1) / counterPageSize
	var shared []shm.Ptr[layout.CounterStorageBlock]
	if old != nil {
		shared = registry.Slice(old.Pools[pool].Blocks.Get(), old.Pools[pool].BlockCount)
		count = max(count, uint64(len(shared)))
	}
	blocks, ok := allocArray[shm.Ptr[layout.CounterStorageBlock]](context, count, zeroed)
	if !ok {
		return 0, fmt.Errorf("allocate page table of pool %d: %w", pool, errZoneMemory)
	}
	if count > 0 {
		storage.Pools[pool].Blocks.Set(&blocks[0])
	}
	storage.Pools[pool].BlockCount = count
	for idx := range shared {
		reused := shared[idx].Get()
		atomic.AddUint64(&reused.Refcnt, 1)
		blocks[idx].Set(reused)
	}
	for idx := len(shared); idx < len(blocks); idx++ {
		if err := newPage(context, blocks, idx, pool); err != nil {
			return 0, err
		}
	}
	if count == 0 {
		return 0, nil
	}
	line := poolLine(blocks[0].Get().Pages.Get(), pool)
	// The line pushes the last counter of the pool past the end the
	// unshifted values needed.
	spanned := (line + size + counterPageSize - 1) / counterPageSize
	if spanned <= count {
		return line, nil
	}
	grown, ok := allocArray[shm.Ptr[layout.CounterStorageBlock]](context, spanned, zeroed)
	if !ok {
		return 0, fmt.Errorf("grow page table of pool %d: %w", pool, errZoneMemory)
	}
	// A slot holds its distance from its own address, so a page the
	// table carries moves over by name while both tables exist: the new
	// slot is written from its own address and keeps naming the page.
	for idx := range blocks {
		grown[idx].Set(blocks[idx].Get())
	}
	shmalloc.FreeArray(context, blocks)
	blocks = grown
	storage.Pools[pool].Blocks.Set(&blocks[0])
	storage.Pools[pool].BlockCount = spanned
	for idx := int(count); idx < len(blocks); idx++ {
		if err := newPage(context, blocks, idx, pool); err != nil {
			return 0, err
		}
	}
	return line, nil
}

// newPage adds a fresh page to a pool's table, at the given block index.
func newPage(context *layout.MemoryContext, blocks []shm.Ptr[layout.CounterStorageBlock], idx, pool int) error {
	block := newNode[layout.CounterStorageBlock](context, 0)
	if block == nil {
		return fmt.Errorf("allocate page block of pool %d: %w", pool, errZoneMemory)
	}
	block.Refcnt = 1
	blocks[idx].Set(block)
	page := newNode[layout.CounterStoragePage](context, 0)
	if page == nil {
		return fmt.Errorf("allocate page of pool %d: %w", pool, errZoneMemory)
	}
	block.Pages.Set(page)
	return nil
}

// poolLine returns the byte offset a pool's values start at inside its
// first page.
//
// Every page is page-aligned, so pools that all started at offset zero
// would keep the first counters of every storage on one L1D set, and
// those are the counters a round writes. The line follows the page's own
// number: a storage that continues another generation's pages meets the
// same first page and places a carried counter where it was. The number
// repeats every 64 pages, so every process that builds over the same
// pages has to map them at the same offset within 256 KiB; a zone on
// huge pages is mapped at a multiple of 2 MiB. The line is a multiple of
// the pool's counter size, never smaller than the stagger unit, and
// never in the tail of the page: pages are separate blocks, so a counter
// that began in the last bytes of one would run into whatever follows
// it, and so would a row of counters read behind one handle. The last
// slots of the page fold back onto the ones before the tail, which keeps
// the line a function of the page's number alone.
func poolLine(first *layout.CounterStoragePage, pool int) uint64 {
	size := uint64(8 << pool)
	unit := max(size, counterStaggerUnit)
	number := uint64(uintptr(unsafe.Pointer(first)) / uintptr(counterPageSize))
	slots := counterPageSize / unit
	slot := number % slots
	if folded := counterPageTail / unit; slot >= slots-folded {
		slot -= folded
	}
	return slot * unit
}

// byteView views a counter value as the byte its handle points at.
func byteView(value *uint64) *byte {
	return (*byte)(unsafe.Pointer(value))
}

// CounterValue checks the cached handle against the pinned storage's page.
func CounterValue(storage *layout.CounterStorage, index uint64) *byte {
	counters := storage.Registry.Get()
	if counters == nil || index >= counters.Count || counters.Count > counters.NameChunkCount*layout.CounterNameChunkLen ||
		!validCounterChunks(counters) || storage.CounterValueHandles.IsNil() {
		return nil
	}
	counter := counters.Counter(index)
	power := logUp(counterSlotWords(counter))
	if power >= len(storage.Pools) || counter.Offset%(8<<power) != 0 {
		return nil
	}
	pool := &storage.Pools[power]
	if pool.BlockCount == 0 || pool.Blocks.IsNil() || pool.BlockCount > shmalloc.MaxSize/8 {
		return nil
	}
	blocks := registry.Slice(pool.Blocks.Get(), pool.BlockCount)
	first := blocks[0].Get()
	if first == nil || first.Pages.IsNil() {
		return nil
	}
	at := poolLine(first.Pages.Get(), power) + counter.Offset
	idx := at / counterPageSize
	if at < counter.Offset || idx >= pool.BlockCount {
		return nil
	}
	block := blocks[idx].Get()
	if block == nil || block.Pages.IsNil() {
		return nil
	}
	value := byteView(&block.Pages.Get().Values[at%counterPageSize/8])
	if registry.Slice(storage.CounterValueHandles.Get(), counters.Count)[index].Get() != value {
		return nil
	}
	return value
}

func storageItems(storages *layout.CpConfigCounterStorageRegistry) []layout.CpCounterStorage {
	return registry.Slice(storages.Items.Get(), storages.Capacity)
}

// initStorages prepares a worker's counter storage registry, as
// cp_config_counter_storage_registry_init does.
func (m *build) initStorages(storages *layout.CpConfigCounterStorageRegistry) error {
	context := &m.cp.MemoryContext
	items, ok := allocArray[layout.CpCounterStorage](context, storageRegistryPrealloc, stale)
	if !ok {
		return fmt.Errorf("allocate counter storage registry: %w", errZoneMemory)
	}
	if !registry.IndexInit(&storages.TagIndex, context, storageRegistryPrealloc) {
		shmalloc.FreeArray(context, items)
		return fmt.Errorf("allocate counter storage index: %w", errZoneMemory)
	}
	storages.Items.Set(&items[0])
	storages.Capacity = storageRegistryPrealloc
	storages.Count = 0
	storages.MemoryContext.Set(context)
	return nil
}

// storageIndex returns the index of the storage registered under exactly
// the tags, or registry.Invalid.
func storageIndex(storages *layout.CpConfigCounterStorageRegistry, tags *tagSet, hash uint32) uint32 {
	items := storageItems(storages)
	return registry.IndexLookup(&storages.TagIndex, hash, func(value uint32) bool {
		return uint64(value) < storages.Count && tags.Equal(&items[value])
	})
}

// LookupModuleStorage borrows the storage for one position on a pinned worker.
func LookupModuleStorage(worker *layout.ConfigGenEctx, position zone.ModulePosition) *layout.CpCounterStorage {
	item := lookupStorage(worker, moduleTags(modulePathTags(
		position.Device, position.Pipeline, position.Function, position.Chain, position.ModuleType, position.ModuleName,
	)))
	if item == nil || item.PositionContext.IsNil() || item.Storage.IsNil() {
		return nil
	}
	view := item.PositionContext.Get()
	module := view.CpModule.Get()
	if view.ConfigGenEctx.Get() != worker || view.CounterStorage.Get() != item.Storage.Get() ||
		module == nil || item.Storage.Get().Registry.Get() != &module.CounterRegistry ||
		!shm.Equal(module.Type[:], position.ModuleType) || !shm.Equal(module.Name[:], position.ModuleName) {
		return nil
	}
	return item
}

// LookupObjectStorage borrows the storage for a named object on a pinned worker.
func LookupObjectStorage(worker *layout.ConfigGenEctx, objectType, name string) *layout.CounterStorage {
	item := lookupStorage(worker, objectTags(objectType, name))
	if item == nil || worker.Objects.IsNil() || worker.CpConfigGen.IsNil() {
		return nil
	}
	gen := worker.CpConfigGen.Get()
	idx, found := registry.LookupObjectIndex(&gen.ObjectRegistry, objectType, name)
	if !found || idx >= worker.ObjectCount || gen.ConfigGenEctxs.IsNil() ||
		worker.ObjectCount != gen.ObjectRegistry.EntityRegistry.Registry.Capacity {
		return nil
	}
	// The label lookup and the worker's execution context must identify one storage.
	view := registry.Slice(worker.Objects.Get(), worker.ObjectCount)[idx].Get()
	if view == nil || view.WorkerIdx >= gen.ConfigGenEctxCount ||
		registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)[view.WorkerIdx].Get() != worker ||
		view.CpObject.Get() != registry.Container[layout.CpObject](registry.Item(&gen.ObjectRegistry.EntityRegistry.Registry, idx), 0) ||
		view.CounterStorage.Get() != item.Storage.Get() {
		return nil
	}
	return view.CounterStorage.Get()
}

func validStorages(registered *layout.CpConfigCounterStorageRegistry) bool {
	return registered != nil && !registered.Items.IsNil() && registered.Count <= registered.Capacity &&
		registered.Capacity >= storageRegistryPrealloc && registered.Capacity <= maxStorageCapacity &&
		registered.Capacity&(registered.Capacity-1) == 0 && !registered.TagIndex.Entries.IsNil() &&
		uint64(registered.TagIndex.Capacity) == registered.Capacity && uint64(registered.TagIndex.Count) == registered.Count
}

func lookupStorage(worker *layout.ConfigGenEctx, tags tagSet) *layout.CpCounterStorage {
	if worker == nil {
		return nil
	}
	registered := worker.CounterStorageRegistry.Get()
	if !validStorages(registered) {
		return nil
	}
	index := storageIndex(registered, &tags, tags.Hash())
	if uint64(index) >= registered.Count {
		return nil
	}
	return &storageItems(registered)[index]
}

// Keep indices rather than pointers: a later registration may grow the array.
func (m *build) trackPosition(view *layout.ModuleEctx, tags tagSet) {
	storages := m.tree.CounterStorageRegistry.Get()
	idx := storages.Count - 1
	item := &storageItems(storages)[idx]
	item.PositionContext.Set(view)
	if m.worker == 0 {
		counters := &view.CpModule.Get().CounterRegistry
		m.modulePositions[counters] = append(m.modulePositions[counters], idx)
	}
	if m.worker >= m.old.ConfigGenEctxCount || m.old.ConfigGenEctxCount != m.dp.WorkerCount {
		return
	}
	root := registry.Slice(m.old.ConfigGenEctxs.Get(), m.old.ConfigGenEctxCount)[m.worker].Get()
	if prior := lookupStorage(root, tags); prior != nil {
		item.PositionEpoch, item.PositionCount = prior.PositionEpoch, prior.PositionCount
	}
}

// Every worker builds the same topology in the same order. Only the first
// needs the reverse index. A broken predecessor on any worker ends the period.
func (m *build) finishPositions(roots []shm.Ptr[layout.ConfigGenEctx]) {
	first := roots[0].Get().CounterStorageRegistry.Get()
	items := storageItems(first)
	for _, indices := range m.modulePositions {
		epoch := items[indices[0]].PositionEpoch
		count := uint64(len(indices))
		for idx := range roots {
			worker := storageItems(roots[idx].Get().CounterStorageRegistry.Get())
			for _, position := range indices {
				item := &worker[position]
				if item.PositionCount != count || item.PositionEpoch != epoch || epoch == 0 || (m.old.CounterEpochsExhausted == 0 && epoch > m.old.Gen) {
					epoch = m.gen.Gen
					if m.gen.CounterEpochsExhausted != 0 {
						epoch = 0
					}
				}
			}
		}
		for idx := range roots {
			worker := storageItems(roots[idx].Get().CounterStorageRegistry.Get())
			for _, position := range indices {
				worker[position].PositionEpoch, worker[position].PositionCount = epoch, count
			}
		}
		for _, idx := range indices {
			position := modulePosition(&items[idx])
			bucket := &items[registry.ModuleKeyHash(position.ModuleType, position.ModuleName)%first.Count]
			items[idx].PositionNext = bucket.PositionBucket
			bucket.PositionBucket = uint32(idx + 1)
		}
	}
}

// The seven module tags are sorted by key before registration.
func modulePosition(item *layout.CpCounterStorage) zone.ModulePosition {
	tags := &item.Tags
	return zone.ModulePosition{
		Chain: shm.String(tags[0].Value[:]), Device: shm.String(tags[1].Value[:]),
		Function: shm.String(tags[2].Value[:]), ModuleName: shm.String(tags[4].Value[:]),
		ModuleType: shm.String(tags[5].Value[:]), Pipeline: shm.String(tags[6].Value[:]),
	}
}

// Charge sparse slots too, before constructing a slice from retained counts.
func positionNodes[T any](slots []shm.Ptr[T], count uint64, left *uint64) []shm.Ptr[T] {
	if count == 0 {
		return nil
	}
	if uint64(len(slots)) != count || count >= *left {
		*left = 0
		return nil
	}
	*left -= count
	return slots
}

func checkWorkerPaths(root *layout.ConfigGenEctx, kind string, paths map[zone.ModulePosition]bool, left *uint64) bool {
	for device := range registry.Pointees(positionNodes(registry.Slice(root.DevicePtrs.Get(), root.DeviceCount), root.DeviceCount, left)) {
		if device.CpDevice.IsNil() {
			return false
		}
		path := zone.ModulePosition{Device: shm.String(device.CpDevice.Get().Name[:]), ModuleType: kind}
		for _, entry := range []*layout.DeviceEntryEctx{device.InputPipelines.Get(), device.OutputPipelines.Get()} {
			if entry == nil {
				return false
			}
			for pipeline := range registry.Pointees(positionNodes(registry.EntryPipelines(entry), entry.PipelineCount, left)) {
				if pipeline.CpPipeline.IsNil() {
					return false
				}
				path.Pipeline = shm.String(pipeline.CpPipeline.Get().Name[:])
				for function := range registry.Pointees(positionNodes(registry.PipelineFunctions(pipeline), pipeline.Length, left)) {
					if function.CpFunction.IsNil() {
						return false
					}
					path.Function = shm.String(function.CpFunction.Get().Name[:])
					for chain := range registry.Pointees(positionNodes(registry.FunctionChains(function), function.ChainCount, left)) {
						if chain.CpChain.IsNil() {
							return false
						}
						path.Chain = shm.String(chain.CpChain.Get().Name[:])
						for module := range registry.Pointees(positionNodes(registry.ChainModules(chain), chain.Length, left)) {
							cfg := module.CpModule.Get()
							if cfg == nil {
								return false
							}
							if !shm.Equal(cfg.Type[:], kind) {
								continue
							}
							path.ModuleName = shm.String(cfg.Name[:])
							item := LookupModuleStorage(root, path)
							if !paths[path] || item == nil || item.PositionContext.Get() != module {
								return false
							}
							paths[path] = false
						}
					}
				}
			}
		}
	}
	for path, missing := range paths {
		if missing {
			return false
		}
		paths[path] = true
	}
	return *left != 0
}

// CheckModulePositions verifies the reverse index once at takeover, outside the status page budget.
func CheckModulePositions(generation *zone.Generation, moduleType string) bool {
	if generation.Gen == nil {
		return true
	}
	if generation.Gen.ConfigGenEctxCount == 0 {
		if !generation.Gen.ConfigGenEctxs.IsNil() {
			return false
		}
		for range generation.ModulePositions(moduleType) {
			return false
		}
		return true
	}
	config := generation.Gen.DpConfig.Get()
	if config == nil || generation.Gen.ConfigGenEctxCount != config.WorkerCount || generation.Gen.ConfigGenEctxs.IsNil() {
		return false
	}
	roots := registry.Slice(generation.Gen.ConfigGenEctxs.Get(), config.WorkerCount)
	workers := map[*layout.ConfigGenEctx]bool{}
	for idx := range roots {
		root := roots[idx].Get()
		if root == nil || workers[root] || root.CpConfigGen.Get() != generation.Gen || !validStorages(root.CounterStorageRegistry.Get()) {
			return false
		}
		workers[root] = true
	}
	storages := roots[0].Get().CounterStorageRegistry.Get()
	items := storageItems(storages)[:storages.Count]
	seen := make([]bool, len(items))
	indexed := map[zone.ModulePosition]bool{}
	for bucket := range items {
		for link := items[bucket].PositionBucket; link != 0; {
			if uint64(link) > storages.Count || seen[link-1] {
				return false
			}
			seen[link-1] = true
			item := &items[link-1]
			position := modulePosition(item)
			if item.TagCount != 7 || !shm.Equal(item.Tags[3].Value[:], "module") ||
				registry.ModuleKeyHash(position.ModuleType, position.ModuleName)%storages.Count != uint64(bucket) {
				return false
			}
			if position.ModuleType == moduleType {
				tags := moduleTags(modulePathTags(position.Device, position.Pipeline, position.Function, position.Chain, position.ModuleType, position.ModuleName))
				if _, duplicate := indexed[position]; duplicate || !tags.Equal(item) {
					return false
				}
				indexed[position] = true
			}
			link = item.PositionNext
		}
	}
	// One shared traversal budget, with zero reserved for an invalid array.
	left := uint64(1<<24 + 1)
	for worker := range workers {
		if !checkWorkerPaths(worker, moduleType, indexed, &left) {
			return false
		}
	}
	// Consume every full path exactly once, including colliding module names.
	for position := range generation.ModulePositions(moduleType) {
		if _, ok := indexed[position]; !ok {
			return false
		}
		delete(indexed, position)
	}
	return len(indexed) == 0
}

// ModulePositions returns the indexed contributors for one pinned module.
func ModulePositions(generation *zone.Generation, moduleType, name string) ([]zone.ModulePosition, bool) {
	return BoundedModulePositions(generation, moduleType, name, ^uint64(0), false)
}

// BoundedModulePositions charges collisions and negative lookups to the probe limit.
// Callers interested only in participation can stop at the first exact match.
func BoundedModulePositions(generation *zone.Generation, moduleType, name string, probes uint64, firstOnly bool) ([]zone.ModulePosition, bool) {
	return scanModulePositions(generation, moduleType, name, probes, firstOnly, true)
}

// ModuleParticipation validates the same bucket as a full counter page
// without materializing every path on worker-only pages.
func ModuleParticipation(generation *zone.Generation, moduleType, name string, probes uint64) (active, known bool) {
	positions, known := scanModulePositions(generation, moduleType, name, probes, false, false)
	return len(positions) != 0, known
}

func scanModulePositions(generation *zone.Generation, moduleType, name string, probes uint64, firstOnly, collectAll bool) ([]zone.ModulePosition, bool) {
	if generation.Gen == nil || generation.Gen.ConfigGenEctxCount == 0 || generation.Gen.ConfigGenEctxs.IsNil() ||
		generation.Gen.DpConfig.IsNil() || generation.Gen.ConfigGenEctxCount != generation.Gen.DpConfig.Get().WorkerCount {
		return nil, false
	}
	root := generation.Gen.ConfigGenEctxs.Get().Get()
	if root == nil || root.CpConfigGen.Get() != generation.Gen {
		return nil, false
	}
	storages := root.CounterStorageRegistry.Get()
	if !validStorages(storages) {
		return nil, false
	}
	// Each device accounts for one mandatory storage before its paths.
	devices := uint64(generation.Gen.DeviceRegistry.EntityRegistry.Registry.KeyIndex.Count)
	if storages.Count <= devices {
		return nil, storages.Count == devices
	}
	items := storageItems(storages)
	var result []zone.ModulePosition
	link := items[registry.ModuleKeyHash(moduleType, name)%storages.Count].PositionBucket
	for visited := uint64(0); link != 0; visited++ {
		if probes == 0 || visited == storages.Count || uint64(link) > storages.Count {
			return nil, false
		}
		probes--
		item := &items[link-1]
		if item.TagCount != 7 || !shm.Equal(item.Tags[3].Value[:], "module") {
			return nil, false
		}
		if shm.Equal(item.Tags[5].Value[:], moduleType) && shm.Equal(item.Tags[4].Value[:], name) {
			if collectAll || len(result) == 0 {
				result = append(result, modulePosition(item))
			}
			if firstOnly {
				break
			}
		}
		link = item.PositionNext
	}
	// A lost bucket or collision tail must not certify a module as detached.
	if len(result) == 0 {
		if probes < storages.Count {
			return nil, false
		}
		for idx := range items[:storages.Count] {
			item := &items[idx]
			if item.TagCount == 7 && shm.Equal(item.Tags[3].Value[:], "module") &&
				shm.Equal(item.Tags[5].Value[:], moduleType) && shm.Equal(item.Tags[4].Value[:], name) {
				return nil, false
			}
		}
	}
	return result, true
}

// registerStorage registers a storage under the tags in the worker's
// registry, as cp_config_counter_storage_registry_insert does.
func (m *build) registerStorage(tags *tagSet, hash uint32, storage *layout.CounterStorage) error {
	storages := m.tree.CounterStorageRegistry.Get()
	if err := tags.CheckRegistrable(); err != nil {
		return err
	}
	if storageIndex(storages, tags, hash) != registry.Invalid {
		return ErrStorageRegistered
	}
	if storages.Count == storages.Capacity {
		if storages.Capacity > maxStorageCapacity/2 {
			return fmt.Errorf("grow counter storage registry: %w", errZoneMemory)
		}
		context := storages.MemoryContext.Get()
		grown, ok := allocArray[layout.CpCounterStorage](context, storages.Capacity*2, stale)
		if !ok {
			return fmt.Errorf("grow counter storage registry: %w", errZoneMemory)
		}
		old := storageItems(storages)
		for idx := range storages.Count {
			grown[idx].Tags = old[idx].Tags
			grown[idx].TagCount = old[idx].TagCount
			grown[idx].PositionEpoch = old[idx].PositionEpoch
			grown[idx].PositionCount = old[idx].PositionCount
			grown[idx].PositionBucket = old[idx].PositionBucket
			grown[idx].PositionNext = old[idx].PositionNext
			grown[idx].PositionContext.Set(old[idx].PositionContext.Get())
			grown[idx].Storage.Set(old[idx].Storage.Get())
		}
		shmalloc.FreeArray(context, old)
		storages.Items.Set(&grown[0])
		storages.Capacity *= 2
	}
	if uint64(storages.TagIndex.Capacity) < storages.Capacity &&
		!registry.IndexRehash(&storages.TagIndex, uint32(storages.Capacity)) {
		return fmt.Errorf("grow counter storage index: %w", errZoneMemory)
	}
	item := &storageItems(storages)[storages.Count]
	item.PositionEpoch, item.PositionCount = 0, 0
	item.PositionBucket, item.PositionNext = 0, 0
	item.PositionContext.Set(nil)
	item.Storage.Set(storage)
	item.TagCount = uint64(tags.Count)
	tags.Store(item)
	if !registry.IndexInsert(&storages.TagIndex, hash, uint32(storages.Count)) {
		return fmt.Errorf("insert counter storage index: %w", errZoneMemory)
	}
	storages.Count++
	return nil
}

// oldStorage returns the storage the worker's contexts of the previous
// generation registered under exactly the tags, or nil.
//
// It finds it as cp_config_counter_storage_registry_lookup_exact does.
func (m *build) oldStorage(tags *tagSet, hash uint32) *layout.CounterStorage {
	if m.old == nil || m.worker >= m.old.ConfigGenEctxCount || tags.CheckUnique() != nil {
		return nil
	}
	root := registry.Slice(m.old.ConfigGenEctxs.Get(), m.old.ConfigGenEctxCount)[m.worker].Get()
	if root == nil || root.CounterStorageRegistry.IsNil() {
		return nil
	}
	storages := root.CounterStorageRegistry.Get()
	index := storageIndex(storages, tags, hash)
	if index == registry.Invalid {
		return nil
	}
	return storageItems(storages)[index].Storage.Get()
}

// storageFor puts the worker's storage of a counter registry in a slot
// and registers it under the tags, continuing the previous generation's
// storage.
//
// The slot holds the storage before it registers, as C's context builders
// hold it, so a storage that fails to register goes with the context.
func (m *build) storageFor(slot *shm.Ptr[layout.CounterStorage], tags tagSet, counters *layout.CounterRegistry) error {
	hash := tags.Hash()
	storage, err := m.spawnStorage(m.oldStorage(&tags, hash), counters)
	if err == nil {
		slot.Set(storage)
		err = m.registerStorage(&tags, hash, storage)
	}
	if err != nil {
		return fmt.Errorf("counter storage %s: %w", tags.String(), err)
	}
	return nil
}

// countedStorageFor is storageFor for an object's or a link's storage,
// which registers only when it holds counters: a storage of none holds no
// values to query or to carry.
//
// No earlier storage of a registry of no counters is registered, and it
// would lend no pages, so such a storage spawns alone.
func (m *build) countedStorageFor(slot *shm.Ptr[layout.CounterStorage], tags tagSet, counters *layout.CounterRegistry) error {
	if counters.Count > 0 {
		return m.storageFor(slot, tags, counters)
	}
	storage, err := m.spawnStorage(nil, counters)
	if err != nil {
		return fmt.Errorf("counter storage %s: %w", tags.String(), err)
	}
	slot.Set(storage)
	return nil
}

// tagSet is a set of tags a counter storage registers under, kept sorted
// by key as a registered set is.
//
// Keys and values are cut to what their fields keep, so the set hashes
// and compares as its stored form does.
type tagSet struct {
	Keys   [maxTagCount]string
	Values [maxTagCount]string
	Count  int
}

// newTagSet returns the tag set of key and value pairs.
func newTagSet(pairs ...string) tagSet {
	var m tagSet
	m.Add(pairs...)
	return m
}

// Add inserts the tags of key and value pairs in key order; a repeated
// key is left for the checks to refuse.
func (m *tagSet) Add(pairs ...string) {
	for idx := 0; idx+1 < len(pairs); idx += 2 {
		key := registry.FieldKey(pairs[idx], len(layout.CounterTag{}.Key))
		value := registry.FieldKey(pairs[idx+1], len(layout.CounterTag{}.Value))
		at := m.Count
		for at > 0 && m.Keys[at-1] > key {
			at--
		}
		copy(m.Keys[at+1:m.Count+1], m.Keys[at:m.Count])
		copy(m.Values[at+1:m.Count+1], m.Values[at:m.Count])
		m.Keys[at], m.Values[at] = key, value
		m.Count++
	}
}

// String lists the set's tags as key=value pairs.
func (m *tagSet) String() string {
	var text strings.Builder
	for idx := range m.Count {
		if idx > 0 {
			text.WriteByte(',')
		}
		text.WriteString(m.Keys[idx] + "=" + m.Values[idx])
	}
	return text.String()
}

// CheckUnique refuses a set that names a key twice.
func (m *tagSet) CheckUnique() error {
	for idx := 1; idx < m.Count; idx++ {
		if m.Keys[idx] == m.Keys[idx-1] {
			return fmt.Errorf("duplicate key %q", m.Keys[idx])
		}
	}
	return nil
}

// CheckRegistrable refuses a set a storage cannot register under: a key
// named twice, or a value reserved for the predicates of readers.
func (m *tagSet) CheckRegistrable() error {
	for idx := range m.Count {
		if m.Values[idx] == "" || m.Values[idx] == "*" {
			return fmt.Errorf("tag %q: value %q is reserved for predicates", m.Keys[idx], m.Values[idx])
		}
	}
	return m.CheckUnique()
}

// Hash hashes the set as C hashes a sorted one: the count, then every key
// and value in order.
func (m *tagSet) Hash() uint32 {
	var count [8]byte
	binary.LittleEndian.PutUint64(count[:], uint64(m.Count))
	hash := registry.FNV1a(count[:], 0)
	for idx := range m.Count {
		hash = registry.FNV1a(m.Keys[idx], uint32(hash))
		hash = registry.FNV1a(m.Values[idx], uint32(hash))
	}
	return uint32(hash)
}

// Equal reports whether a registered storage carries exactly the set.
func (m *tagSet) Equal(item *layout.CpCounterStorage) bool {
	if item.TagCount != uint64(m.Count) {
		return false
	}
	for idx := range m.Count {
		if !shm.Equal(item.Tags[idx].Key[:], m.Keys[idx]) || !shm.Equal(item.Tags[idx].Value[:], m.Values[idx]) {
			return false
		}
	}
	return true
}

// Store writes the set into a registered storage's tags.
//
// Each tag is zeroed past its strings, as counter_tag_init leaves it; the
// tags past the set stay as they were.
func (m *tagSet) Store(item *layout.CpCounterStorage) {
	for idx := range m.Count {
		tag := &item.Tags[idx]
		*tag = layout.CounterTag{}
		copy(tag.Key[:], m.Keys[idx])
		copy(tag.Value[:], m.Values[idx])
	}
}

// The tags the execution contexts register their storages under, as
// lib/controlplane/config/cp_counter.c names them.

func deviceTags(device string) tagSet {
	return newTagSet("device", device, "kind", "device")
}

func pipelineTags(device, pipeline string) tagSet {
	return newTagSet("device", device, "pipeline", pipeline, "kind", "pipeline")
}

func functionTags(device, pipeline, function string) tagSet {
	return newTagSet("device", device, "pipeline", pipeline, "function", function, "kind", "function")
}

func chainTags(device, pipeline, function, chain string) tagSet {
	return newTagSet("device", device, "pipeline", pipeline, "function", function, "chain", chain, "kind", "chain")
}

func modulePathTags(device, pipeline, function, chain, moduleType, moduleName string) tagSet {
	return newTagSet(
		"device", device, "pipeline", pipeline, "function", function,
		"chain", chain, "module_type", moduleType, "module_name", moduleName,
	)
}

func moduleTags(path tagSet) tagSet {
	path.Add("kind", "module")
	return path
}

func runtimeTags(path tagSet, registryTag string) tagSet {
	path.Add("kind", "runtime", "config", registryTag)
	return path
}

func objectLinkTags(path tagSet, objectType, objectName string) tagSet {
	path.Add("object_type", objectType, "object_name", objectName, "kind", "module_object_link")
	return path
}

func objectTags(objectType, objectName string) tagSet {
	return newTagSet("object_type", objectType, "object_name", objectName, "kind", "object")
}
