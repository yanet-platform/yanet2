package neigh

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"sync"

	"github.com/yanet-platform/yanet2/common/go/rcucache"
)

var (
	// ErrSourceExists is reported when creating a source whose name is taken.
	ErrSourceExists = errors.New("source already exists")
	// ErrSourceNotFound is reported when no source has the given name.
	ErrSourceNotFound = errors.New("source not found")
	// ErrBuiltInSource is reported when deleting a built-in source.
	ErrBuiltInSource = errors.New("built-in source cannot be deleted")
)

// NeighSource represents a single source of neighbour entries.
type NeighSource struct {
	// Name is the unique identifier of this source (e.g. "kernel", "static").
	Name string
	// DefaultPriority is assigned to entries that do not specify an explicit
	// priority.
	//
	// Lower value means higher preference.
	DefaultPriority uint32
	// Cache holds the entries for this source.
	Cache *NexthopCache
	// Links maps observed Linux indices to logical devices in this source.
	Links *rcucache.Cache[int, string]
	// BuiltIn marks sources that cannot be deleted.
	BuiltIn bool
}

// SourceInfo contains metadata about a neighbour source.
type SourceInfo struct {
	Name            string
	DefaultPriority uint32
	EntryCount      int
	BuiltIn         bool
}

// TableOption configures NewNeighTable.
type TableOption func(*tableOptions)

// WithTableOnChanged registers a callback fired after a change that
// altered a merged hardware route or a source's link bindings.
//
// State refreshes and shadowed MAC updates leave forwarding unchanged and do not
// fire it. The callback runs outside the table lock and may read the table,
// while changing it from there recurses.
func WithTableOnChanged(fn func()) TableOption {
	return func(o *tableOptions) {
		o.OnChanged = fn
	}
}

type tableOptions struct {
	OnChanged func()
}

func newTableOptions() *tableOptions {
	return &tableOptions{
		OnChanged: func() {},
	}
}

// NeighTable merges multiple neighbour sources by per-entry priority.
//
// Captured views remain unchanged across later updates.
type NeighTable struct {
	mu sync.Mutex
	// sources maps source name to its NeighSource.
	sources map[string]*NeighSource
	// merged is the final merged cache that consumers read via View().
	merged *NexthopCache
	// onChanged fires when hardware routes or source bindings change.
	onChanged func()
}

// NewNeighTable creates a new empty NeighTable.
func NewNeighTable(options ...TableOption) *NeighTable {
	opts := newTableOptions()
	for _, o := range options {
		o(opts)
	}

	return &NeighTable{
		sources:   map[string]*NeighSource{},
		merged:    rcucache.NewEmptyCache[Key, NeighbourEntry](),
		onChanged: opts.OnChanged,
	}
}

// View returns a lock-free snapshot of the merged table.
func (m *NeighTable) View() NexthopCacheView {
	return m.merged.View()
}

// ViewWithLinks captures merged neighbours and source-local bindings from
// one table state. Returned views remain unchanged across later updates.
func (m *NeighTable) ViewWithLinks() (NexthopCacheView, map[string]rcucache.CacheView[int, string]) {
	m.mu.Lock()
	defer m.mu.Unlock()

	links := make(map[string]rcucache.CacheView[int, string], len(m.sources))
	for name, source := range m.sources {
		links[name] = source.Links.View()
	}
	return m.merged.View(), links
}

// SourceView returns a lock-free snapshot of a specific source table.
func (m *NeighTable) SourceView(name string) (NexthopCacheView, bool) {
	m.mu.Lock()
	src := m.sources[name]
	m.mu.Unlock()

	if src == nil {
		return NexthopCacheView{}, false
	}

	return src.Cache.View(), true
}

// CreateSource creates a new source with the given default priority.
//
// If the source already exists, an error is returned. Set builtIn to
// true for sources that must not be deleted (e.g. "kernel", "static").
func (m *NeighTable) CreateSource(name string, defaultPriority uint32, builtIn bool) (*NeighSource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, ok := m.sources[name]; ok {
		return nil, fmt.Errorf("%w: %q", ErrSourceExists, name)
	}

	src := &NeighSource{
		Name:            name,
		DefaultPriority: defaultPriority,
		Cache:           rcucache.NewEmptyCache[Key, NeighbourEntry](),
		Links:           rcucache.NewEmptyCache[int, string](),
		BuiltIn:         builtIn,
	}

	m.sources[name] = src
	// No need to rebuild: new source is empty.
	return src, nil
}

// UpdateSource changes the default priority of an existing source.
func (m *NeighTable) UpdateSource(name string, defaultPriority uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	src, ok := m.sources[name]
	if !ok {
		return fmt.Errorf("%w: %q", ErrSourceNotFound, name)
	}

	src.DefaultPriority = defaultPriority
	return nil
}

// DeleteSource removes a user-defined source and triggers a re-merge.
func (m *NeighTable) DeleteSource(name string) error {
	return m.update(func() (bool, error) {
		src, ok := m.sources[name]
		if !ok {
			return false, fmt.Errorf("%w: %q", ErrSourceNotFound, name)
		}

		if src.BuiltIn {
			return false, fmt.Errorf("%w: %q", ErrBuiltInSource, name)
		}

		delete(m.sources, name)
		return src.Links.View().Len() != 0, nil
	})
}

