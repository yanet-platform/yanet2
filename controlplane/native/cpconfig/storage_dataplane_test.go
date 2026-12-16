//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"iter"
	"math/bits"
	"strconv"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

const (
	// storagePageSize is the size of one page of counter values.
	storagePageSize = uint64(unsafe.Sizeof(layout.CounterStoragePage{}))
	// storageLineSize is the narrowest line a pool of counter values
	// starts its values on, a cache line.
	storageLineSize = uint64(64)
	// storagePageTail is the bytes at the end of a page no pool starts
	// its values in.
	storagePageTail = uint64(192)
	// pageFillingCounterCount is the number of one-value counters that
	// fill a page of counter values exactly.
	pageFillingCounterCount = int(storagePageSize / 8)
)

// oneValueCounters returns the names of count counters of one value.
func oneValueCounters(count int) []string {
	names := make([]string, 0, count)
	for idx := range count {
		names = append(names, "extra"+strconv.Itoa(idx))
	}
	return names
}

// pageLine returns the byte offset a page starts the values of counters
// of that size at: the page's own number among the lines of a page
// before its tail, a line being a cache line or one counter, whichever
// is wider, the lines of the tail standing in for the ones before it.
func pageLine(page *layout.CounterStoragePage, size uint64) uint64 {
	unit := max(size*8, storageLineSize)
	number := uint64(uintptr(unsafe.Pointer(page)) / uintptr(storagePageSize))
	slots := storagePageSize / unit
	slot := number % slots
	if folded := storagePageTail / unit; slot >= slots-folded {
		slot -= folded
	}
	return slot * unit
}

// publishedStorages yields every counter storage the workers of a
// published generation hold.
func publishedStorages(gen *layout.CpConfigGen) iter.Seq[*layout.CounterStorage] {
	return func(yield func(*layout.CounterStorage) bool) {
		roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
		for worker := range roots {
			storages := roots[worker].Get().CounterStorageRegistry.Get()
			items := registry.Slice(storages.Items.Get(), storages.Count)
			for idx := range items {
				if !yield(items[idx].Storage.Get()) {
					return
				}
			}
		}
	}
}

// requireBehindTheLine verifies that every counter of the storage sits at
// its offset behind the line its pool starts at.
func requireBehindTheLine(t *testing.T, storage *layout.CounterStorage) {
	t.Helper()
	counters := storage.Registry.Get()
	handles := registry.Slice(storage.CounterValueHandles.Get(), counters.Count)
	for idx := range counters.Count {
		counter := counters.Counter(idx)
		pool := bits.Len64(counter.Size) - 1
		blocks := registry.Slice(
			storage.Pools[pool].Blocks.Get(),
			storage.Pools[pool].BlockCount,
		)
		require.NotEmpty(t, blocks, "the pool of a counter holds no page")
		at := pageLine(blocks[0].Get().Pages.Get(), counter.Size) + counter.Offset
		require.Less(
			t,
			at/storagePageSize,
			uint64(len(blocks)),
			"counter %q falls past the pages of its pool",
			shm.String(counter.Name[:]),
		)
		page := blocks[at/storagePageSize].Get().Pages.Get()
		values := page.Values[at%storagePageSize/8:][:counter.Size]
		require.Same(
			t,
			&values[0],
			(*uint64)(unsafe.Pointer(handles[idx].Get())),
		)
	}
}

// requireOneLine verifies that the counters stand on one line and that
// the first of them starts it.
func requireOneLine(t *testing.T, item string, counters ...shm.Local) {
	t.Helper()
	for idx, counter := range counters {
		require.NotZero(
			t,
			uint64(counter),
			"counter %d of %s is not resolved",
			idx,
			item,
		)
		if idx == 0 {
			require.Zero(
				t,
				uint64(counter)%storageLineSize,
				"the first counter of %s does not start a line",
				item,
			)
			continue
		}
		require.Equal(
			t,
			uint64(counters[0])/storageLineSize,
			uint64(counter)/storageLineSize,
			"counter %d of %s stands on another line",
			idx,
			item,
		)
	}
}

