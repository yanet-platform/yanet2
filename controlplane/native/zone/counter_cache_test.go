//go:build linux && (amd64 || arm64)

package zone_test

import (
	"fmt"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

type counterCacheFixture struct {
	Instance *zone.Instance
	Memory   *arena
}

// newCounterCacheFixture returns an attached image with room for several
// counter schemas, retaining each fixture generation independently of pins.
func newCounterCacheFixture(t *testing.T) *counterCacheFixture {
	t.Helper()
	data, dataplane := craftedStorage(2 << 20)
	memory := &arena{
		memory: unsafe.Slice((*uint64)(unsafe.Pointer(&data[0])), len(data)/8),
		used:   int(dataplane.StorageSize) / 8,
	}
	dataplane.StorageSize = uint64(len(data))
	storage, err := zone.FromMemory(data)
	require.NoError(t, err)
	return &counterCacheFixture{Instance: storage.Instances[0], Memory: memory}
}

// Publish installs module counter schemas in their registration order.
func (m *counterCacheFixture) Publish(schemas ...[]string) (*layout.CpConfigGen, *layout.CounterStorage) {
	generation, items := craftedGeneration(m.Memory, len(schemas))
	generation.Refcnt = 1
	var storage *layout.CounterStorage
	for schema, names := range schemas {
		items[schema].TagCount = 2
		items[schema].Tags[1] = items[schema].Tags[0]
		items[schema].Tags[0] = layout.CounterTag{}
		copy(items[schema].Tags[0].Key[:], "kind")
		copy(items[schema].Tags[0].Value[:], "module")
		counters := make([]zone.Counter, len(names))
		for idx, name := range names {
			counters[idx] = zone.Counter{Name: name, Values: [][]uint64{{uint64(idx + 1)}}}
		}
		storage = &alloc[layout.CounterStorage](m.Memory, 1)[0]
		registry := &alloc[layout.CounterRegistry](m.Memory, 1)[0]
		craftedCounterValues(m.Memory, registry, storage, counters)
		items[schema].Storage.Set(storage)
	}
	shm.LockSpin(&m.Instance.Cp.GenLock.Locked)
	defer shm.UnlockSpin(&m.Instance.Cp.GenLock.Locked)
	if previous := m.Instance.Cp.CpConfigGen.Load(); previous != nil {
		generation.Gen = previous.Gen + 1
	}
	m.Instance.Cp.CpConfigGen.Store(generation)
	return generation, storage
}

// Test_CounterSelectionCache_IndependentRegistries verifies that schemas
// with different name orders keep separate selections within one generation.
func Test_CounterSelectionCache_IndependentRegistries(t *testing.T) {
	fixture := newCounterCacheFixture(t)
	fixture.Publish([]string{"selected", "other"}, []string{"other", "selected"})
	pinned, err := fixture.Instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()
	for range 2 {
		groups, err := pinned.CountersByTags(nil, []string{"selected"})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Equal(t, []zone.Counter{{Name: "selected", Values: [][]uint64{{2}}}}, groups[0].Counters)
	}
}

// Test_CounterSelectionCache_QueryIsolationAndFreshValues verifies that
// cached selections preserve query boundaries and read values anew.
func Test_CounterSelectionCache_QueryIsolationAndFreshValues(t *testing.T) {
	fixture := newCounterCacheFixture(t)
	_, storage := fixture.Publish([]string{"a", "ab", "bc", "c", "*", ""})
	pinned, err := fixture.Instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()
	cases := []struct {
		name  string
		query []string
		want  []string
	}{
		{"first alternative boundary", []string{"ab", "c"}, []string{"ab", "c"}},
		{"second alternative boundary", []string{"a", "bc"}, []string{"a", "bc"}},
		{"empty name", []string{""}, []string{""}},
		{"negative selection", []string{"absent*"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				groups, err := pinned.CountersByTags(nil, tc.query)
				require.NoError(t, err)
				var names []string
				for _, group := range groups {
					for _, counter := range group.Counters {
						names = append(names, counter.Name)
					}
				}
				require.Equal(t, tc.want, names)
			}
		})
	}
	before, err := pinned.CountersByTags(nil, []string{"a"})
	require.NoError(t, err)
	*(*uint64)(unsafe.Pointer(storage.CounterValueHandles.Get().Get())) = 999
	after, err := pinned.CountersByTags(nil, []string{"a"})
	require.NoError(t, err)
	require.Equal(t, uint64(1), before[0].Counters[0].Values[0][0])
	require.Equal(t, uint64(999), after[0].Counters[0].Values[0][0])
	_, err = pinned.CountersByTags(nil, []string{"*"})
	require.NoError(t, err)
	exact, err := pinned.ModuleCounters(zone.ModulePosition{ModuleName: "first"}, []string{"*"})
	require.NoError(t, err)
	require.Len(t, exact, 1)
	require.Equal(t, "*", exact[0].Name)
	_, err = pinned.CountersByTags(nil, []string{"*", "["})
	require.ErrorIs(t, err, zone.ErrInvalidQuery)
}

