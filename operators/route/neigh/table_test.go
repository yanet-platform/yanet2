package neigh

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sync/errgroup"
)

// Test_NeighTable_ViewWithLinks_Coherent verifies that concurrent replacements
// cannot combine link bindings and merged entries from different table states.
func Test_NeighTable_ViewWithLinks_Coherent(t *testing.T) {
	table := NewNeighTable()
	mustCreateSource(t, table, "publisher", 100, false)
	address := netip.MustParseAddr("fe80::1")
	observations := []struct {
		Entries map[Key]NeighbourEntry
		Links   map[int]string
	}{
		{
			Entries: map[Key]NeighbourEntry{{Address: address, Device: "eth1"}: {
				NextHop: address, Ifindex: 8, Priority: 100,
				HardwareRoute: HardwareRoute{Device: "eth1", DestinationMAC: [6]byte{2, 0, 0, 0, 0, 1}},
			}},
			Links: map[int]string{7: "eth0", 8: "eth1"},
		},
		{
			Entries: map[Key]NeighbourEntry{{Address: address, Device: "eth0"}: {
				NextHop: address, Ifindex: 8, Priority: 100,
				HardwareRoute: HardwareRoute{Device: "eth0", DestinationMAC: [6]byte{2, 0, 0, 0, 0, 2}},
			}},
			Links: map[int]string{7: "eth1", 8: "eth0"},
		},
	}
	ctx := t.Context()
	require.NoError(t, table.SwapSource(ctx, "publisher", observations[0].Entries, observations[0].Links))
	var workers errgroup.Group
	workers.Go(func() error {
		for idx := range 2000 {
			observation := observations[idx%len(observations)]
			if err := table.SwapSource(ctx, "publisher", observation.Entries, observation.Links); err != nil {
				return err
			}
		}
		return nil
	})
	workers.Go(func() error {
		for range 2000 {
			merged, bindings := table.ViewWithLinks()
			if merged.Len() != 1 {
				return fmt.Errorf("expected one merged neighbour, got %d", merged.Len())
			}
			for key, entry := range merged.Iter() {
				device, ok := bindings["publisher"].Lookup(entry.Ifindex)
				if !ok || device != key.Device || device != entry.HardwareRoute.Device {
					return fmt.Errorf(
						"incoherent neighbour %v: ifindex=%d, binding_present=%t, binding=%q, key_device=%q, hardware_device=%q",
						key, entry.Ifindex, ok, device, key.Device, entry.HardwareRoute.Device,
					)
				}
				unresolved, ok := bindings["publisher"].Lookup(7)
				if !ok || unresolved == device {
					return fmt.Errorf(
						"expected binding for ifindex=7 to differ from neighbour binding: binding_present=%t, binding=%q, neighbour_ifindex=%d, neighbour_binding=%q",
						ok, unresolved, entry.Ifindex, device,
					)
				}
			}
		}
		return nil
	})
	require.NoError(t, workers.Wait())
}

// Test_NeighTable_ViewWithLinks_RetainsViews verifies that captured neighbours
// and bindings survive replacement and deletion of their source.
func Test_NeighTable_ViewWithLinks_RetainsViews(t *testing.T) {
	table := NewNeighTable()
	mustCreateSource(t, table, "publisher", 100, false)
	entry := makeEntry("192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, 100)
	entry.HardwareRoute.Device = "eth0"
	key := Key{Address: entry.NextHop, Device: "eth0"}
	require.NoError(t, table.SwapSource(t.Context(), "publisher", map[Key]NeighbourEntry{key: entry}, map[int]string{7: "eth0"}))
	merged, links := table.ViewWithLinks()

	require.NoError(t, table.SwapSource(t.Context(), "publisher", map[Key]NeighbourEntry{}, map[int]string{7: "eth1"}))
	require.NoError(t, table.DeleteSource("publisher"))

	actual, ok := merged.Lookup(key)
	require.True(t, ok)
	require.Equal(t, entry.HardwareRoute, actual.HardwareRoute)
	device, ok := links["publisher"].Lookup(7)
	require.True(t, ok)
	require.Equal(t, "eth0", device)
	current, bindings := table.ViewWithLinks()
	require.Zero(t, current.Len())
	require.NotContains(t, bindings, "publisher")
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

// Test_NeighTable_SwapSource_CancelledWhileWaitingPreservesObservation
// verifies that lock contention cannot commit a cancelled table replacement.
func Test_NeighTable_SwapSource_CancelledWhileWaitingPreservesObservation(t *testing.T) {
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
		result <- m.SwapSource(observation, "publisher", sourceEntries(map[netip.Addr]NeighbourEntry{}), nil)
	}()
	<-observation.Checked
	cancel()
	m.mu.Unlock()
	require.ErrorIs(t, <-result, context.Canceled)
	view, ok := m.SourceView("publisher")
	require.True(t, ok)
	actual, ok := view.Lookup(Key{Address: entry.NextHop, Device: entry.HardwareRoute.Device})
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
	require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
		netip.MustParseAddr("10.0.0.1"): makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 100),
	}), nil))

	// Add the same IP with priority 10 to static.
	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 10)}))

	// Merged view should pick static (priority 10 < 100).
	view := nt.View()
	entry, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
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
	require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
		netip.MustParseAddr("10.0.0.1"): makeEntry("10.0.0.1", [6]byte{0xDD, 0xDD, 0xDD, 0xDD, 0xDD, 0xDD}, 50),
	}), nil))

	view := nt.View()
	entry, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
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
	e, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)
	require.Equal(t, uint32(42), e.Priority)
}

