package rib

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func TestRouteComparator(t *testing.T) {
	a, b, c := Route{}, Route{}, Route{}
	a.Prefix = netip.MustParsePrefix("::aaaa/128")
	b.Prefix = netip.MustParsePrefix("::bbbb/128")
	c.Prefix = netip.MustParsePrefix("::cccc/128")

	s := func(routes ...Route) string {
		var ret strings.Builder
		for idx, r := range routes {
			if idx > 0 {
				ret.WriteString(", ")
			}
			ret.WriteString(r.Prefix.String())
		}
		return ret.String()
	}

	require.True(t, routeCompare(a, b) == 0, "routeCompare(%s, %s) != 0", s(a), s(b))

	a.Pref = 100 // x is the best now
	require.True(t, routeCompare(a, b) > 0)

	a.Pref = 0
	a.ASPathLen = 2
	require.True(t, routeCompare(a, b) < 0)

	b.ASPathLen = 2
	a.Med = 1
	// a has Med=1, b has Med=0 — lower MED is better, so b beats a
	require.True(t, routeCompare(a, b) < 0)
	// c has ASPathLen=0 which beats both a and b (ASPathLen=2)
	require.True(t, routeCompare(c, a) > 0)
	require.True(t, routeCompare(c, b) > 0)

	routes := []Route{a, b, c}
	slices.SortFunc(routes, routeCompareRev)
	// c has ASPathLen=0 so it is the best — among equal ASPathLen, b (Med=0) beats a (Med=1)
	require.Equal(t, s(c, b, a), s(routes...))

	b.Pref = 100
	routes = []Route{a, b, c}
	slices.SortFunc(routes, routeCompareRev)
	require.Equal(t, s(b, c, a), s(routes...))
}

// TestRoutesListStaticECMP verifies that static routes with distinct nexthops
// coexist as ECMP entries while a re-announced nexthop replaces in place.
func TestRoutesListStaticECMP(t *testing.T) {
	pfx := netip.MustParsePrefix("10.0.0.0/24")
	nh1 := netip.MustParseAddr("10.0.0.1")
	nh2 := netip.MustParseAddr("10.0.0.2")
	unspec := netip.IPv6Unspecified()

	t.Run("two static routes different nexthops both present", func(t *testing.T) {
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: unspec, SourceID: RouteSourceStatic}
		r2 := Route{Prefix: pfx, NextHop: nh2, Peer: unspec, SourceID: RouteSourceStatic}

		added1 := list.Insert(r1)
		added2 := list.Insert(r2)

		require.True(t, added1, "first static route should be added")
		require.True(t, added2, "second static route with different nexthop should be added")
		require.Len(t, list.Routes, 2)
	})

	t.Run("re-insert same static nexthop replaces in place", func(t *testing.T) {
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: unspec, SourceID: RouteSourceStatic}
		r1Updated := Route{Prefix: pfx, NextHop: nh1, Peer: unspec, SourceID: RouteSourceStatic, Pref: 100}

		list.Insert(r1)
		added := list.Insert(r1Updated)

		require.False(t, added, "re-insert of same nexthop should return false")
		require.Len(t, list.Routes, 1)
		require.Equal(t, uint32(100), list.Routes[0].Pref)
	})

	t.Run("remove one static nexthop leaves the other", func(t *testing.T) {
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: unspec, SourceID: RouteSourceStatic}
		r2 := Route{Prefix: pfx, NextHop: nh2, Peer: unspec, SourceID: RouteSourceStatic}
		list.Insert(r1)
		list.Insert(r2)

		removed := list.Remove(r1)

		require.True(t, removed)
		require.Len(t, list.Routes, 1)
		require.Equal(t, nh2, list.Routes[0].NextHop)
	})

	t.Run("ipv4-mapped encoding treated as same nexthop", func(t *testing.T) {
		mapped := netip.MustParseAddr("::ffff:10.0.0.1")
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: unspec, SourceID: RouteSourceStatic}
		rMapped := Route{Prefix: pfx, NextHop: mapped, Peer: unspec, SourceID: RouteSourceStatic}

		list.Insert(r1)
		added := list.Insert(rMapped)

		require.False(t, added, "mapped encoding of same nexthop should replace, not append")
		require.Len(t, list.Routes, 1)
	})

	t.Run("removal via ipv4-mapped encoding removes native entry", func(t *testing.T) {
		mapped := netip.MustParseAddr("::ffff:10.0.0.1")
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: unspec, SourceID: RouteSourceStatic}

		list.Insert(r1)
		removed := list.Remove(Route{Prefix: pfx, NextHop: mapped, Peer: unspec, SourceID: RouteSourceStatic})

		require.True(t, removed, "remove with mapped encoding must find the native entry")
		require.Empty(t, list.Routes)
	})

	t.Run("bird implicit replace preserves list length", func(t *testing.T) {
		birdPeer := netip.MustParseAddr("192.0.2.1")
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: birdPeer, SourceID: RouteSourceBird}
		r2 := Route{Prefix: pfx, NextHop: nh2, Peer: birdPeer, SourceID: RouteSourceBird}

		list.Insert(r1)
		added := list.Insert(r2)

		require.False(t, added, "bird re-announce from same peer should replace, not append")
		require.Len(t, list.Routes, 1)
		require.Equal(t, nh2, list.Routes[0].NextHop)
	})
}