// Test_SpawnStorage_ActiveCountersShareTheirLine verifies that the active
// counters of an item stand on one line: those a module counts the
// packets it receives, transmits, drops and reschedules by, and those a
// pipeline or a function counts the packets it takes in, puts out, drops
// and reschedules by.
//
// A line holds exactly four counters of two values, so the counters fill
// it from its first byte and the counters behind it take the next line.
// Every worker's contexts are checked, on both entries of every device.
func Test_SpawnStorage_ActiveCountersShareTheirLine(t *testing.T) {
	memory := newRichFixture(t)
	published := memory.Instance().Cp.CpConfigGen.Get()
	roots := unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)

	pipelines, functions, modules := 0, 0, 0
	for worker := range roots {
		root := roots[worker].Get()
		devices := registry.Slice(root.DevicePtrs.Get(), root.DeviceCount)
		for device := range registry.Pointees(devices) {
			for _, entry := range []*layout.DeviceEntryEctx{
				device.InputPipelines.Get(),
				device.OutputPipelines.Get(),
			} {
				for pipeline := range registry.Pointees(registry.EntryPipelines(entry)) {
					requireOneLine(
						t,
						"a pipeline",
						pipeline.AbsCounterPacketIn,
						pipeline.AbsCounterPacketOut,
						pipeline.AbsCounterPacketDrop,
						pipeline.AbsCounterPacketReschedule,
					)
					pipelines++

					listed := registry.Slice(pipeline.FunctionPtrs.Get(), pipeline.Length)
					for function := range registry.Pointees(listed) {
						requireOneLine(
							t,
							"a function",
							function.AbsCounterPacketIn,
							function.AbsCounterPacketOut,
							function.AbsCounterPacketDrop,
							function.AbsCounterPacketReschedule,
						)
						functions++

						for chain := range registry.Pointees(registry.FunctionChains(function)) {
							linked := registry.Slice(chain.ModulePtrs.Get(), chain.Length)
							for module := range registry.Pointees(linked) {
								requireOneLine(
									t,
									"a module",
									module.RxCounter,
									module.TxCounter,
									module.DropCounter,
									module.RescheduleCounter,
								)
								modules++
							}
						}
					}
				}
			}
		}
	}

	// Each of the two workers runs the pipelines drop and dummy on the
	// input entry of each of the three devices. The pipeline drop runs
	// one function, whose two chains run three modules.
	require.Equal(t, 2*3*2, pipelines, "the pipelines checked")
	require.Equal(t, 2*3, functions, "the functions checked")
	require.Equal(t, 2*3*3, modules, "the modules checked")
}

// Test_SpawnStorage_CountersBehindTheirLine verifies that every counter
// of the published generation sits behind the line of its pool, and
// that the storages of replaced configurations take the page their grown
// counters move into.
//
// One-value counters fill a page exactly, so any line but the first
// moves the last counter of the pool into a second page. The modules are
// replaced by ones carrying twice the counters: the storages of their
// contexts share the pages of the replaced configurations and take a
// third behind the line.
func Test_SpawnStorage_CountersBehindTheirLine(t *testing.T) {
	memory := newPublishedFixture(t)
	for storage := range publishedStorages(memory.Instance().Cp.CpConfigGen.Get()) {
		requireBehindTheLine(t, storage)
	}

	names := []string{"filling0", "filling1", "filling2", "filling3"}
	first := oneValueCounters(pageFillingCounterCount)
	doubled := oneValueCounters(2 * pageFillingCounterCount)
	var modules []*layout.CpModule
	for _, name := range names {
		modules = append(modules, newBlackhole(t, memory, name, first...))
	}
	require.NoError(t, updateModules(t, memory, modules...))
	// Only a configuration a chain runs gets contexts, and storages.
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "drop",
		Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 1, names...)},
	}))
	// The chain runs the configurations by name, so replacing them
	// rebuilds its contexts over the new registries.
	var replacements []*layout.CpModule
	for _, name := range names {
		replacements = append(replacements, newBlackhole(t, memory, name, doubled...))
	}
	require.NoError(t, updateModules(t, memory, replacements...))

	grown := 0
	for storage := range publishedStorages(memory.Instance().Cp.CpConfigGen.Get()) {
		requireBehindTheLine(t, storage)
		// The registries carry the counters of the configurations
		// beside blackhole's own.
		if storage.Registry.Get().Counts[0] == uint64(len(doubled)) &&
			storage.Pools[0].BlockCount == 3 {
			grown++
		}
	}
	require.Positive(
		t,
		grown,
		"no storage took a third page behind the line of a shared one",
	)
}