func TestNeighTableRemoveEntry(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 10, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))

	view := nt.View()
	_, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)

	require.NoError(t, nt.Remove("static", []netip.Addr{netip.MustParseAddr("10.0.0.1")}))

	view = nt.View()
	_, ok = view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.False(t, ok)
}

func TestNeighTableRemoveEntryFallsBack(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "static", 10, true)
	mustCreateSource(t, nt, "kernel", 100, true)

	// Both sources have the same IP.
	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
	require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
		netip.MustParseAddr("10.0.0.1"): makeEntry("10.0.0.1", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 100),
	}), nil))

	// Remove from static -> kernel should take over.
	require.NoError(t, nt.Remove("static", []netip.Addr{netip.MustParseAddr("10.0.0.1")}))

	view := nt.View()
	entry, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)
	require.Equal(t, "kernel", entry.Source)
	require.Equal(t, uint32(100), entry.Priority)
}

func TestNeighTableSourceView(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)
	mustCreateSource(t, nt, "static", 10, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
	require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
		netip.MustParseAddr("10.0.0.2"): makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 100),
	}), nil))

	// Source view for static should only contain 10.0.0.1.
	sv, ok := nt.SourceView("static")
	require.True(t, ok)
	require.Equal(t, 1, sv.Len())
	_, ok = sv.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)

	// Source view for kernel should only contain 10.0.0.2.
	sv, ok = nt.SourceView("kernel")
	require.True(t, ok)
	require.Equal(t, 1, sv.Len())
	_, ok = sv.Lookup(Key{Address: netip.MustParseAddr("10.0.0.2")})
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

			require.Equal(t, sourceEntries(map[netip.Addr]NeighbourEntry{kept.NextHop: kept}), maps.Collect(view.Iter()))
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
	_, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.True(t, ok)

	require.NoError(t, nt.DeleteSource("custom"))

	view = nt.View()
	_, ok = view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.1")})
	require.False(t, ok)
}

func TestNeighTableAddToNonExistentSource(t *testing.T) {
	nt := NewNeighTable()

	require.Error(t, nt.Add("nonexistent", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
}

func TestNeighTableSwapSourceNonExistent(t *testing.T) {
	nt := NewNeighTable()

	require.Error(t, nt.SwapSource(t.Context(), "nonexistent", sourceEntries(map[netip.Addr]NeighbourEntry{}), nil))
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

	_, ok := view.Lookup(Key{Address: netip.MustParseAddr("10.0.0.2")})
	require.True(t, ok)
}

func TestNeighTableListSources(t *testing.T) {
	nt := NewNeighTable()
	mustCreateSource(t, nt, "kernel", 100, true)
	mustCreateSource(t, nt, "static", 10, true)

	require.NoError(t, nt.Add("static", []NeighbourEntry{makeEntry("10.0.0.1", [6]byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA, 0xAA}, 10)}))
	require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
		netip.MustParseAddr("10.0.0.2"): makeEntry("10.0.0.2", [6]byte{0xBB, 0xBB, 0xBB, 0xBB, 0xBB, 0xBB}, 100),
		netip.MustParseAddr("10.0.0.3"): makeEntry("10.0.0.3", [6]byte{0xCC, 0xCC, 0xCC, 0xCC, 0xCC, 0xCC}, 100),
	}), nil))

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

