//go:build linux && (amd64 || arm64)

package routeshm_test

import (
	"fmt"
	"iter"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// distinctRoutes returns an entry per hardware route of that many, each a
// /32 of its own through port0.
func distinctRoutes(count int) []routeshm.Entry {
	entries := make([]routeshm.Entry, count)
	for idx := range count {
		address := netip.AddrFrom4([4]byte{10, 0, byte(idx >> 8), byte(idx)})
		nexthop := routeshm.Nexthop{DstMAC: [6]byte{0x02, 0, 0, 0, byte(idx >> 8), byte(idx)}, SrcMAC: local, Device: "port0"}
		entries[idx] = routeshm.Entry{Start: address, End: address, Nexthops: []routeshm.Nexthop{nexthop}}
	}
	return entries
}

// Test_NewFIB_RefusesBeforeAllocating verifies that an object name the
// build cannot take, or no entries iterator, is refused before anything
// is allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewFIB_RefusesBeforeAllocating(t *testing.T) {
	entries := slices.Values([]routeshm.Entry{prefixEntry("10.0.0.0/8", hop(1, "port0", ""))})
	cases := []struct {
		name    string
		object  string
		entries iter.Seq[routeshm.Entry]
		want    error
	}{
		{
			name:    "object name without room for its terminator",
			object:  strings.Repeat("r", len(layout.CpObject{}.Name)),
			entries: entries,
			want:    cpconfig.ErrInvalidName,
		},
		{name: "object name with a NUL byte", object: "route\x000", entries: entries, want: cpconfig.ErrInvalidName},
		{name: "no entries iterator", object: "route0", want: routeshm.ErrInvalidTable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := routeshm.NewFIB(&agent.Agent{}, tc.object, tableDevices, tc.entries, nil)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewFIB_RefusedTableGivesBackEveryByte verifies that an entry the
// build cannot take refuses the table and frees all the build took.
//
// The bad entry comes after a table whose routes, lists, counters and
// trees are built already, so the refusal comes mid-walk. The agent gets
// back every byte, its memory contexts unlinked and its hold returned.
func Test_NewFIB_RefusedTableGivesBackEveryByte(t *testing.T) {
	cases := []struct {
		name  string
		entry routeshm.Entry
		want  error
	}{
		{
			name:  "range of an invalid address",
			entry: routeshm.Entry{End: netip.MustParseAddr("10.0.0.1"), Nexthops: []routeshm.Nexthop{hop(1, "port0", "")}},
			want:  routeshm.ErrInvalidTable,
		},
		{
			name: "range of two address families",
			entry: routeshm.Entry{
				Start: netip.MustParseAddr("10.0.0.0"), End: netip.MustParseAddr("::ffff:10.0.0.255"), Nexthops: []routeshm.Nexthop{hop(1, "port0", "")},
			},
			want: routeshm.ErrInvalidTable,
		},
		{
			name: "range starting past its end",
			entry: routeshm.Entry{
				Start: netip.MustParseAddr("10.0.0.2"), End: netip.MustParseAddr("10.0.0.1"), Nexthops: []routeshm.Nexthop{hop(1, "port0", "")},
			},
			want: routeshm.ErrInvalidTable,
		},
		{
			name:  "reversed range of an entry without nexthops",
			entry: routeshm.Entry{Start: netip.MustParseAddr("fd00::2"), End: netip.MustParseAddr("fd00::1")},
			want:  routeshm.ErrInvalidTable,
		},
		{name: "nexthop on no device", entry: prefixEntry("10.0.0.0/8", hop(9, "", "")), want: routeshm.ErrInvalidTable},
		{
			name:  "nexthop on a device absent from the table",
			entry: prefixEntry("10.0.0.0/8", hop(9, "port9", "")),
			want:  routeshm.ErrInvalidTable,
		},
		{
			name:  "counter name without room for its terminator",
			entry: prefixEntry("10.0.0.0/8", hop(9, "port0", strings.Repeat("c", len(layout.Counter{}.Name)))),
			want:  cpconfig.ErrInvalidName,
		},
		{
			name:  "counter name with a NUL byte",
			entry: prefixEntry("10.0.0.0/8", hop(9, "port0", "nexthop\x00a")),
			want:  cpconfig.ErrInvalidName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(16 * datasize.MB)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

			object, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(append(exhaustingEntries(), tc.entry)), nil)

			require.ErrorIs(t, err, tc.want)
			require.Nil(t, object)
			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_NewFIB_RefusesRoutesPastTheLimit verifies that a table naming one
// distinct hardware route more than a table indexes is refused as too
// many nexthops, and frees all the build took.
func Test_NewFIB_RefusesRoutesPastTheLimit(t *testing.T) {
	owner := newOwner(16 * datasize.MB)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

	entries := distinctRoutes(routeshm.MaxRoutes + 1)
	// Reject the excess route before registering its counter.
	entries[routeshm.MaxRoutes].Nexthops[0].Counter = strings.Repeat("x", len(layout.Counter{}.Name))
	object, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(entries), nil)

	require.ErrorIs(t, err, routeshm.ErrTooManyNexthops)
	require.Nil(t, object)
	requireAgentAsFound(t, owner, free)
}

// Test_NewFIB_TakesRoutesUpToTheLimit verifies that a table of exactly as
// many distinct hardware routes as one table indexes builds.
func Test_NewFIB_TakesRoutesUpToTheLimit(t *testing.T) {
	object := newTable(t, newOwner(16*datasize.MB), distinctRoutes(routeshm.MaxRoutes)...)

	require.EqualValues(t, routeshm.MaxRoutes, object.Fib.RouteCount)
}

// Test_NewFIB_MapsEveryEntryOfALargeTable verifies that every entry of a
// streamed table of many entries maps its range to its own list.
//
// The entries are host routes two addresses apart over two alternating
// nexthop sets, one late entry without nexthops, so each of the others is
// a range of its own and the walk spans many tree pages.
func Test_NewFIB_MapsEveryEntryOfALargeTable(t *testing.T) {
	const count = 1<<16 + 3
	sets := [][]routeshm.Nexthop{{hop(1, "port0", "")}, {hop(2, "port1", ""), hop(3, "port0", "")}}
	entries := make([]routeshm.Entry, count)
	for idx := range count {
		address := netip.AddrFrom4([4]byte{10, byte(idx >> 15), byte(idx >> 7), byte(idx << 1)})
		entries[idx] = routeshm.Entry{Start: address, End: address, Nexthops: sets[idx%2]}
	}
	entries[1<<16].Nexthops = nil
	object := newTable(t, newOwner(64*datasize.MB), entries...)

	var want, got []uint32
	for idx := range count {
		if idx != 1<<16 {
			want = append(want, uint32(idx%2))
		}
	}
	lpm.Ranges(&object.Fib.LpmV4, 4, func(_, _ []byte, list uint32) {
		got = append(got, list)
	})
	require.Equal(t, want, got)
}

// Test_NewFIB_TakesUnreachedCountersOffRoutes verifies that a table keeps
// and counts a route no range reaches any more but takes its counter off
// it, and that the counter stays registered for a later table to go on with.
func Test_NewFIB_TakesUnreachedCountersOffRoutes(t *testing.T) {
	object, facts, err := routeshm.NewFIB(newOwner(4*datasize.MB), "route0", tableDevices, slices.Values([]routeshm.Entry{
		prefixEntry("10.0.0.0/24", hop(0x0a, "port0", "nexthop_covered")),
		prefixEntry("10.0.0.0/16", hop(0x0b, "port1", "nexthop_covering")),
		prefixEntry("fd00::/16", hop(0x0c, "port0", "nexthop_v6")),
	}), nil)
	require.NoError(t, err)

	require.Equal(t, routeshm.TableFacts{RangesV4: 1, RangesV6: 1, Routes: 3}, facts)
	fib := &fibObjectOf(object).Fib
	var counters []uint64
	for _, route := range sliceOf(fib.Routes.Get(), fib.RouteCount) {
		counters = append(counters, route.CounterId)
	}
	require.Equal(t, []uint64{layout.CounterInvalid, 1, 2}, counters)
	require.Equal(t, []string{"nexthop_covered", "nexthop_covering", "nexthop_v6"}, counterNames(&object.LinkCounterRegistry))
}

// Test_NewFIB_WritesRoutesAndListsInEntryOrder verifies that the table
// holds its hardware routes and route lists in entry order.
//
// Routes come in the order the entries first name them, each with the
// index of its device in the table given and its counter, an equal name
// sharing one and none for an empty name; a set of routes named again in
// another order reuses its list, a member named twice counts once,
// members ascending, and an entry without nexthops adds nothing.
func Test_NewFIB_WritesRoutesAndListsInEntryOrder(t *testing.T) {
	first, second := hop(0x0a, "port0", "nexthop_a"), hop(0x0b, "port1", "")
	object := newTable(t, newOwner(4*datasize.MB),
		prefixEntry("10.0.0.0/8", second, first),
		prefixEntry("10.1.0.0/16", first, second),
		prefixEntry("192.0.2.0/24"),
		prefixEntry("2001:db8::/32", hop(0x0c, "port0", "nexthop_a")),
		prefixEntry("::/0", second, second),
	)
	fib := &object.Fib

	route := func(number byte, device uint64, counter uint64) layout.Route {
		return layout.Route{
			DstAddr:   layout.EtherAddr{Addr: neighbour(number)},
			SrcAddr:   layout.EtherAddr{Addr: local},
			DeviceId:  device,
			CounterId: counter,
		}
	}
	require.Equal(t, []layout.Route{
		route(0x0b, 2, layout.CounterInvalid),
		route(0x0a, 1, 0),
		route(0x0c, 1, 0),
	}, sliceOf(fib.Routes.Get(), fib.RouteCount), "the routes")
	require.Equal(t, []layout.RouteList{
		{Start: 0, Count: 2},
		{Start: 2, Count: 1},
		{Start: 3, Count: 1},
	}, sliceOf(fib.RouteLists.Get(), fib.RouteListCount), "the route lists")
	require.Equal(t, []uint64{0, 1, 2, 0}, sliceOf(fib.RouteIndexes.Get(), fib.RouteIndexCount), "the route indexes")
	require.Equal(t, []string{"nexthop_a"}, counterNames(&object.CpObject.LinkCounterRegistry), "the link counters")
	require.Zero(t, object.CpObject.CounterRegistry.Count, "the object's own counters")
}

// Test_NewFIB_HoldsNothingWithoutEntries verifies that an empty table
// holds its two trees of a root page each and no array.
func Test_NewFIB_HoldsNothingWithoutEntries(t *testing.T) {
	fib := &newTable(t, newOwner(4*datasize.MB)).Fib

	require.Zero(t, fib.RouteCount)
	require.True(t, fib.Routes.IsNil())
	require.Zero(t, fib.RouteListCount)
	require.True(t, fib.RouteLists.IsNil())
	require.Zero(t, fib.RouteIndexCount)
	require.True(t, fib.RouteIndexes.IsNil())
	require.EqualValues(t, 1, fib.LpmV4.Pages.ElemLen)
	require.EqualValues(t, 1, fib.LpmV6.Pages.ElemLen)
}

// contextNames returns the sorted names of a memory context's children.
func contextNames(context *layout.MemoryContext) []string {
	var names []string
	for child := context.FirstChild.Get(); child != nil; child = child.NextSibling.Get() {
		names = append(names, shm.String(child.Name[:]))
	}
	slices.Sort(names)
	return names
}

// Test_NewFIB_NamesMemoryContexts verifies that the object's memory sits
// under the agent's in a context of the object's name, and its trees' in
// contexts named after their address family.
func Test_NewFIB_NamesMemoryContexts(t *testing.T) {
	owner := newOwner(4 * datasize.MB)
	object := newTable(t, owner, prefixEntry("10.0.0.0/8", hop(1, "port0", "")))

	require.Equal(t, []string{"route0"}, contextNames(&owner.Agent.MemoryContext))
	require.Equal(t, []string{"lpm_v4", "lpm_v6"}, contextNames(&object.CpObject.Entity.MemoryContext))
}

// exhaustingEntries returns a table of both families whose arrays all grow
// past a doubling: five routes, four lists and nine indexes.
func exhaustingEntries() []routeshm.Entry {
	return []routeshm.Entry{
		prefixEntry("10.0.0.0/8", hop(1, "port0", "nexthop_a"), hop(2, "port1", "")),
		prefixEntry("10.1.0.0/16", hop(3, "port0", "nexthop_c"), hop(4, "port1", "nexthop_a"), hop(1, "port0", "")),
		prefixEntry("2001:db8::/32", hop(5, "port1", ""), hop(2, "port1", ""), hop(3, "port0", "")),
		prefixEntry("::/0", hop(1, "port0", "")),
	}
}

// Test_NewFIB_ExhaustedAgentFreesEverything verifies that a table build
// failing at any of its allocations fails as exhausted and leaves no
// trace.
//
// The steps run through the object's block, the link counters, the
// growths of the three arrays and both trees' pages and extent tables.
// The agent gets back every byte, its memory contexts unlinked and its
// hold returned.
func Test_NewFIB_ExhaustedAgentFreesEverything(t *testing.T) {
	owner := newOwner(4 * datasize.MB)
	entries := exhaustingEntries()

	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		object, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(entries), nil)
		if err == nil {
			err = routeshm.FreeFIB(object)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})
}

// Test_NewFIB_ExhaustedTreeFreesEverything verifies that a table build
// whose first tree, or whose second tree after the first, cannot get its
// pages or their extent table fails as exhausted and gives back every
// byte, the first tree's freed once.
//
// An empty table's trees hold a root page each. The agent keeps blocks
// for the object and the trees' requests before the failing one only.
func Test_NewFIB_ExhaustedTreeFreesEverything(t *testing.T) {
	object := unsafe.Sizeof(layout.RouteFibObject{})
	page := unsafe.Sizeof(layout.LpmPage{})
	extent := unsafe.Sizeof(layout.ShmVmapExtent{})
	cases := []struct {
		name string
		kept []uintptr
	}{
		{name: "first tree's pages", kept: []uintptr{object}},
		{name: "first tree's extent table", kept: []uintptr{object, page}},
		{name: "second tree's pages", kept: []uintptr{object, page, extent}},
		{name: "second tree's extent table", kept: []uintptr{object, page, extent, page}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(4 * datasize.MB)
			restore := nativetest.LeaveOnly(t, &owner.Agent.BlockAllocator, tc.kept...)
			defer restore()
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

			_, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values([]routeshm.Entry(nil)), nil)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_FreeFIB_GivesAgentBackEveryByte verifies that a table's free leaves
// the agent as the build found it.
//
// The sizes leave the arrays on and off their powers of two, so each must
// go back at the capacity it grew to.
func Test_FreeFIB_GivesAgentBackEveryByte(t *testing.T) {
	cases := []struct {
		name    string
		entries []routeshm.Entry
		hosts   []routeshm.Host
	}{
		{name: "no entries"},
		{name: "hosts past a doubling", hosts: []routeshm.Host{
			{Address: netip.MustParseAddr("10.0.0.1"), Nexthop: hop(1, "port0", "")},
			{Address: netip.MustParseAddr("fd00::1"), Nexthop: hop(2, "port0", "")},
			{Address: netip.MustParseAddr("10.0.0.2"), Nexthop: hop(3, "port0", "")},
		}},
		{name: "one route", entries: distinctRoutes(1)},
		{name: "routes of both families past a doubling", entries: exhaustingEntries()},
		{name: "seventeen routes", entries: distinctRoutes(17)},
		{name: "routes up to the limit", entries: distinctRoutes(routeshm.MaxRoutes)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(16 * datasize.MB)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			object, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(tc.entries), slices.Values(tc.hosts))
			require.NoError(t, err)

			require.NoError(t, routeshm.FreeFIB(object))

			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_FreeFIB_RefusedWhilePublishedThenFreed verifies that a published
// table is found by its type and name, refused as still referenced until
// it is deleted, and then frees, giving its agent back every byte.
func Test_FreeFIB_RefusedWhilePublishedThenFreed(t *testing.T) {
	dataplane := newRouteDataplane(t)
	instance := dataplane.Instance()
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	object, _, err := routeshm.NewFIB(dataplane.owner, "route0", tableDevices, slices.Values(exhaustingEntries()), nil)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, dataplane.deliver()))
	generation, err := instance.Pin()
	require.NoError(t, err)
	published := generation.LookupObject("route_fib", "route0")
	generation.Release()
	require.Same(t, object, published)

	require.ErrorIs(t, routeshm.FreeFIB(object), cpconfig.ErrStillReferenced)

	require.NoError(t, cpconfig.DeleteObject(instance, "route_fib", "route0", dataplane.deliver()))
	require.NoError(t, routeshm.FreeFIB(object))
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator), "the agent's free bytes")
}

// splitTable returns the entries of a table whose trees each hold two and a
// half of the pages a dataplane maps slices at, and the entries a read of
// the table gives back.
//
// The extents of such a tree take three of those pages where one block
// would take four, so it splits for any base page size up to 64 KiB. A /25
// of a distinct second octet takes two tree pages below two shared ones,
// and a /56 of a distinct sixth byte one below six.
func splitTable(pageSize uint64) (int, []routeshm.Entry, []routeshm.FIBEntry) {
	pages := int(5 * pageSize / 2 / uint64(unsafe.Sizeof(layout.LpmPage{})))
	var entries []routeshm.Entry
	var want []routeshm.FIBEntry
	for idx := range (pages - 2) / 2 {
		entries = append(entries, prefixEntry(fmt.Sprintf("10.%d.0.0/25", idx), hop(1, "port0", "")))
		from, to := fmt.Sprintf("10.%d.0.0", idx), fmt.Sprintf("10.%d.0.127", idx)
		want = append(want, fibEntry(routeshm.AddressFamilyIPv4, from, to, fibHop(1, "port0", "")))
	}
	for idx := range pages - 6 {
		entries = append(entries, prefixEntry(fmt.Sprintf("2001:db8:%x::/56", idx), hop(1, "port0", "")))
		from := fmt.Sprintf("2001:db8:%x::", idx)
		to := fmt.Sprintf("2001:db8:%x:ff:ffff:ffff:ffff:ffff", idx)
		want = append(want, fibEntry(routeshm.AddressFamilyIPv6, from, to, fibHop(1, "port0", "")))
	}
	return pages, entries, want
}

// Test_FreeFIB_SplitTreesGiveBackEveryByte verifies that a published
// table whose trees split into several extents reads back the entries it
// was built of, and that its free after its delete gives the agent back
// every byte.
func Test_FreeFIB_SplitTreesGiveBackEveryByte(t *testing.T) {
	dataplane := newRouteDataplane(t)
	instance := dataplane.Instance()
	free := shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator)
	pages, entries, want := splitTable(instance.Dp.VmapPageSize)
	module, table, err := routeshm.NewModule(dataplane.owner, "route0", []string{"port0"})
	require.NoError(t, err)
	object, _, err := routeshm.NewFIB(dataplane.owner, "route0", table, slices.Values(entries), nil)
	require.NoError(t, err)
	fib := &fibObjectOf(object).Fib
	require.EqualValues(t, pages, fib.LpmV4.Pages.ElemLen, "IPv4 tree pages")
	require.EqualValues(t, pages, fib.LpmV6.Pages.ElemLen, "IPv6 tree pages")
	require.Greater(t, len(pageExtents(&fib.LpmV4)), 1, "IPv4 tree extents")
	require.Greater(t, len(pageExtents(&fib.LpmV6)), 1, "IPv6 tree extents")
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, dataplane.deliver()))
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))

	read, err := routeshm.ReadFIB(instance, "route0")
	require.NoError(t, err)
	require.Equal(t, want, read.Entries)

	require.NoError(t, cpconfig.DeleteModule(instance, "route", "route0", dataplane.deliver()))
	require.NoError(t, cpconfig.DeleteObject(instance, "route_fib", "route0", dataplane.deliver()))
	require.NoError(t, routeshm.FreeModule(module))
	require.NoError(t, routeshm.FreeFIB(object))
	require.Equal(t, free, shmalloc.FreeSize(&dataplane.owner.Agent.BlockAllocator), "the agent's free bytes")
}