// ListSources returns metadata about all registered sources.
func (m *NeighTable) ListSources() []SourceInfo {
	m.mu.Lock()
	defer m.mu.Unlock()

	result := make([]SourceInfo, 0, len(m.sources))
	for _, src := range m.sources {
		result = append(result, SourceInfo{
			Name:            src.Name,
			DefaultPriority: src.DefaultPriority,
			EntryCount:      src.Cache.View().Len(),
			BuiltIn:         src.BuiltIn,
		})
	}
	return result
}

// Source returns a source by name.
func (m *NeighTable) Source(name string) (*NeighSource, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	src, ok := m.sources[name]
	return src, ok
}

// Add inserts or updates entries in the specified source table and
// triggers a single re-merge.
func (m *NeighTable) Add(table string, entries []NeighbourEntry) error {
	for _, entry := range entries {
		if _, err := NewKey(entry.NextHop, entry.HardwareRoute.Device); err != nil {
			return err
		}
	}
	return m.update(func() (bool, error) {
		src, ok := m.sources[table]
		if !ok {
			return false, fmt.Errorf("%w: %q", ErrSourceNotFound, table)
		}

		next := maps.Collect(src.Cache.View().Iter())
		for _, entry := range entries {
			if entry.Priority == 0 {
				entry.Priority = src.DefaultPriority
			}
			entry.NextHop = entry.NextHop.Unmap()
			next[Key{Address: entry.NextHop, Device: entry.HardwareRoute.Device}] = entry
		}
		src.Cache.Swap(next)
		return false, nil
	})
}

// Remove deletes every device-qualified entry for the given IPs in one source.
func (m *NeighTable) Remove(table string, addrs []netip.Addr) error {
	addresses := map[netip.Addr]bool{}
	for _, address := range addrs {
		addresses[address.Unmap()] = true
	}
	return m.update(func() (bool, error) {
		src, ok := m.sources[table]
		if !ok {
			return false, fmt.Errorf("%w: %q", ErrSourceNotFound, table)
		}

		next := maps.Collect(src.Cache.View().Iter())
		for key := range next {
			if addresses[key.Address] {
				delete(next, key)
			}
		}
		src.Cache.Swap(next)
		return false, nil
	})
}

// RemoveScoped deletes only the exact IP/device pairs in the named source.
func (m *NeighTable) RemoveScoped(table string, keys []Key) error {
	return m.update(func() (bool, error) {
		src, ok := m.sources[table]
		if !ok {
			return false, fmt.Errorf("%w: %q", ErrSourceNotFound, table)
		}
		next := maps.Collect(src.Cache.View().Iter())
		for _, key := range keys {
			key.Address = key.Address.Unmap()
			delete(next, key)
		}
		src.Cache.Swap(next)
		return false, nil
	})
}

// SwapSource replaces a complete source observation unless cancelled before
// its serialized commit begins.
//
// Entries use canonical IP/device keys. Published maps must not be modified.
// Entries with zero priority inherit the source's default priority.
func (m *NeighTable) SwapSource(ctx context.Context, name string, entries map[Key]NeighbourEntry, links map[int]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.update(func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		src, ok := m.sources[name]
		if !ok {
			return false, fmt.Errorf("%w: %q", ErrSourceNotFound, name)
		}

		for addr, entry := range entries {
			if entry.Priority == 0 {
				entry.Priority = src.DefaultPriority
				entries[addr] = entry
			}
		}

		src.Cache.Swap(entries)
		changed := !maps.Equal(maps.Collect(src.Links.View().Iter()), links)
		src.Links.Swap(links)
		return changed, nil
	})
}

// update applies a change to one source, re-merges, and fires the change
// hook once the lock is released when hardware routes or source bindings differ.
//
// A failed change neither re-merges nor fires the hook.
func (m *NeighTable) update(fn func() (bool, error)) error {
	changed, err := m.updateAndMerge(fn)
	if err != nil {
		return err
	}

	if changed {
		m.onChanged()
	}
	return nil
}

// updateAndMerge holds the lock across both the change and the re-merge,
// so the hook can fire without it.
func (m *NeighTable) updateAndMerge(fn func() (bool, error)) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	linksChanged, err := fn()
	if err != nil {
		return false, err
	}
	hardwareChanged := m.rebuildMergedCacheLocked()
	return hardwareChanged || linksChanged, nil
}

// rebuildMergedCacheLocked rebuilds the merged cache from all sources and
// reports whether the hardware route of any merged nexthop changed.
//
// Must be called with m.mu held.
func (m *NeighTable) rebuildMergedCacheLocked() bool {
	merged := map[Key]NeighbourEntry{}

	for _, src := range m.sources {
		for key, entry := range src.Cache.View().Iter() {
			entry.Source = src.Name
			existing, ok := merged[key]
			if !ok || entry.Priority < existing.Priority {
				merged[key] = entry
			}
		}
	}

	changed := !sameHardwareRoutes(m.merged.View(), merged)
	m.merged.Swap(merged)
	return changed
}

// sameHardwareRoutes compares merged forwarding, excluding state and timestamps.
func sameHardwareRoutes(before NexthopCacheView, after map[Key]NeighbourEntry) bool {
	if before.Len() != len(after) {
		return false
	}

	for addr, entry := range after {
		previous, ok := before.Lookup(addr)
		if !ok || previous.HardwareRoute != entry.HardwareRoute {
			return false
		}
	}
	return true
}
