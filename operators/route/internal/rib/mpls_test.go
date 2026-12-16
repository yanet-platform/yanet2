package rib_test

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// Test_MPLSRIB_Update_LabelChange verifies that a peer re-announcing its
// route under a new label replaces the tunnel under the old one.
func Test_MPLSRIB_Update_LabelChange(t *testing.T) {
	mplsRib, session := newMPLSRIB()

	update(t, mplsRib, session, mplsRoute("2001:db8:1::/48", "2001:db8::1", 100))
	relabeled := mplsRoute("2001:db8:1::/48", "2001:db8::1", 200)
	update(t, mplsRib, session, relabeled)

	require.Equal(t, stamped(session, relabeled), mplsRib.Best())
}

// Test_MPLSRIB_Update_NexthopChangeReplacesPath verifies that a peer
// re-announcing a path under the same GlobalID through a new nexthop
// replaces the tunnel to the old one.
func Test_MPLSRIB_Update_NexthopChangeReplacesPath(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	route := mplsRoute("2001:db8:1::/48", "2001:db8::1", 100)
	route.Peer = netip.MustParseAddr("198.51.100.1")
	route.GlobalID = 7

	update(t, mplsRib, session, route)
	moved := route
	moved.NextHop = netip.MustParseAddr("2001:db8::2")
	update(t, mplsRib, session, moved)

	require.Equal(t, stamped(session, moved), mplsRib.Best())
}

// Test_MPLSRIB_Update_AddPathKeepsPeerPaths verifies that two paths of one
// peer with distinct GlobalIDs through one nexthop both reach the ECMP set
// under their own labels, and that a withdraw of one leaves the other.
func Test_MPLSRIB_Update_AddPathKeepsPeerPaths(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	first := mplsRoute("2001:db8:1::/48", "2001:db8::1", 100)
	first.Peer = netip.MustParseAddr("198.51.100.1")
	first.GlobalID = 1
	second := mplsRoute("2001:db8:1::/48", "2001:db8::1", 200)
	second.Peer = first.Peer
	second.GlobalID = 2

	update(t, mplsRib, session, first)
	update(t, mplsRib, session, second)
	require.Equal(t, stamped(session, first, second), mplsRib.Best())

	withdrawn := first
	withdrawn.ToRemove = true
	update(t, mplsRib, session, withdrawn)
	require.Equal(t, stamped(session, second), mplsRib.Best())
}

// Test_MPLSRIB_Best_MergesTunnelAcrossRDs verifies that the routes of two
// RDs reaching one tunnel publish it once, with the latest weight of the
// route with the lower RD.
func Test_MPLSRIB_Best_MergesTunnelAcrossRDs(t *testing.T) {
	mplsRib, session := newMPLSRIB()

	update(t, mplsRib, session, weightedRoute(2, 2))
	update(t, mplsRib, session, weightedRoute(1, 1))
	update(t, mplsRib, session, weightedRoute(1, 3))

	require.Equal(t, stamped(session, weightedRoute(1, 3)), mplsRib.Best())
}

// Test_MPLSRIB_Best_TiedRoutes verifies that the ECMP set of a prefix holds
// every path that ties for best, ordered by nexthop, and leaves out a less
// preferred one.
func Test_MPLSRIB_Best_TiedRoutes(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	second := mplsRoute("2001:db8:1::/48", "2001:db8::2", 100)
	first := mplsRoute("2001:db8:1::/48", "2001:db8::1", 100)
	worse := mplsRoute("2001:db8:1::/48", "2001:db8::3", 100)
	worse.Med = 10

	update(t, mplsRib, session, second)
	update(t, mplsRib, session, worse)
	update(t, mplsRib, session, first)

	require.Equal(t, stamped(session, first, second), mplsRib.Best())
}