// pageExtents returns the extents the pages of a tree lie in.
func pageExtents(tree *layout.Lpm) []shm.VMapExtent {
	return (*shm.VSlice[layout.LpmPage])(unsafe.Pointer(&tree.Pages)).ExtentTable()
}

// viewPages returns how many tree pages the extents of a tree hold, the
// view the table's commit bounds the tree's page count by.
func viewPages(tree *layout.Lpm) uint64 {
	var bytes uint64
	extents := pageExtents(tree)
	for idx := range extents {
		bytes += uint64(extents[idx].Bytes)
	}
	return bytes / uint64(unsafe.Sizeof(layout.LpmPage{}))
}

// Test_UpdateObjects_RefusesTreePastItsView verifies that a table whose
// tree counts a page more than its extents hold refuses the generation
// with EINVAL, naming the table, and that the table it would replace stays
// published.
//
// No build writes such a tree, so each case raises the count once the
// table is built: of a tree in one block, and of one split into extents.
func Test_UpdateObjects_RefusesTreePastItsView(t *testing.T) {
	cases := []struct {
		name    string
		entries func(pageSize uint64) []routeshm.Entry
		tree    func(fib *layout.RouteFib) *layout.Lpm
	}{
		{
			name: "ipv4 tree in one block",
			entries: func(uint64) []routeshm.Entry {
				return []routeshm.Entry{prefixEntry("10.0.0.0/8", hop(1, "port0", ""))}
			},
			tree: func(fib *layout.RouteFib) *layout.Lpm { return &fib.LpmV4 },
		},
		{
			name: "ipv6 tree in several extents",
			entries: func(pageSize uint64) []routeshm.Entry {
				_, entries, _ := splitTable(pageSize)
				return entries
			},
			tree: func(fib *layout.RouteFib) *layout.Lpm { return &fib.LpmV6 },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataplane := newRouteDataplane(t)
			instance := dataplane.Instance()
			entries := tc.entries(instance.Dp.VmapPageSize)
			module, table, err := routeshm.NewModule(dataplane.owner, "route0", []string{"port0"})
			require.NoError(t, err)
			published, _, err := routeshm.NewFIB(dataplane.owner, "route0", table, slices.Values(entries), nil)
			require.NoError(t, err)
			require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{published}, dataplane.deliver()))
			require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))
			object, _, err := routeshm.NewFIB(dataplane.owner, "route0", table, slices.Values(entries), nil)
			require.NoError(t, err)
			tree := tc.tree(&fibObjectOf(object).Fib)
			pages := &tree.Pages
			built := pages.ElemLen
			pages.ElemLen = viewPages(tree) + 1

			err = cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, dataplane.deliver())

			var refusal *cpconfig.PrepareError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, "object", refusal.Kind)
			require.Equal(t, "route_fib", refusal.Type)
			require.Equal(t, "route0", refusal.Name)
			require.Equal(t, syscall.EINVAL, refusal.Errno)
			generation, err := instance.Pin()
			require.NoError(t, err)
			defer generation.Release()
			require.Same(t, published, generation.LookupObject("route_fib", "route0"), "the published table")
			pages.ElemLen = built
			require.NoError(t, routeshm.FreeFIB(object))
		})
	}
}

