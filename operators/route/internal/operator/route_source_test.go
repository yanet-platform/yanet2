package operator

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
)

// Test_RouteSource_Build_RejectsMixedObservations verifies that concurrent
// publications cannot resolve a route absent from either complete observation.
func Test_RouteSource_Build_RejectsMixedObservations(t *testing.T) {
	table := neigh.NewNeighTable()
	_, err := table.CreateSource("publisher", 100, false)
	require.NoError(t, err)
	address := netip.MustParseAddr("fe80::1")
	observations := []struct {
		Entries map[neigh.Key]neigh.NeighbourEntry
		Links   map[int]string
	}{
		{
			Entries: map[neigh.Key]neigh.NeighbourEntry{{Address: address, Device: "eth1"}: {
				NextHop: address, Ifindex: 8, Priority: 100,
				HardwareRoute: neigh.HardwareRoute{
					Device: "eth1", SourceMAC: [6]byte{2, 0, 0, 0, 0, 1},
					DestinationMAC: [6]byte{2, 0, 0, 0, 0, 2},
				},
			}},
			Links: map[int]string{7: "eth0", 8: "eth1"},
		},
		{
			Entries: map[neigh.Key]neigh.NeighbourEntry{{Address: address, Device: "eth0"}: {
				NextHop: address, Ifindex: 8, Priority: 100,
				HardwareRoute: neigh.HardwareRoute{
					Device: "eth0", SourceMAC: [6]byte{2, 0, 0, 0, 0, 3},
					DestinationMAC: [6]byte{2, 0, 0, 0, 0, 4},
				},
			}},
			Links: map[int]string{7: "eth1", 8: "eth0"},
		},
	}
	ctx := t.Context()
	ribs := newRIBStore()
	holder := ribs.GetOrCreate("route0")
	require.True(t, holder.Update(holder.NewSession(), rib.Route{
		Prefix: netip.MustParsePrefix("2001:db8::/64"), NextHop: address,
		Ifindex: 7, SourceID: rib.RouteSourceBird,
	}))
	source := NewRouteSource(table, ribs, map[string]string{"route0": "publisher"}, "")
	for _, observation := range observations {
		require.NoError(t, table.SwapSource(ctx, "publisher", observation.Entries, observation.Links))
		snapshot := source.Build()
		fib, stats := BuildFIB(snapshot.RIBs["route0"], snapshot, "route0", neigh.DeviceScope{})
		require.Empty(t, fib.Entries)
		require.Equal(t, 1, stats.NeighbourNotFound)
	}

	start := make(chan struct{})
	done := make(chan struct{})
	var workers errgroup.Group
	workers.Go(func() error {
		<-start
		for idx := range 100_000 {
			select {
			case <-done:
				return nil
			default:
			}
			observation := observations[idx%len(observations)]
			if err := table.SwapSource(ctx, "publisher", observation.Entries, observation.Links); err != nil {
				return err
			}
		}
		return nil
	})
	workers.Go(func() error {
		defer close(done)
		close(start)
		for range 32 {
			snapshot := source.Build()
			fib, stats := BuildFIB(snapshot.RIBs["route0"], snapshot, "route0", neigh.DeviceScope{})
			if len(fib.Entries) != 0 || stats.NeighbourNotFound != 1 {
				return fmt.Errorf("mixed observation manufactured forwarding: %+v, stats: %+v", fib, stats)
			}
		}
		return nil
	})
	require.NoError(t, workers.Wait())
}

