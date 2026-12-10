//go:build linux && (amd64 || arm64)

package zone

import (
	"strings"
	"sync"

	"github.com/scalalang2/golang-fifo/sieve"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

const (
	// Maximum cached selections per control-plane instance.
	//
	// Each entry belongs to one generation, registry and glob query. A
	// larger working set competes for these entries.
	counterSelectionCacheEntries = 128

	// Maximum retained index-array capacity, in indices, per selection.
	//
	// Larger selections are returned in full but are not cached. Together
	// with the entry limit, this bounds cached index arrays to 32 MiB per
	// instance on 64-bit hosts. Keys and metadata use additional memory.
	maxCachedCounterSelection = 32 << 10
)

// counterSelectionKey identifies a query within one pinned schema.
//
// The generation prevents a reclaimed registry's address from aliasing a
// later schema. The numeric address never keeps shared memory alive.
type counterSelectionKey struct {
	Generation uint64
	Registry   uintptr
	Query      string
}

// counterSelectionCache retains immutable selections, never counter values.
type counterSelectionCache struct {
	once  sync.Once
	cache *sieve.Sieve[counterSelectionKey, []int]
}

// Select returns indices in registry order, reusing previous selections.
//
// A nil cache computes without retention. Matching runs outside the cache
// lock; concurrent misses may compute the same selection.
func (m *counterSelectionCache) Select(
	key counterSelectionKey, registry *layout.CounterRegistry, match func(*layout.Counter) bool,
) []int {
	if m != nil {
		m.once.Do(func() {
			m.cache = sieve.New[counterSelectionKey, []int](counterSelectionCacheEntries, 0)
		})
		if selected, found := m.cache.Get(key); found {
			return selected
		}
	}
	var selected []int
	for idx := range registry.Count {
		if match(registry.Counter(idx)) {
			selected = append(selected, int(idx))
		}
	}
	if m != nil && cap(selected) <= maxCachedCounterSelection {
		key.Query = strings.Clone(key.Query)
		m.cache.Set(key, selected)
	}
	return selected
}