// Test_MaxCounterNameLen_MatchesC verifies that the wire and native counter
// names have the same size limit, including the terminating NUL.
func Test_MaxCounterNameLen_MatchesC(t *testing.T) {
	require.Equal(t, len(layout.Counter{}.Name), commonfb.MaxCounterNameLen)
}

// fullTableShape returns entries shaped as a full view scaled down: per
// family, aggregates first and the more specific prefixes inside them
// after, each over one of a few ECMP sets of four neighbours on two
// devices, counted when the nexthop counters are on.
func fullTableShape(aggregates4, specifics4, aggregates6, specifics6 int) []routeshm.Entry {
	sets := make([][]routeshm.Nexthop, 8)
	for set := range sets {
		for member := range 4 {
			number := byte(set*4 + member)
			device := []string{"port0", "port1"}[member%2]
			sets[set] = append(sets[set], hop(number, device, fmt.Sprintf("nexthop_%d", number)))
		}
	}
	var entries []routeshm.Entry
	for idx := range aggregates4 {
		entries = append(entries, prefixEntry(fmt.Sprintf("%d.%d.0.0/16", 1+idx/256, idx%256), sets[idx%len(sets)]...))
	}
	for idx := range aggregates4 * specifics4 {
		aggregate, specific := idx/specifics4, idx%specifics4
		prefix := fmt.Sprintf("%d.%d.%d.0/24", 1+aggregate/256, aggregate%256, specific)
		entries = append(entries, prefixEntry(prefix, sets[(idx+1)%len(sets)]...))
	}
	for idx := range aggregates6 {
		entries = append(entries, prefixEntry(fmt.Sprintf("2001:%x::/32", idx), sets[idx%len(sets)]...))
	}
	for idx := range aggregates6 * specifics6 {
		aggregate, specific := idx/specifics6, idx%specifics6
		entries = append(entries, prefixEntry(fmt.Sprintf("2001:%x:%x::/48", aggregate, specific), sets[(idx+3)%len(sets)]...))
	}
	return entries
}