// Test_RouteSource_Build_IncludesRIBs verifies that the built desired state
// exposes the stored route paths together with their resolved neighbour
// entries.
func Test_RouteSource_Build_IncludesRIBs(t *testing.T) {
	neighbours := neigh.NewNeighTable()
	_, err := neighbours.CreateSource(defaultStaticTable, 100, false)
	require.NoError(t, err)
	entry := neigh.NeighbourEntry{
		NextHop: netip.MustParseAddr("10.0.0.1"),
		HardwareRoute: neigh.HardwareRoute{
			SourceMAC:      [6]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x01},
			DestinationMAC: [6]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x02},
			Device:         "eth0",
		},
		UpdatedAt: time.Now(),
		State:     neigh.NeighbourStatePermanent,
	}
	require.NoError(t, neighbours.Add(defaultStaticTable, []neigh.NeighbourEntry{entry}))

	ribs := newRIBStore()
	source := NewRouteSource(neighbours, ribs, nil, "")
	prefix := netip.MustParsePrefix("10.0.0.0/24")
	ribs.GetOrCreate("route0").AddUnicastRoute(prefix, entry.NextHop, rib.RouteSourceStatic)

	snapshot := source.Build()
	require.Len(t, snapshot.RIBs, 1)
	require.Contains(t, snapshot.RIBs, "route0")
	paths := snapshot.RIBs["route0"][prefix.Bits()][prefix].Routes
	require.Len(t, paths, 1)
	require.Equal(t, entry.NextHop, paths[0].NextHop)
	require.Equal(t, rib.RouteSourceStatic, paths[0].SourceID)
	resolved, ok := snapshot.Neighbours.Lookup(neigh.Key{Address: entry.NextHop, Device: entry.HardwareRoute.Device})
	require.True(t, ok)
	require.Equal(t, entry.HardwareRoute, resolved.HardwareRoute)
}

// Test_RouteSource_Changed_SeesUnreportedChange verifies that a RIB left as
// the last build saw it is not a change, while a route added after it is.
func Test_RouteSource_Changed_SeesUnreportedChange(t *testing.T) {
	ribs := newRIBStore()
	source := NewRouteSource(neigh.NewNeighTable(), ribs, nil, "")
	holder := ribs.GetOrCreate("route0")
	source.Build()
	require.False(t, source.Changed())

	err := holder.AddUnicastRoute(
		netip.MustParsePrefix("10.0.0.0/24"),
		netip.MustParseAddr("10.0.0.1"),
		rib.RouteSourceStatic,
	)
	require.NoError(t, err)

	require.True(t, source.Changed())
}