// Test_CounterSelectionCache_GenerationIsolation verifies that refused reads
// of an old pin leave current selections alone and that reused registry
// addresses cannot reuse stale indices.
func Test_CounterSelectionCache_GenerationIsolation(t *testing.T) {
	fixture := newCounterCacheFixture(t)
	oldGeneration, _ := fixture.Publish([]string{"selected", "other"})
	old, err := fixture.Instance.Pin()
	require.NoError(t, err)
	defer old.Release()
	_, err = old.CountersByTags(nil, []string{"selected"})
	require.NoError(t, err)
	freshGeneration, storage := fixture.Publish([]string{"other", "selected"})
	fresh, err := fixture.Instance.Pin()
	require.NoError(t, err)
	for range 2 {
		groups, err := fresh.CountersByTags(nil, []string{"selected"})
		require.NoError(t, err)
		require.Equal(t, "selected", groups[0].Counters[0].Name)
		require.Equal(t, uint64(2), groups[0].Counters[0].Values[0][0])
		_, err = old.CountersByTags(nil, []string{"selected"})
		require.ErrorIs(t, err, zone.ErrGenerationSuperseded)
	}
	fresh.Release()
	old.Release()
	require.Equal(t, uint64(1), oldGeneration.Refcnt)
	require.Equal(t, uint64(1), freshGeneration.Refcnt)
	// No pins remain: reuse the fixture's addresses for a new schema.
	first, second := storage.Registry.Get().Counter(0), storage.Registry.Get().Counter(1)
	first.Name, second.Name = second.Name, first.Name
	freshGeneration.Gen++
	reused, err := fixture.Instance.Pin()
	require.NoError(t, err)
	defer reused.Release()
	groups, err := reused.CountersByTags(nil, []string{"selected"})
	require.NoError(t, err)
	require.Equal(t, "selected", groups[0].Counters[0].Name)
	require.Equal(t, uint64(1), groups[0].Counters[0].Values[0][0])
}

// Test_CounterSelectionCache_ConcurrentEviction verifies that concurrent
// cache hits and churn preserve selections and release every read pin.
func Test_CounterSelectionCache_ConcurrentEviction(t *testing.T) {
	fixture := newCounterCacheFixture(t)
	generation, _ := fixture.Publish([]string{"selected"})
	var workers errgroup.Group
	for range 8 {
		workers.Go(func() error {
			for idx := range 256 {
				query := []string{"selected", fmt.Sprintf("absent_%d", idx)}
				pinned, err := fixture.Instance.Pin()
				if err != nil {
					return err
				}
				groups, err := pinned.CountersByTags(nil, query)
				pinned.Release()
				if err != nil {
					return err
				}
				if len(groups) != 1 || len(groups[0].Counters) != 1 ||
					groups[0].Counters[0].Name != "selected" ||
					!slices.Equal(groups[0].Counters[0].Values[0], []uint64{1}) {
					return fmt.Errorf("incorrect selection for %v: %v", query, groups)
				}
			}
			return nil
		})
	}
	require.NoError(t, workers.Wait())
	require.Equal(t, uint64(1), generation.Refcnt)
}
