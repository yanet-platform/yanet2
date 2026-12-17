package neigh

import (
	"context"
	"maps"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

// Test_NeighTable_ScopedPriority verifies that an override affects only its link
// and that removing the scoped snapshot restores legacy fallback.
func Test_NeighTable_ScopedPriority(t *testing.T) {
	addr := netip.MustParseAddr("192.0.2.1")
	mapped := netip.MustParseAddr("::ffff:192.0.2.1")
	for _, order := range [][]uint32{{1, 2}, {2, 1}} {
		table := NewNeighTable()
		mustCreateSource(t, table, "kernel", 100, true)
		mustCreateSource(t, table, "static", 10, true)
		for _, index := range order {
			require.NoError(t, table.Add("kernel", []NeighbourEntry{{NextHop: mapped, Ifindex: index}}))
		}
		require.NoError(t, table.Add("static", []NeighbourEntry{{NextHop: addr, Ifindex: 1}, {NextHop: addr}}))
		resolver := NewResolver(table.View())
		for index, source := range map[uint32]string{1: "static", 2: "kernel"} {
			entry, found, ambiguous := resolver.Resolve(mapped, index)
			require.True(t, found)
			require.False(t, ambiguous)
			require.Equal(t, source, entry.Source)
			require.Equal(t, addr, entry.NextHop)
		}
		_, found, ambiguous := resolver.Resolve(addr, 3)
		require.False(t, found)
		require.False(t, ambiguous)
		require.NoError(t, table.SwapSource("kernel", nil))
		require.NoError(t, table.RemoveKeys("static", []Key{{Addr: mapped, Ifindex: 1}}))
		entry, found, ambiguous := NewResolver(table.View()).Resolve(addr, 3)
		require.True(t, found)
		require.False(t, ambiguous)
		require.Zero(t, entry.Ifindex)
	}
}

// Test_NeighTable_SnapshotKeys verifies that rejected snapshots leave caller
// values intact and a sole scoped entry cannot resolve a different link.
func Test_NeighTable_SnapshotKeys(t *testing.T) {
	table := NewNeighTable()
	mustCreateSource(t, table, "publisher", 100, false)
	require.Error(t, table.Add("publisher", []NeighbourEntry{{}}))
	zoned := netip.MustParseAddr("fe80::2%eth0")
	require.Error(t, table.Add("publisher", []NeighbourEntry{{NextHop: zoned, Ifindex: 101}}))
	require.Error(t, table.SwapSource("publisher", map[Key]NeighbourEntry{
		{Addr: zoned, Ifindex: 101}: {NextHop: zoned, Ifindex: 101},
	}))
	key := Key{Addr: netip.MustParseAddr("192.0.2.1"), Ifindex: 102}
	entries := map[Key]NeighbourEntry{
		key: {NextHop: netip.MustParseAddr("::ffff:192.0.2.1"), Ifindex: 102},
		{}:  {},
	}
	require.Error(t, table.SwapSource("publisher", entries))
	require.Zero(t, entries[key].Priority)
	delete(entries, Key{})
	require.NoError(t, table.SwapSource("publisher", entries))
	require.Zero(t, entries[key].Priority)
	previous, ok := table.SourceView("publisher")
	require.True(t, ok)
	delete(entries, key)
	retained, ok := previous.Lookup(key)
	require.True(t, ok)
	require.Equal(t, uint32(100), retained.Priority)
	resolver := NewResolver(table.View())
	entry, found, _ := resolver.Resolve(key.Addr, 0)
	require.True(t, found)
	require.Equal(t, key.Addr, entry.NextHop)
	_, found, ambiguous := resolver.Resolve(key.Addr, 101)
	require.False(t, found)
	require.False(t, ambiguous)
	zonedMapped := netip.MustParseAddr("::ffff:192.0.2.1%eth1")
	require.Error(t, table.Remove("publisher", []netip.Addr{zonedMapped}))
	require.Error(t, table.RemoveKeys("publisher", []Key{key, {Addr: zonedMapped, Ifindex: 102}}))
	require.Equal(t, 1, table.View().Len())
	require.NoError(t, table.Remove("publisher", []netip.Addr{key.Addr}))
	require.Zero(t, table.View().Len())
}

// observedContext delegates cancellation and reports its first error check.
type observedContext struct {
	context.Context
	Checked chan struct{}
	once    sync.Once
}

// Err preserves the underlying result while signaling the cancellation check.
func (m *observedContext) Err() error {
	result := m.Context.Err()
	m.once.Do(func() { close(m.Checked) })
	return result
}

// Test_NeighTable_SwapSourceContext_CancelledWhileWaitingPreservesObservation
// verifies that lock contention cannot commit a cancelled table replacement.
func Test_NeighTable_SwapSourceContext_CancelledWhileWaitingPreservesObservation(t *testing.T) {
	m := NewNeighTable()
	mustCreateSource(t, m, "publisher", 100, false)
	entry := makeEntry("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, 100)
	require.NoError(t, m.Add("publisher", []NeighbourEntry{entry}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observation := &observedContext{Context: ctx, Checked: make(chan struct{})}
	result := make(chan error, 1)
	m.mu.Lock()
	go func() {
		result <- m.SwapSourceContext(observation, "publisher", map[Key]NeighbourEntry{})
	}()
	<-observation.Checked
	cancel()
	m.mu.Unlock()
	require.ErrorIs(t, <-result, context.Canceled)
	view, ok := m.SourceView("publisher")
	require.True(t, ok)
	actual, ok := view.Lookup(Key{Addr: entry.NextHop})
	require.True(t, ok, "cancelled replacement must retain the last accepted neighbour")
	require.Equal(t, entry, actual)
}

func makeEntry(ip string, mac [6]byte, priority uint32) NeighbourEntry {
	return NeighbourEntry{
		NextHop: netip.MustParseAddr(ip),
		HardwareRoute: HardwareRoute{
			DestinationMAC: mac,
		},
		UpdatedAt: time.Now(),
		State:     NeighbourStatePermanent,
		Priority:  priority,
	}
}

// mustCreateSource is a test helper that creates a source and fails the
// test on error.
func mustCreateSource(t *testing.T, nt *NeighTable, name string, defaultPriority uint32, builtIn bool) *NeighSource {
	t.Helper()
	src, err := nt.CreateSource(name, defaultPriority, builtIn)
	require.NoError(t, err)
	return src
}

func TestNeighTableMergeLowestPriorityWins(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)
	mustCreateSource(t, nt, "static", 10, true)

	// Add an entry with priority 100 to kernel.
	require.NoError(t, nt.SwapSource("kernel", map[Key]NeighbourEntry{
		{Addr: netip.MustParseAddr("10.0.0.1")}: makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 100),
	}))

	// Add the same IP with priority 10 to static.
	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 10)}))

	// Merged view should pick static (priority 10 < 100).
	view := nt.View()
	entry, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)
	require.Equal(t, uint32(10), entry.Priority)
	require.Equal(t, "static", entry.Source)
	require.Equal(t, [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, entry.HardwareRoute.DestinationMAC)
}