// Test_RouteSource_ScopedResolution verifies that explicit indices use only
// the selected publisher, and gateway filtering cannot disambiguate an IP.
func Test_RouteSource_ScopedResolution(t *testing.T) {
	for _, tc := range []struct {
		name          string
		source        string
		defaultSource string
		index         uint32
		address       string
		wantDevice    string
	}{
		{name: "first namespace", source: "first", index: 7, address: "fe80::1", wantDevice: "eth0"},
		{name: "second namespace", source: "second", index: 7, address: "fe80::1", wantDevice: "eth1"},
		{name: "local default", defaultSource: "first", index: 7, address: "fe80::1", wantDevice: "eth0"},
		{name: "missing explicit index has no unique fallback", source: "first", index: 8, address: "192.0.2.1"},
		{name: "missing source has no fallback", source: "missing", defaultSource: "first", index: 7, address: "fe80::1"},
		{name: "ambiguous before device filtering", address: "fe80::1"},
		{name: "unique unscoped static", address: "192.0.2.1", wantDevice: "eth0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := neigh.NewNeighTable()
			for source, device := range map[string]string{"first": "eth0", "second": "eth1"} {
				_, err := table.CreateSource(source, 100, false)
				require.NoError(t, err)
				require.NoError(t, table.SwapSource(t.Context(), source, map[neigh.Key]neigh.NeighbourEntry{}, map[int]string{7: device}))
			}
			_, err := table.CreateSource("static", 10, true)
			require.NoError(t, err)
			require.NoError(t, table.Add("static", []neigh.NeighbourEntry{
				{NextHop: netip.MustParseAddr("fe80::1"), HardwareRoute: neigh.HardwareRoute{Device: "eth0"}},
				{NextHop: netip.MustParseAddr("fe80::1"), HardwareRoute: neigh.HardwareRoute{Device: "eth1"}},
				{NextHop: netip.MustParseAddr("192.0.2.1"), HardwareRoute: neigh.HardwareRoute{Device: "eth0"}},
			}))
			ribs := newRIBStore()
			holder := ribs.GetOrCreate("route0")
			session := holder.NewSession()
			require.True(t, holder.Update(session, rib.Route{
				Prefix:  netip.MustParsePrefix("2001:db8::/64"),
				NextHop: netip.MustParseAddr(tc.address), Ifindex: tc.index, SourceID: rib.RouteSourceBird,
			}))
			other := ribs.GetOrCreate("other")
			require.True(t, other.Update(other.NewSession(), rib.Route{
				Prefix:  netip.MustParsePrefix("2001:db8:1::/64"),
				NextHop: netip.MustParseAddr("fe80::1"), Ifindex: 7, SourceID: rib.RouteSourceBird,
			}))
			wiring := map[string]string{"other": "second"}
			if tc.source != "" {
				wiring["route0"] = tc.source
			}
			snapshot := NewRouteSource(table, ribs, wiring, tc.defaultSource).Build()
			otherFIB, _ := BuildFIB(snapshot.RIBs["other"], snapshot, "other", neigh.DeviceScope{})
			require.Len(t, otherFIB.Entries, 1)
			require.Equal(t, "eth1", otherFIB.Entries[0].Nexthops[0].Device)
			devices := []string{"eth0"}
			if tc.wantDevice != "" {
				devices = []string{tc.wantDevice}
			}
			fib, stats := BuildFIB(snapshot.RIBs["route0"], snapshot, "route0", neigh.NewDeviceScope(devices))
			if tc.wantDevice == "" {
				require.Empty(t, fib.Entries)
				require.Equal(t, 1, stats.NeighbourNotFound)
			} else {
				require.Len(t, fib.Entries, 1)
				require.Equal(t, tc.wantDevice, fib.Entries[0].Nexthops[0].Device)
			}
		})
	}
}

// Test_RouteSource_LinksRefreshResolvesRetainedRoute verifies that the next build
// resolves a retained route after a binding update despite a static MAC winner.
func Test_RouteSource_LinksRefreshResolvesRetainedRoute(t *testing.T) {
	table := neigh.NewNeighTable()
	_, err := table.CreateSource("publisher", 100, false)
	require.NoError(t, err)
	_, err = table.CreateSource("static", 10, true)
	require.NoError(t, err)
	address := netip.MustParseAddr("fe80::1")
	require.NoError(t, table.Add("static", []neigh.NeighbourEntry{
		{NextHop: address, HardwareRoute: neigh.HardwareRoute{
			Device: "eth0", SourceMAC: [6]byte{2, 0, 0, 0, 0, 1}, DestinationMAC: [6]byte{2, 0, 0, 0, 0, 2},
		}},
	}))
	ribs := newRIBStore()
	holder := ribs.GetOrCreate("route0")
	session := holder.NewSession()
	require.True(t, holder.Update(session, rib.Route{
		Prefix: netip.MustParsePrefix("2001:db8::/64"), NextHop: address,
		Ifindex: 7, SourceID: rib.RouteSourceBird,
	}))
	source := NewRouteSource(table, ribs, nil, "publisher")
	before := source.Build()
	fib, _ := BuildFIB(before.RIBs["route0"], before, "route0", neigh.DeviceScope{})
	require.Empty(t, fib.Entries)
	require.NoError(t, table.SwapSource(t.Context(), "publisher", map[neigh.Key]neigh.NeighbourEntry{}, map[int]string{7: "eth0"}))
	after := source.Build()
	fib, _ = BuildFIB(after.RIBs["route0"], after, "route0", neigh.DeviceScope{})
	require.Len(t, fib.Entries, 1)
	require.Equal(t, "eth0", fib.Entries[0].Nexthops[0].Device)
	require.True(t, holder.IsActive(session))
}