// Test_MPLSRIB_Update_BestPeerWithdraw verifies that when the preferred peer
// withdraws a route another peer still announces, that peer's route stays.
func Test_MPLSRIB_Update_BestPeerWithdraw(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	preferred := peerRoute("198.51.100.1", 200, 1)
	backup := peerRoute("198.51.100.2", 100, 1)

	update(t, mplsRib, session, preferred)
	update(t, mplsRib, session, backup)
	preferred.ToRemove = true
	update(t, mplsRib, session, preferred)

	require.Equal(t, stamped(session, backup), mplsRib.Best())
}

// Test_MPLSRIB_Update_BestPeerDemotion verifies that when an update ranks the
// preferred peer below another one, that peer's route replaces it.
func Test_MPLSRIB_Update_BestPeerDemotion(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	preferred := peerRoute("198.51.100.1", 200, 1)
	backup := peerRoute("198.51.100.2", 100, 2)

	update(t, mplsRib, session, preferred)
	update(t, mplsRib, session, backup)
	preferred.Pref = 50
	update(t, mplsRib, session, preferred)

	require.Equal(t, stamped(session, backup), mplsRib.Best())
}

// Test_MPLSRIB_Update_TiedPeersKeepBest verifies that the best of many equally
// preferred peers stays put, change time included, when another of them
// changes.
func Test_MPLSRIB_Update_TiedPeersKeepBest(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	// More than twelve, past which an unstable sort reorders equal routes.
	peers := make([]rib.Route, 13)
	for idx := range peers {
		peers[idx] = peerRoute(fmt.Sprintf("198.51.100.%d", idx+1), 100, uint32(idx+1))
		update(t, mplsRib, session, peers[idx])
	}
	changedAt := mplsRib.ChangedAt()

	peers[1].Pref = 50
	update(t, mplsRib, session, peers[1])

	require.Equal(t, stamped(session, peers[0]), mplsRib.Best())
	require.Equal(t, changedAt, mplsRib.ChangedAt())
}

// Test_MPLSRIB_Update_SupersededSession verifies that a session a newer one
// has superseded can no longer write, and leaves the RIB as it was.
func Test_MPLSRIB_Update_SupersededSession(t *testing.T) {
	mplsRib, old := newMPLSRIB()
	mplsRib.NewSession()

	ok := mplsRib.Update(old, mplsRoute("2001:db8:1::/48", "2001:db8::1", 100))

	require.False(t, ok)
	require.Empty(t, mplsRib.Best())
	require.True(t, mplsRib.ChangedAt().IsZero())
	require.False(t, mplsRib.IsActive(old))
}

// Test_MPLSRIB_Update_ChangedAt verifies that a write changing the best routes
// moves the change time, while a less preferred peer and a repeated
// announcement keep it.
func Test_MPLSRIB_Update_ChangedAt(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	require.True(t, mplsRib.ChangedAt().IsZero())

	preferred := peerRoute("198.51.100.1", 200, 1)
	update(t, mplsRib, session, preferred)
	changedAt := mplsRib.ChangedAt()
	require.False(t, changedAt.IsZero())

	update(t, mplsRib, session, peerRoute("198.51.100.2", 100, 1))
	require.Equal(t, changedAt, mplsRib.ChangedAt(), "a less preferred peer")

	update(t, mplsRib, session, preferred)
	require.Equal(t, changedAt, mplsRib.ChangedAt(), "a repeated announcement")
}

// Test_MPLSRIB_CleanupTask_RemovesStaleSession verifies that a cleanup pass
// withdraws the routes of the ended sessions and keeps
// those the active session sent again.
func Test_MPLSRIB_CleanupTask_RemovesStaleSession(t *testing.T) {
	mplsRib, old := newMPLSRIB()
	kept := mplsRoute("2001:db8:1::/48", "2001:db8::1", 100)
	stale := mplsRoute("2001:db8:2::/48", "2001:db8::2", 200)
	update(t, mplsRib, old, kept)
	update(t, mplsRib, old, stale)

	current := mplsRib.NewSession()
	update(t, mplsRib, current, kept)

	mplsRib.CleanupTask(old, make(chan bool), 0)

	best := mplsRib.Best()
	require.Len(t, best, 1)
	require.Equal(t, kept.Prefix, best[0].Prefix)
	require.Equal(t, current, best[0].SessionID)
}