func TestNeighTableMergeHigherPriorityLoses(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 200, true)
	mustCreateSource(t, nt, "kernel", 50, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC}, 200)}))
	require.NoError(t, nt.SwapSource("kernel", map[Key]NeighbourEntry{
		{Addr: netip.MustParseAddr("10.0.0.1")}: makeEntry("10.0.0.1", [6]byte{0xDD, 0xDD, 0xDD, 0xDD, 0xDD, 0xDD}, 50),
	}))

	view := nt.View()
	entry, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)
	require.Equal(t, uint32(50), entry.Priority)
	require.Equal(t, "kernel", entry.Source)
}

func TestNeighTableDefaultPriority(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 42, true)

	// Add entry with priority 0 -> should inherit default.
	entry := makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 0)
	require.NoError(t, nt.Add("static", []NeighbourEntry{entry}))

	view := nt.View()
	e, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)
	require.Equal(t, uint32(42), e.Priority)
}

func TestNeighTableRemoveEntry(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 10, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))

	view := nt.View()
	_, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)

	require.NoError(t, nt.Remove("static", []netip.Addr{netip.MustParseAddr("10.0.0.1")}))

	view = nt.View()
	_, ok = view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.False(t, ok)
}

func TestNeighTableRemoveEntryFallsBack(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 10, true)
	mustCreateSource(t, nt, "kernel", 100, true)

	// Both sources have the same IP.
	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
	require.NoError(t, nt.SwapSource("kernel", map[Key]NeighbourEntry{
		{Addr: netip.MustParseAddr("10.0.0.1")}: makeEntry("10.0.0.1", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 100),
	}))

	// Remove from static -> kernel should take over.
	require.NoError(t, nt.Remove("static", []netip.Addr{netip.MustParseAddr("10.0.0.1")}))

	view := nt.View()
	entry, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)
	require.Equal(t, "kernel", entry.Source)
	require.Equal(t, uint32(100), entry.Priority)
}