// TestRoutesListBGPGlobalID verifies that BGP paths from the same peer are
// distinguished by GlobalID: distinct GlobalIDs coexist as ECMP, while a
// re-announced GlobalID replaces its previous path in place.
func TestRoutesListBGPGlobalID(t *testing.T) {
	pfx := netip.MustParsePrefix("10.0.0.0/24")
	nh1 := netip.MustParseAddr("10.0.0.1")
	nh2 := netip.MustParseAddr("10.0.0.2")
	peer := netip.MustParseAddr("192.0.2.1")

	t.Run("same peer different global_id both present", func(t *testing.T) {
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: peer, GlobalID: 1, SourceID: RouteSourceBird}
		r2 := Route{Prefix: pfx, NextHop: nh2, Peer: peer, GlobalID: 2, SourceID: RouteSourceBird}

		added1 := list.Insert(r1)
		added2 := list.Insert(r2)

		require.True(t, added1, "first bird route should be added")
		require.True(t, added2, "bird route with different global_id should be added")
		require.Len(t, list.Routes, 2)
	})

	t.Run("re-announce same global_id replaces in place", func(t *testing.T) {
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: peer, GlobalID: 7, SourceID: RouteSourceBird}
		r1Updated := Route{Prefix: pfx, NextHop: nh2, Peer: peer, GlobalID: 7, SourceID: RouteSourceBird}

		list.Insert(r1)
		added := list.Insert(r1Updated)

		require.False(t, added, "re-announce of same global_id should replace, not append")
		require.Len(t, list.Routes, 1)
		require.Equal(t, nh2, list.Routes[0].NextHop)
	})

	t.Run("remove by global_id leaves the other path", func(t *testing.T) {
		var list RoutesList
		r1 := Route{Prefix: pfx, NextHop: nh1, Peer: peer, GlobalID: 1, SourceID: RouteSourceBird}
		r2 := Route{Prefix: pfx, NextHop: nh2, Peer: peer, GlobalID: 2, SourceID: RouteSourceBird}
		list.Insert(r1)
		list.Insert(r2)

		removed := list.Remove(Route{Prefix: pfx, Peer: peer, GlobalID: 1, SourceID: RouteSourceBird})

		require.True(t, removed)
		require.Len(t, list.Routes, 1)
		require.Equal(t, uint32(2), list.Routes[0].GlobalID)
	})
}

// TestBestPerSource verifies that BestPerSource returns the equal-cost group
// for each source and filters routes that are strictly worse than the source's best.
func TestBestPerSource(t *testing.T) {
	pfx := netip.MustParsePrefix("10.0.0.0/24")
	unspec := netip.IPv6Unspecified()
	p1 := netip.MustParseAddr("192.0.2.1")
	p2 := netip.MustParseAddr("192.0.2.2")

	t.Run("routes with different Pref only best group survives", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				// best (Pref=200)
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 200},
				// worse (Pref=100)
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		best := list.BestPerSource()
		require.Len(t, best, 1)
		require.Equal(t, netip.MustParseAddr("10.0.0.1"), best[0].NextHop)
	})

	t.Run("equal-cost routes from different peers all included", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 100},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		best := list.BestPerSource()
		require.Len(t, best, 2)
	})

	t.Run("static and bird on one prefix both groups in result", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				// bird route is the overall best
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 200},
				// static route has lower overall Pref but is its own source
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: unspec, SourceID: RouteSourceStatic, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		best := list.BestPerSource()
		require.Len(t, best, 2, "both sources should appear in the best-per-source union")
	})

	t.Run("lower MED route wins when Pref and ASPathLen are equal", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 100, Med: 10},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100, Med: 20},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		best := list.BestPerSource()
		require.Len(t, best, 1, "only the lower-MED route should survive")
		require.Equal(t, netip.MustParseAddr("10.0.0.1"), best[0].NextHop)
		require.Equal(t, uint32(10), best[0].Med)
	})

	t.Run("all equal-cost nothing filtered", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 100},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		best := list.BestPerSource()
		require.Len(t, best, len(list.Routes))
	})
}