// Test_MPLSRIB_CleanupTask_BackupPeerTakesOver verifies that when the cleanup
// removes the preferred peer's stale route, the backup peer the active
// session sent again becomes the best.
func Test_MPLSRIB_CleanupTask_BackupPeerTakesOver(t *testing.T) {
	mplsRib, old := newMPLSRIB()
	preferred := peerRoute("198.51.100.1", 200, 1)
	backup := peerRoute("198.51.100.2", 100, 2)
	update(t, mplsRib, old, preferred)

	current := mplsRib.NewSession()
	update(t, mplsRib, current, backup)

	mplsRib.CleanupTask(old, make(chan bool), 0)

	best := mplsRib.Best()
	require.Len(t, best, 1)
	require.Equal(t, backup.Peer, best[0].Peer)
}

// Test_MPLSRIB_CleanupTask_Quit verifies that a cleanup stopped before its
// TTL removes nothing.
func Test_MPLSRIB_CleanupTask_Quit(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	update(t, mplsRib, session, mplsRoute("2001:db8:1::/48", "2001:db8::1", 100))

	quit := make(chan bool)
	close(quit)
	mplsRib.CleanupTask(session, quit, time.Hour)

	require.Len(t, mplsRib.Best(), 1)
}

// Test_MPLSRIB_LongestMatch_MarksBest verifies that the paths of a prefix
// mark only the published ones and list them first.
func Test_MPLSRIB_LongestMatch_MarksBest(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	preferred := peerRoute("198.51.100.1", 200, 1)
	backup := peerRoute("198.51.100.2", 100, 1)
	update(t, mplsRib, session, backup)
	update(t, mplsRib, session, preferred)

	require.Equal(t, []rib.MPLSPath{
		{Route: *stamped(session, preferred)[0], IsBest: true},
		{Route: *stamped(session, backup)[0], IsBest: false},
	}, fixedPrefixPaths(t, mplsRib))
}

// Test_MPLSRIB_Count verifies that the count holds the prefixes of the
// selected families, their published tunnels and their paths per source, a
// losing path included.
func Test_MPLSRIB_Count(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	preferred := peerRoute("198.51.100.1", 200, 1)
	preferred.SourceID = rib.RouteSourceBird
	backup := peerRoute("198.51.100.2", 100, 1)
	backup.SourceID = rib.RouteSourceBird
	ipv4 := mplsRoute("10.0.0.0/24", "192.0.2.1", 200)
	ipv4.SourceID = rib.RouteSourceStatic
	update(t, mplsRib, session, preferred)
	update(t, mplsRib, session, backup)
	update(t, mplsRib, session, ipv4)

	require.Equal(t, rib.MPLSCount{
		Prefixes:  2,
		Published: 2,
		Routes: map[rib.RouteSourceID]int{
			rib.RouteSourceBird:   2,
			rib.RouteSourceStatic: 1,
		},
	}, mplsRib.Count(true, true))

	require.Equal(t, rib.MPLSCount{
		Prefixes:  1,
		Published: 1,
		Routes:    map[rib.RouteSourceID]int{rib.RouteSourceStatic: 1},
	}, mplsRib.Count(true, false))
}

