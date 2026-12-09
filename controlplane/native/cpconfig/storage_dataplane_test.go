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
// of that size at: the page's own number among the lines of a page, a
// line being a cache line or one counter, whichever is wider.
func pageLine(page *layout.CounterStoragePage, size uint64) uint64 {
	unit := max(size*8, storageLineSize)
	number := uint64(uintptr(unsafe.Pointer(page)) / uintptr(storagePageSize))
	return number % (storagePageSize / unit) * unit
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