func TestNeighTableSourceView(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)
	mustCreateSource(t, nt, "static", 10, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
	require.NoError(t, nt.SwapSource("kernel", map[Key]NeighbourEntry{
		{Addr: netip.MustParseAddr("10.0.0.2")}: makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 100),
	}))

	// Source view for static should only contain 10.0.0.1.
	sv, ok := nt.SourceView("static")
	require.True(t, ok)
	require.Equal(t, 1, sv.Len())
	_, ok = sv.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)

	// Source view for kernel should only contain 10.0.0.2.
	sv, ok = nt.SourceView("kernel")
	require.True(t, ok)
	require.Equal(t, 1, sv.Len())
	_, ok = sv.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.2")})
	require.True(t, ok)

	// Non-existent source returns false.
	_, ok = nt.SourceView("nonexistent")
	require.False(t, ok)
}

// Test_NeighTable_SourceView_KeepsSnapshotAcrossChanges verifies that a
// source view keeps the entries it was taken with after the source changes.
//
// Readers iterate views without the table lock, so a change written into
// the map a view holds races with them and can crash the process.
func Test_NeighTable_SourceView_KeepsSnapshotAcrossChanges(t *testing.T) {
	kept := makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)
	added := makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 10)

	cases := []struct {
		name   string
		change func(nt *NeighTable) error
	}{
		{
			name: "add",
			change: func(nt *NeighTable) error {
				return nt.Add("static", []NeighbourEntry{added})
			},
		},
		{
			name: "remove",
			change: func(nt *NeighTable) error {
				return nt.Remove("static", []netip.Addr{kept.NextHop})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nt := NewNeighTable()
			mustCreateSource(t, nt, "static", 10, true)
			require.NoError(t, nt.Add("static", []NeighbourEntry{kept}))
			view, ok := nt.SourceView("static")
			require.True(t, ok)

			require.NoError(t, tc.change(nt))

			require.Equal(t, map[Key]NeighbourEntry{{Addr: kept.NextHop}: kept}, maps.Collect(view.Iter()))
		})
	}
}

func TestNeighTableCreateSource(t *testing.T) {
	nt := NewNeighTable()

	_, err := nt.CreateSource("custom", 50, false)
	require.NoError(t, err)

	sources := nt.ListSources()
	require.Len(t, sources, 1)
	require.Equal(t, "custom", sources[0].Name)
	require.Equal(t, uint32(50), sources[0].DefaultPriority)
	require.False(t, sources[0].BuiltIn)

	// Duplicate creation fails.
	_, err = nt.CreateSource("custom", 60, false)
	require.Error(t, err)
}

func TestNeighTableUpdateSource(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)

	require.NoError(t, nt.UpdateSource("kernel", 200))

	sources := nt.ListSources()
	require.Len(t, sources, 1)
	require.Equal(t, uint32(200), sources[0].DefaultPriority)

	// Non-existent source fails.
	require.Error(t, nt.UpdateSource("nonexistent", 50))
}

func TestNeighTableDeleteSource(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)
	mustCreateSource(t, nt, "custom", 50, false)

	// Cannot delete built-in.
	require.Error(t, nt.DeleteSource("kernel"))

	// Can delete user-defined.
	require.NoError(t, nt.DeleteSource("custom"))

	sources := nt.ListSources()
	require.Len(t, sources, 1)
	require.Equal(t, "kernel", sources[0].Name)

	// Non-existent source fails.
	require.Error(t, nt.DeleteSource("nonexistent"))
}

func TestNeighTableDeleteSourceRemovesEntries(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "custom", 10, false)

	require.NoError(t, nt.Add("custom", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))

	view := nt.View()
	_, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)

	require.NoError(t, nt.DeleteSource("custom"))

	view = nt.View()
	_, ok = view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.1")})
	require.False(t, ok)
}

func TestNeighTableAddToNonExistentSource(t *testing.T) {
	nt := NewNeighTable()

	require.Error(t, nt.Add("nonexistent", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
}

func TestNeighTableSwapSourceNonExistent(t *testing.T) {
	nt := NewNeighTable()

	require.Error(t, nt.SwapSource("nonexistent", map[Key]NeighbourEntry{}))
}

func TestNeighTableBatchAdd(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 10, true)

	entries := []NeighbourEntry{
		makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10),
		makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 20),
		makeEntry("10.0.0.3", [6]byte{0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC}, 30),
	}
	require.NoError(t, nt.Add("static", entries))

	require.Equal(t, 3, nt.View().Len())
}