// Test_MPLSRIB_Count_MatchesReference verifies that after random sequences
// of announcements, withdraws and a session cleanup the count of each family
// equals one taken over the surviving paths.
//
// The RIB keeps its count up to date on every change instead of walking the
// table, so a change it misses or counts twice shows up here.
func Test_MPLSRIB_Count_MatchesReference(t *testing.T) {
	prefixes := []string{"10.0.0.0/24", "10.0.1.0/24", "2001:db8:1::/48", "2001:db8:2::/48"}
	nexthops := []string{"192.0.2.1", "192.0.2.2", "2001:db8::1"}
	peers := []string{"198.51.100.1", "198.51.100.2"}
	families := []struct {
		ipv4    bool
		ipv6    bool
		include func(prefix netip.Prefix) bool
	}{
		{ipv4: true, ipv6: true, include: func(netip.Prefix) bool { return true }},
		{ipv4: true, include: func(prefix netip.Prefix) bool { return prefix.Addr().Is4() }},
		{ipv6: true, include: func(prefix netip.Prefix) bool { return prefix.Addr().Is6() }},
	}

	for seed := range uint64(200) {
		random := rand.New(rand.NewPCG(seed, 0))
		mplsRib, session := newMPLSRIB()
		paths := map[referenceKey]rib.Route{}

		for range 300 {
			prefix := prefixes[random.IntN(len(prefixes))]
			nexthop := nexthops[random.IntN(len(nexthops))]
			label := uint32(random.IntN(2) + 100)
			route := mplsRoute(prefix, nexthop, label)
			route.Peer = netip.MustParseAddr(peers[random.IntN(len(peers))])
			route.RD = uint64(random.IntN(2) + 1)
			route.Pref = uint32(100 * (random.IntN(2) + 1))
			route.SourceID = rib.RouteSourceID(random.IntN(2) + 1)
			route.ToRemove = random.IntN(4) == 0
			key := referenceKey{prefix: route.Prefix, rd: route.RD, peer: route.Peer, globalID: route.GlobalID}
			if route.ToRemove {
				delete(paths, key)
			} else {
				paths[key] = route
			}
			update(t, mplsRib, session, route)
		}

		// A new session sends some paths again, and the cleanup of the old
		// one withdraws the rest.
		if random.IntN(2) == 0 {
			next := mplsRib.NewSession()
			for key, route := range paths {
				if random.IntN(2) == 0 {
					delete(paths, key)
					continue
				}
				update(t, mplsRib, next, route)
			}
			mplsRib.CleanupTask(session, make(chan bool), 0)
		}

		best := mplsRib.Best()
		for _, family := range families {
			require.Equal(t,
				referenceCount(paths, best, family.include),
				mplsRib.Count(family.ipv4, family.ipv6),
				"seed %d, ipv4 %t, ipv6 %t", seed, family.ipv4, family.ipv6,
			)
		}
	}
}

// referenceCount counts the prefixes and paths that include accepts by
// walking them, and the tunnels of best published to those prefixes.
func referenceCount(
	paths map[referenceKey]rib.Route,
	best []*rib.Route,
	include func(prefix netip.Prefix) bool,
) rib.MPLSCount {
	count := rib.MPLSCount{Routes: map[rib.RouteSourceID]int{}}
	seen := map[netip.Prefix]struct{}{}
	for _, route := range paths {
		if !include(route.Prefix) {
			continue
		}
		seen[route.Prefix] = struct{}{}
		count.Routes[route.SourceID]++
	}
	count.Prefixes = len(seen)
	for _, route := range best {
		if include(route.Prefix) {
			count.Published++
		}
	}
	return count
}

// Test_MPLSRIB_LongestMatch verifies the longest match and a miss.
func Test_MPLSRIB_LongestMatch(t *testing.T) {
	mplsRib, session := newMPLSRIB()
	wide := mplsRoute("10.0.0.0/8", "192.0.2.1", 100)
	narrow := mplsRoute("10.1.0.0/16", "192.0.2.2", 200)
	update(t, mplsRib, session, wide)
	update(t, mplsRib, session, narrow)

	prefix, paths, ok := mplsRib.LongestMatch(netip.MustParseAddr("10.1.2.3"))
	require.True(t, ok)
	require.Equal(t, narrow.Prefix, prefix)
	require.Equal(t, []rib.MPLSPath{{Route: *stamped(session, narrow)[0], IsBest: true}}, paths)

	_, _, ok = mplsRib.LongestMatch(netip.MustParseAddr("192.0.2.1"))
	require.False(t, ok)
}