// TestBestPerSourceMask verifies that BestPerSourceMask returns a mask
// aligned with Routes that matches the set returned by BestPerSource.
func TestBestPerSourceMask(t *testing.T) {
	pfx := netip.MustParsePrefix("10.0.0.0/24")
	unspec := netip.IPv6Unspecified()
	p1 := netip.MustParseAddr("192.0.2.1")
	p2 := netip.MustParseAddr("192.0.2.2")

	t.Run("worse-Pref route masked false", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 200},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		mask := list.BestPerSourceMask()
		require.Len(t, mask, 2)
		require.True(t, mask[0], "best route must be true")
		require.False(t, mask[1], "worse-Pref route must be false")
	})

	t.Run("equal-cost peers all true", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 100},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		mask := list.BestPerSourceMask()
		require.Len(t, mask, 2)
		require.True(t, mask[0])
		require.True(t, mask[1])
	})

	t.Run("static and bird both sources true", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 200},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: unspec, SourceID: RouteSourceStatic, Pref: 100},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		mask := list.BestPerSourceMask()
		require.Len(t, mask, 2)
		require.True(t, mask[0], "bird best must be true")
		require.True(t, mask[1], "static best must be true")
	})

	t.Run("lower-MED wins higher-MED masked false", func(t *testing.T) {
		list := RoutesList{
			Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 100, Med: 10},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100, Med: 20},
			},
		}
		slices.SortFunc(list.Routes, routeCompareRev)

		mask := list.BestPerSourceMask()
		require.Len(t, mask, 2)
		require.True(t, mask[0], "lower-MED route must be true")
		require.False(t, mask[1], "higher-MED route must be false")
	})

	t.Run("mask aligns with BestPerSource on all scenarios", func(t *testing.T) {
		scenarios := []RoutesList{
			{Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 200},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			}},
			{Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 100},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: p2, SourceID: RouteSourceBird, Pref: 100},
			}},
			{Routes: []Route{
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.1"), Peer: p1, SourceID: RouteSourceBird, Pref: 200},
				{Prefix: pfx, NextHop: netip.MustParseAddr("10.0.0.2"), Peer: unspec, SourceID: RouteSourceStatic, Pref: 100},
			}},
		}

		for _, list := range scenarios {
			slices.SortFunc(list.Routes, routeCompareRev)
			mask := list.BestPerSourceMask()
			best := list.BestPerSource()

			// Collect nexthops flagged true by the mask.
			var masked []netip.Addr
			for idx, r := range list.Routes {
				if mask[idx] {
					masked = append(masked, r.NextHop)
				}
			}
			// Collect nexthops from BestPerSource.
			var fromBest []netip.Addr
			for _, r := range best {
				fromBest = append(fromBest, r.NextHop)
			}
			require.Equal(t, fromBest, masked, "mask must agree with BestPerSource")
		}
	})
}