func TestNeighTableBatchRemove(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 10, true)

	entries := []NeighbourEntry{
		makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10),
		makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 20),
		makeEntry("10.0.0.3", [6]byte{0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC}, 30),
	}
	require.NoError(t, nt.Add("static", entries))

	require.NoError(t, nt.Remove("static", []netip.Addr{
		netip.MustParseAddr("10.0.0.1"),
		netip.MustParseAddr("10.0.0.3"),
	}))

	view := nt.View()
	require.Equal(t, 1, view.Len())

	_, ok := view.Lookup(Key{Addr: netip.MustParseAddr("10.0.0.2")})
	require.True(t, ok)
}

func TestNeighTableListSources(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)
	mustCreateSource(t, nt, "static", 10, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
	require.NoError(t, nt.SwapSource("kernel", map[Key]NeighbourEntry{
		{Addr: netip.MustParseAddr("10.0.0.2")}: makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 100),
		{Addr: netip.MustParseAddr("10.0.0.3")}: makeEntry("10.0.0.3", [6]byte{0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC}, 100),
	}))

	sources := nt.ListSources()
	require.Len(t, sources, 2)

	sourceMap := map[string]SourceInfo{}
	for _, s := range sources {
		sourceMap[s.Name] = s
	}

	require.Equal(t, 1, sourceMap["static"].EntryCount)
	require.True(t, sourceMap["static"].BuiltIn)
	require.Equal(t, 2, sourceMap["kernel"].EntryCount)
	require.True(t, sourceMap["kernel"].BuiltIn)
}