// Test_MPLSRIB_Best_MatchesReference verifies that after random sequences of
// announcements and withdraws the ECMP sets equal those a direct selection
// over the surviving announcements gives.
//
// The reference keeps the latest announcement of every (prefix, RD, peer,
// GlobalID) path whatever its nexthop, keeps the paths whose rank ties for
// best within the prefix, and of the paths reaching one tunnel keeps the
// lowest RD. A route's label and weight follow from its rank, so paths that
// tie publish the same tunnel and the comparison does not depend on which
// of them wins.
func Test_MPLSRIB_Best_MatchesReference(t *testing.T) {
	prefixes := []string{"10.0.0.0/24", "10.0.1.0/24", "2001:db8:1::/48"}
	nexthops := []string{"2001:db8::1", "2001:db8::2", "2001:db8::3"}
	peers := []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"}

	for seed := range uint64(200) {
		random := rand.New(rand.NewPCG(seed, 0))
		mplsRib, session := newMPLSRIB()
		reference := map[referenceKey]rib.Route{}

		for range 300 {
			route := rib.Route{
				Prefix:    netip.MustParsePrefix(prefixes[random.IntN(len(prefixes))]),
				NextHop:   netip.MustParseAddr(nexthops[random.IntN(len(nexthops))]),
				Peer:      netip.MustParseAddr(peers[random.IntN(len(peers))]),
				RD:        uint64(random.IntN(3) + 1),
				GlobalID:  uint32(random.IntN(2) + 1),
				Pref:      uint32(100 * (random.IntN(2) + 1)),
				ASPathLen: uint8(random.IntN(2) + 1),
				Med:       uint32(10 * random.IntN(2)),
			}
			rank := uint32(route.Pref)*100 + uint32(route.ASPathLen)*10 + route.Med
			route.MplsLabelStack = []uint32{rank}
			route.LargeCommunities = []rib.LargeCommunity{{GlobalAdministrator: 13238, LocalDataPart1: 1, LocalDataPart2: rank % 7}}
			route.ToRemove = random.IntN(4) == 0

			key := referenceKey{prefix: route.Prefix, rd: route.RD, peer: route.Peer, globalID: route.GlobalID}
			if route.ToRemove {
				delete(reference, key)
			} else {
				reference[key] = route
			}
			update(t, mplsRib, session, route)
		}

		require.Equal(t, referenceBest(reference), publishedTunnels(mplsRib.Best()), "seed %d", seed)
	}
}

// testWeightCommunity carries the weight of the test routes.
var testWeightCommunity = rib.WeightCommunity{GlobalAdministrator: 13238, LocalDataPart1: 1}

// newMPLSRIB returns an empty MPLSRIB and its active session.
func newMPLSRIB() (*rib.MPLSRIB, uint64) {
	mplsRib := rib.NewMPLSRIB()
	return mplsRib, mplsRib.NewSession()
}

// update feeds the route into the RIB under the session, which must be
// active.
func update(t *testing.T, mplsRib *rib.MPLSRIB, session uint64, route rib.Route) {
	t.Helper()

	require.True(t, mplsRib.Update(session, route))
}

// stamped returns the routes as the RIB holds them for the session.
func stamped(session uint64, routes ...rib.Route) []*rib.Route {
	stamped := make([]*rib.Route, len(routes))
	for idx := range routes {
		routes[idx].SessionID = session
		stamped[idx] = &routes[idx]
	}
	return stamped
}

// mplsRoute returns an IPv6 MPLS route to the prefix through a nexthop, with
// one label.
func mplsRoute(prefix string, nexthop string, label uint32) rib.Route {
	return rib.Route{
		Prefix:         netip.MustParsePrefix(prefix),
		NextHop:        netip.MustParseAddr(nexthop),
		Peer:           netip.MustParseAddr(nexthop),
		RD:             1,
		MplsLabelStack: []uint32{label},
	}
}

// weightedRoute returns an MPLS route to a fixed prefix, address and label
// under the given RD, carrying the given weight.
func weightedRoute(rd uint64, weight uint32) rib.Route {
	route := mplsRoute("2001:db8:1::/48", "2001:db8::1", 100)
	route.RD = rd
	route.LargeCommunities = []rib.LargeCommunity{{GlobalAdministrator: 13238, LocalDataPart1: 1, LocalDataPart2: weight}}
	return route
}