// TestRoutesListInsertStableOrder verifies that equal-cost static ECMP routes
// preserve their relative insertion order after each Insert call.
//
// slices.SortStableFunc guarantees that elements comparing equal retain their
// previous relative order, so inserting N equal-cost routes with distinct
// nexthops must yield a final slice ordered by insertion sequence. Two
// independently built lists fed the same sequence must be identical.
func TestRoutesListInsertStableOrder(t *testing.T) {
	pfx := netip.MustParsePrefix("10.0.0.0/24")
	unspec := netip.IPv6Unspecified()

	makeRoute := func(t *testing.T, nhStr string) Route {
		t.Helper()
		return Route{
			Prefix:   pfx,
			NextHop:  netip.MustParseAddr(nhStr),
			Peer:     unspec,
			SourceID: RouteSourceStatic,
			// All cost fields are zero — every pair is equal-cost.
		}
	}

	nexthops := []string{
		"10.0.0.1",
		"10.0.0.2",
		"10.0.0.3",
		"10.0.0.4",
	}

	buildList := func(t *testing.T) RoutesList {
		t.Helper()
		var list RoutesList
		for _, nh := range nexthops {
			list.Insert(makeRoute(t, nh))
		}
		return list
	}

	t.Run("insertion order preserved after each insert", func(t *testing.T) {
		var list RoutesList
		for idx, nh := range nexthops {
			list.Insert(makeRoute(t, nh))
			// After inserting route idx, the first idx+1 routes must appear in
			// the same order they were inserted (all are equal-cost).
			require.Len(t, list.Routes, idx+1)
			for jdx := 0; jdx <= idx; jdx++ {
				require.Equal(
					t,
					netip.MustParseAddr(nexthops[jdx]),
					list.Routes[jdx].NextHop,
					"route at position %d after %d inserts", jdx, idx+1,
				)
			}
		}
	})

	t.Run("two independent lists are identical", func(t *testing.T) {
		listA := buildList(t)
		listB := buildList(t)
		require.Equal(t, len(listA.Routes), len(listB.Routes))
		for idx := range listA.Routes {
			require.Equal(
				t,
				listA.Routes[idx].NextHop,
				listB.Routes[idx].NextHop,
				"nexthop mismatch at index %d", idx,
			)
		}
	})

	t.Run("re-insert of existing nexthop does not shift peers", func(t *testing.T) {
		list := buildList(t)
		// Re-insert the second nexthop with an updated Pref so it is no longer
		// equal-cost. It should move to the front (highest cost), and the
		// remaining routes must keep the original relative order among themselves.
		updated := makeRoute(t, nexthops[1])
		updated.Pref = 100
		added := list.Insert(updated)
		require.False(t, added, "re-insert must replace, not append")
		require.Len(t, list.Routes, len(nexthops))
		// The updated (best) route must be at index 0.
		require.Equal(t, netip.MustParseAddr(nexthops[1]), list.Routes[0].NextHop)
		// The remaining three must preserve their original insertion order.
		remaining := []string{nexthops[0], nexthops[2], nexthops[3]}
		for idx, nh := range remaining {
			require.Equal(
				t,
				netip.MustParseAddr(nh),
				list.Routes[idx+1].NextHop,
				"remaining route at position %d", idx+1,
			)
		}
	})
}

func TestRoutesListDeletion(t *testing.T) {
	list := RoutesList{
		Routes: []Route{
			{Prefix: netip.MustParsePrefix("::a1/128")},
			{Prefix: netip.MustParsePrefix("::a2/128")},
			{Prefix: netip.MustParsePrefix("::a2/128"), ToRemove: true},
		},
	}

	listCopy := RoutesList{
		Routes: slices.Clone(list.Routes),
	}
	require.True(t, unsafe.Pointer(&list.Routes[0]) != unsafe.Pointer(&listCopy.Routes[0]))

	routesTruncated := slices.Delete(list.Routes, 2, 3)

	require.True(t, listCopy.Routes[2].ToRemove)
	require.False(t, list.Routes[2].ToRemove)
	require.Equal(t, list.Routes[2], Route{}) // zeroed by slices.Delete
	require.Equal(t, 2, len(routesTruncated))

}

// Test_Route_Weight verifies that a route weighs its first selected large
// community and 1 without one.
func Test_Route_Weight(t *testing.T) {
	selected := WeightCommunity{GlobalAdministrator: 64496, LocalDataPart1: 1}
	weight := func(value uint32) LargeCommunity {
		return LargeCommunity{GlobalAdministrator: 64496, LocalDataPart1: 1, LocalDataPart2: value}
	}

	cases := []struct {
		name        string
		community   WeightCommunity
		communities []LargeCommunity
		weight      uint64
	}{
		{name: "no communities weigh 1", community: selected, weight: 1},
		{
			name:        "other function is ignored",
			community:   selected,
			communities: []LargeCommunity{{GlobalAdministrator: 64496, LocalDataPart1: 2, LocalDataPart2: 9}},
			weight:      1,
		},
		{
			name:        "other asn is ignored",
			community:   selected,
			communities: []LargeCommunity{{GlobalAdministrator: 64497, LocalDataPart1: 1, LocalDataPart2: 9}},
			weight:      1,
		},
		{
			name:        "first weight community wins",
			community:   selected,
			communities: []LargeCommunity{weight(5), weight(7)},
			weight:      5,
		},
		{
			name:        "no weight community configured weighs 1",
			communities: []LargeCommunity{weight(5)},
			weight:      1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route := Route{LargeCommunities: tc.communities}
			require.Equal(t, tc.weight, route.Weight(tc.community))
		})
	}
}