// Test_NeighTable_OnChanged_FiresOnlyOnRouteOrBindingChange verifies that
// the change hook fires once when merged hardware routes or source-local
// bindings change, and otherwise stays silent.
func Test_NeighTable_OnChanged_FiresOnlyOnRouteOrBindingChange(t *testing.T) {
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
		require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
			nexthop: kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE)),
		}), nil))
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
				return nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
					nexthop: kernelEntry(macA, NeighbourState(netlink.NUD_STALE)),
				}), nil)
			},
			wantFired: false,
		},
		{
			name:  "destination mac changes",
			setup: seedKernel,
			mutate: func(nt *NeighTable) error {
				return nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
					nexthop: kernelEntry(macB, NeighbourState(netlink.NUD_REACHABLE)),
				}), nil)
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
				return nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{}), nil)
			},
			wantFired: false,
		},
		{
			name:  "bindings change beneath a static winner",
			setup: seedStaticOverKernel,
			mutate: func(nt *NeighTable) error {
				return nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
					nexthop: kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE)),
				}), map[int]string{7: "eth0"})
			},
			wantFired: true,
		},
		{
			name: "unchanged bindings beneath a static winner",
			setup: func(t *testing.T, nt *NeighTable) {
				seedStaticOverKernel(t, nt)
				require.NoError(t, nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
					nexthop: kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE)),
				}), map[int]string{7: "eth0"}))
			},
			mutate: func(nt *NeighTable) error {
				return nt.SwapSource(t.Context(), "kernel", sourceEntries(map[netip.Addr]NeighbourEntry{
					nexthop: kernelEntry(macA, NeighbourState(netlink.NUD_REACHABLE)),
				}), map[int]string{7: "eth0"})
			},
			wantFired: false,
		},
		{
			name: "source with bindings deleted beneath a static winner",
			setup: func(t *testing.T, nt *NeighTable) {
				seedStaticOverKernel(t, nt)
				mustCreateSource(t, nt, "extra", 200, false)
				require.NoError(t, nt.SwapSource(t.Context(), "extra", map[Key]NeighbourEntry{}, map[int]string{7: "eth0"}))
			},
			mutate: func(nt *NeighTable) error {
				return nt.DeleteSource("extra")
			},
			wantFired: true,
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
				require.Equal(t, 1, fired, "the hook must fire once for a merged hardware route or source binding change")
			} else {
				require.Zero(t, fired, "the hook must stay silent when merged hardware routes and source bindings are intact")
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

// sourceEntries gives legacy single-address fixtures their exact device keys.
func sourceEntries(entries map[netip.Addr]NeighbourEntry) map[Key]NeighbourEntry {
	result := map[Key]NeighbourEntry{}
	for address, entry := range entries {
		result[Key{Address: address, Device: entry.HardwareRoute.Device}] = entry
	}
	return result
}

// Test_NeighTable_ScopedMerge verifies that priority is pair-local and mapped
// IPv4 entries share the canonical address without collapsing distinct devices.
func Test_NeighTable_ScopedMerge(t *testing.T) {
	table := NewNeighTable()
	mustCreateSource(t, table, "kernel", 100, true)
	mustCreateSource(t, table, "static", 10, true)
	entry := makeEntry("::ffff:192.0.2.1", [6]byte{2, 0, 0, 0, 0, 1}, 0)
	entry.HardwareRoute.Device = "eth0"
	other := entry
	other.HardwareRoute.Device = "eth1"
	require.NoError(t, table.Add("kernel", []NeighbourEntry{entry, other}))
	entry.NextHop = netip.MustParseAddr("192.0.2.1")
	entry.HardwareRoute.DestinationMAC[5] = 2
	require.NoError(t, table.Add("static", []NeighbourEntry{entry}))

	view := table.View()
	require.Equal(t, 2, view.Len())
	for device, source := range map[string]string{"eth0": "static", "eth1": "kernel"} {
		actual, ok := view.Lookup(Key{Address: entry.NextHop, Device: device})
		require.True(t, ok)
		require.Equal(t, source, actual.Source)
		require.Equal(t, entry.NextHop, actual.NextHop)
	}
}

// Test_NeighTable_ScopedRemoval verifies that exact removal preserves sibling
// devices, while legacy bulk removal remains IP-wide and source-local.
func Test_NeighTable_ScopedRemoval(t *testing.T) {
	table := NewNeighTable()
	source := mustCreateSource(t, table, "kernel", 100, true)
	mustCreateSource(t, table, "static", 10, true)
	entry := makeEntry("fe80::1", [6]byte{2, 0, 0, 0, 0, 1}, 0)
	entry.HardwareRoute.Device = "eth0"
	other := entry
	other.HardwareRoute.Device = "eth1"
	require.NoError(t, table.SwapSource(t.Context(), "kernel", map[Key]NeighbourEntry{}, map[int]string{7: "eth0"}))
	require.NoError(t, table.Add("kernel", []NeighbourEntry{entry, other}))
	require.NoError(t, table.Add("static", []NeighbourEntry{entry}))
	require.NoError(t, table.RemoveScoped("kernel", []Key{{Address: entry.NextHop, Device: "eth0"}}))
	require.Equal(t, 1, source.Cache.View().Len())
	_, ok := source.Cache.View().Lookup(Key{Address: entry.NextHop, Device: "eth1"})
	require.True(t, ok)
	require.NoError(t, table.Add("kernel", []NeighbourEntry{entry}))
	require.NoError(t, table.Remove("kernel", []netip.Addr{entry.NextHop}))
	require.Zero(t, source.Cache.View().Len())
	require.Equal(t, 1, table.View().Len())
	device, ok := source.Links.View().Lookup(7)
	require.True(t, ok)
	require.Equal(t, "eth0", device)
}