// Benchmark_NewFIB measures building a route table of 64,000 IPv4 and
// 8,000 IPv6 prefixes shaped as a full view; each build is freed outside
// the measurement.
func Benchmark_NewFIB(b *testing.B) {
	entries := fullTableShape(1000, 63, 250, 31)
	owner := newOwner(64 * datasize.MB)
	for b.Loop() {
		object, _, err := routeshm.NewFIB(owner, "route0", tableDevices, slices.Values(entries), nil)
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, routeshm.FreeFIB(object))
		b.StartTimer()
	}
}

// Benchmark_UpdateObjects measures publishing a route table of the full
// view shape over the one it replaces through the dataplane helper's
// worker.
//
// Each build happens, and each replaced table is freed, outside the
// measurement; the table published last is deleted and freed after it.
func Benchmark_UpdateObjects(b *testing.B) {
	b.ReportAllocs()
	entries := fullTableShape(1000, 63, 250, 31)
	dataplane := newRouteDataplane(b)
	instance := dataplane.Instance()
	var published *layout.CpObject
	for b.Loop() {
		b.StopTimer()
		object, _, err := routeshm.NewFIB(dataplane.owner, "route0", tableDevices, slices.Values(entries), nil)
		require.NoError(b, err)
		b.StartTimer()
		require.NoError(b, cpconfig.UpdateObjects(instance, []*layout.CpObject{object}, dataplane.deliver()))
		b.StopTimer()
		if published != nil {
			require.NoError(b, routeshm.FreeFIB(published))
		}
		published = object
		b.StartTimer()
	}
	require.NoError(b, cpconfig.DeleteObject(instance, "route_fib", "route0", dataplane.deliver()))
	require.NoError(b, routeshm.FreeFIB(published))
}