// peerRoute returns an MPLS route to a fixed prefix, address and label under
// RD 1, as the given peer announces it at the given preference and weight.
func peerRoute(peer string, pref uint32, weight uint32) rib.Route {
	route := weightedRoute(1, weight)
	route.Peer = netip.MustParseAddr(peer)
	route.Pref = pref
	return route
}

// referenceKey identifies one BGP path within a prefix.
type referenceKey struct {
	prefix   netip.Prefix
	rd       uint64
	peer     netip.Addr
	globalID uint32
}

// publishedTunnel is what a best route contributes to the route-mpls table.
type publishedTunnel struct {
	prefix  netip.Prefix
	nexthop netip.Addr
	rd      uint64
	label   uint32
	weight  uint64
}

// referenceBest selects the ECMP sets of the paths directly and returns
// their tunnels in publishedTunnels order.
func referenceBest(paths map[referenceKey]rib.Route) []publishedTunnel {
	prefixBest := map[netip.Prefix]uint32{}
	for key, route := range paths {
		prefixBest[key.prefix] = max(prefixBest[key.prefix], rankOf(route))
	}

	type tunnel struct {
		prefix  netip.Prefix
		nexthop netip.Addr
		label   uint32
	}
	tunnels := map[tunnel]rib.Route{}
	for key, route := range paths {
		if rankOf(route) != prefixBest[key.prefix] {
			continue
		}
		tunnelKey := tunnel{prefix: key.prefix, nexthop: route.NextHop, label: route.MplsLabelStack[0]}
		if kept, ok := tunnels[tunnelKey]; !ok || route.RD < kept.RD {
			tunnels[tunnelKey] = route
		}
	}

	routes := make([]*rib.Route, 0, len(tunnels))
	for _, route := range tunnels {
		routes = append(routes, &route)
	}
	return publishedTunnels(routes)
}

// rankOf orders routes as the RIB does: higher preference, then shorter AS
// path, then lower MED.
func rankOf(route rib.Route) uint32 {
	return uint32(route.Pref)*1000 + uint32(255-route.ASPathLen)*100 + (99 - route.Med)
}

// publishedTunnels returns the tunnels of the routes sorted by prefix,
// nexthop and RD.
func publishedTunnels(routes []*rib.Route) []publishedTunnel {
	tunnels := make([]publishedTunnel, 0, len(routes))
	for _, route := range routes {
		tunnels = append(tunnels, publishedTunnel{
			prefix:  route.Prefix,
			nexthop: route.NextHop,
			rd:      route.RD,
			label:   route.MplsLabelStack[0],
			weight:  route.Weight(testWeightCommunity),
		})
	}
	slices.SortFunc(tunnels, func(first publishedTunnel, second publishedTunnel) int {
		return cmp.Or(
			first.prefix.Addr().Compare(second.prefix.Addr()),
			cmp.Compare(first.prefix.Bits(), second.prefix.Bits()),
			first.nexthop.Compare(second.nexthop),
			cmp.Compare(first.rd, second.rd),
		)
	})
	return tunnels
}

// fixedPrefixPaths returns the paths and rules of the prefix weightedRoute
// announces, the only prefix of the RIB under test.
func fixedPrefixPaths(t *testing.T, mplsRib *rib.MPLSRIB) []rib.MPLSPath {
	t.Helper()

	prefix, paths, ok := mplsRib.LongestMatch(netip.MustParseAddr("2001:db8:1::1"))
	require.True(t, ok)
	require.Equal(t, netip.MustParsePrefix("2001:db8:1::/48"), prefix)
	return paths
}