// Test_NeighTable_OnChanged_FiresOnlyOnHardwareRouteChange verifies that
// the change hook fires exactly when a merged nexthop gains, changes or
// loses its hardware route.
func Test_NeighTable_OnChanged_FiresOnlyOnHardwareRouteChange(t *testing.T) {
	nexthop := netip.MustParseAddr("10.0.0.1")
	macA := [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}
	macB := [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}

	// kernelEntry is a kernel-learned nexthop with the given MAC and state.
	kernelEntry := func(mac [6]byte, state NeighbourState) NeighbourEntry {
		entry := makeEntry("10.0.0.1", mac, 0)
		entry.HardwareRoute.Device = "eth0"
		entry.State = state
		return entry
	}
	// seedKernel fills the kernel source with one reachable nexthop.
	seedKernel := func(t *testing.T, nt *NeighTable) {
		t.Helper()
		require.NoError(t, nt.SwapSource("kernel", map[Key]NeighbourEntry{
			{Addr: nexthop}: kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE)),
		}))
	}
	// seedStaticOverKernel shadows the kernel nexthop with a static one.
	seedStaticOverKernel := func(t *testing.T, nt *NeighTable) {
		t.Helper()
		seedKernel(t, nt)
		require.NoError(t, nt.Add("static", []NeighbourEntry{kernelEntry(macB, NeighbourStatePermanent)}))
	}

	cases := []struct {
		name      string
		setup     func(t *testing.T, nt *NeighTable)
		mutate    func(nt *NeighTable) error
		wantFired bool
		wantErr   bool
	}{
		{
			name:  "new nexthop appears",
			setup: func(t *testing.T, nt *NeighTable) {},
			mutate: func(nt *NeighTable) error {
				return nt.Add("static", []NeighbourEntry{kernelEntry(macA, NeighbourStatePermanent)})
			},
			wantFired: true,
		},
		{
			name: "same hardware route moves to another interface",
			setup: func(t *testing.T, nt *NeighTable) {
				entry := kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE))
				entry.Ifindex = 101
				require.NoError(t, nt.Add("kernel", []NeighbourEntry{entry}))
			},
			mutate: func(nt *NeighTable) error {
				entry := kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE))
				entry.Ifindex = 102
				return nt.SwapSource("kernel", map[Key]NeighbourEntry{
					{Addr: nexthop, Ifindex: 102}: entry,
				})
			},
			wantFired: true,
		},
		{
			name:  "same entry added again",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.Add("kernel", []NeighbourEntry{kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE))})
			},
			wantFired: false,
		},
		{
			name:  "state-only refresh",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.SwapSource("kernel", map[Key]NeighbourEntry{
					{Addr: nexthop}: kernelEntry(macA, NeighbourState(netlink.NUD_STALE)),
				})
			},
			wantFired: false,
		},
		{
			name:  "destination mac changes",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.SwapSource("kernel", map[Key]NeighbourEntry{
					{Addr: nexthop}: kernelEntry(macB, NeighbourState(netlink.NUD_REACHABLE)),
				})
			},
			wantFired: true,
		},
		{
			name:  "egress device changes",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				entry := kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE))
				entry.HardwareRoute.Device = "eth1"
				return nt.Add("kernel", []NeighbourEntry{entry})
			},
			wantFired: true,
		},
		{
			name:  "merged nexthop removed",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.Remove("kernel", []netip.Addr{nexthop})
			},
			wantFired: true,
		},
		{
			name:  "unknown nexthop removed",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.Remove("kernel", []netip.Addr{netip.MustParseAddr("10.0.0.2")})
			},
			wantFired: false,
		},
		{
			name:  "shadowed source changes",
			setup: seedStaticOverKernel,
			mutate: func(nt *NeighTable) error {
				return nt.SwapSource("kernel", map[Key]NeighbourEntry{})
			},
			wantFired: false,
		},
		{
			name:  "winning source removed with a different fallback",
			setup: seedStaticOverKernel,
			mutate: func(nt *NeighTable) error {
				return nt.Remove("static", []netip.Addr{nexthop})
			},
			wantFired: true,
		},
		{
			name: "fully shadowed source deleted",
			setup: func(t *testing.T, nt *NeighTable) {
				mustCreateSource(t, nt, "extra", 200, false)
				seedKernel(t, nt)
				require.NoError(t, nt.Add("extra", []NeighbourEntry{kernelEntry(macB, NeighbourStatePermanent)}))
			},
			mutate: func(nt *NeighTable) error {
				return nt.DeleteSource("extra")
			},
			wantFired: false,
		},
		{
			name: "only source of a nexthop deleted",
			setup: func(t *testing.T, nt *NeighTable) {
				mustCreateSource(t, nt, "extra", 200, false)
				require.NoError(t, nt.Add("extra", []NeighbourEntry{kernelEntry(macB, NeighbourStatePermanent)}))
			},
			mutate: func(nt *NeighTable) error {
				return nt.DeleteSource("extra")
			},
			wantFired: true,
		},
		{
			name:  "source created",
			setup: func(t *testing.T, nt *NeighTable) {},
			mutate: func(nt *NeighTable) error {
				_, err := nt.CreateSource("extra", 200, false)
				return err
			},
			wantFired: false,
		},
		{
			name:  "source default priority updated",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.UpdateSource("kernel", 5)
			},
			wantFired: false,
		},
		{
			name:  "mutation of an unknown source fails",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.Add("missing", []NeighbourEntry{kernelEntry(macB, NeighbourStatePermanent)})
			},
			wantFired: false,
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fired := 0
			nt := NewNeighTable(WithTableOnChanged(func() { fired++ }))
			mustCreateSource(t, nt, "kernel", 100, true)
			mustCreateSource(t, nt, "static", 10, true)
			tc.setup(t, nt)
			fired = 0

			err := tc.mutate(nt)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			if tc.wantFired {
				require.Equal(t, 1, fired, "the hook must fire once for a merged hardware route change")
			} else {
				require.Zero(t, fired, "the hook must stay silent when the merged hardware routes are intact")
			}
		})
	}
}

// Test_NeighTable_OnChanged_RunsOutsideTheLock verifies that the change
// hook may read the table it was fired from without deadlocking.
func Test_NeighTable_OnChanged_RunsOutsideTheLock(t *testing.T) {
	var nt *NeighTable
	// The hook reads through a lock-taking accessor, so a hook still holding
	// the table lock blocks here instead of returning.
	sources := make(chan []SourceInfo, 1)
	nt = NewNeighTable(WithTableOnChanged(func() {
		sources <- nt.ListSources()
	}))
	mustCreateSource(t, nt, "static", 10, true)

	added := make(chan error, 1)
	go func() {
		added <- nt.Add("static", []NeighbourEntry{
			makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 0),
		})
	}()

	select {
	case err := <-added:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the change hook must not run under the table lock")
	}
	require.Len(t, <-sources, 1)
}