// Test_MPLSRIB_Best_ConcurrentReplacement verifies that old snapshots
// retain both original paths as a writer replaces and withdraws them.
// A reader must never see half of a batch.
func Test_MPLSRIB_Best_ConcurrentReplacement(t *testing.T) {
	table, session := newMPLSRIB()
	first := mplsRoute("2001:db8:1::/48", "2001:db8::1", 100)
	second := mplsRoute("2001:db8:1::/48", "2001:db8::2", 100)
	second.RD = 2
	require.True(t, table.Update(session, first, second))
	original := table.Best()
	require.Len(t, original, 2)

	var workers errgroup.Group
	workers.Go(func() error {
		for idx := range 128 {
			left, right := first, second
			left.MplsLabelStack = []uint32{uint32(idx + 200)}
			right.MplsLabelStack = left.MplsLabelStack
			table.Update(session, left, right)
		}
		return nil
	})
	for range 128 {
		snapshot := table.Best()
		require.Len(t, snapshot, 2)
		require.Equal(t, snapshot[0].Label(), snapshot[1].Label())
	}
	require.NoError(t, workers.Wait())
	withdrawn := second
	withdrawn.ToRemove = true
	update(t, table, session, withdrawn)
	require.Len(t, table.Best(), 1)
	require.Equal(t, stamped(session, first, second), original)
}

// Benchmark_MPLSRIB_Best measures repeated snapshots of a populated VPN
// table with two equal-cost tunnels and one backup path per prefix.
func Benchmark_MPLSRIB_Best(b *testing.B) {
	table, session := newMPLSRIB()
	paths := []rib.Route{
		peerRoute("198.51.100.1", 200, 1),
		peerRoute("198.51.100.2", 200, 1),
		peerRoute("198.51.100.3", 100, 1),
	}
	const prefixes = 32768
	for idx := range prefixes {
		prefix := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(idx >> 8), byte(idx), 0}), 24)
		for path := range paths {
			paths[path].Prefix = prefix
			paths[path].NextHop = paths[path].Peer
		}
		table.Update(session, paths...)
	}
	b.ReportAllocs()
	for b.Loop() {
		if len(table.Best()) != 2*prefixes {
			b.Fatal("unexpected ECMP size")
		}
	}
}

// Benchmark_MPLSRIB_Import measures inserting 32 paths per prefix.
func Benchmark_MPLSRIB_Import(b *testing.B) {
	for _, winners := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("winners_%d", winners), func(b *testing.B) {
			var routes []rib.Route
			for path := range 32 {
				for prefix := range 256 {
					route := weightedRoute(uint64(path+1), 1)
					route.Prefix = netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(prefix), 0, 0}), 24)
					route.MplsLabelStack = []uint32{uint32(100 + path)}
					if path < winners {
						route.Pref = 200
					}
					routes = append(routes, route)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				table, session := newMPLSRIB()
				for _, route := range routes {
					table.Update(session, route)
				}
			}
		})
	}
}

// Test_MPLSRIB_IncrementalSelection verifies that moving or demoting a
// winning path restores hidden alternatives in tunnel order.
func Test_MPLSRIB_IncrementalSelection(t *testing.T) {
	table, session := newMPLSRIB()
	apply := func(route rib.Route, winners ...rib.Route) {
		t.Helper()
		require.True(t, table.Update(session, route))
		require.Equal(t, stamped(session, winners...), table.Best())
	}
	first := weightedRoute(2, 1)
	first.Pref = 100
	second := weightedRoute(3, 2)
	second.Pref = 100
	second.MplsLabelStack = []uint32{50}
	apply(first, first)
	apply(second, second, first)
	snapshot := table.Best()

	backup := weightedRoute(4, 3)
	apply(backup, second, first)
	backup.ToRemove = true
	apply(backup, second, first)

	duplicate := weightedRoute(1, 4)
	duplicate.Pref = 100
	apply(duplicate, second, duplicate)
	apply(first, second, duplicate)

	// A moved representative unmasks the previous winner of its tunnel.
	duplicate.MplsLabelStack = []uint32{75}
	apply(duplicate, second, duplicate, first)
	duplicate.Pref = 200
	apply(duplicate, duplicate)
	duplicate.Pref = 50
	apply(duplicate, second, first)
	require.Equal(t, stamped(session, second, first), snapshot)
}
