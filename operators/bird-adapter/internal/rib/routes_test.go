package rib_test

import (
	"math"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/operators/bird-adapter/internal/rib"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// Test_NewFeedBatch_RoundTrip verifies that each path keeps its own address
// families and ordered attributes across announcements and withdrawals.
func Test_NewFeedBatch_RoundTrip(t *testing.T) {
	routes := []rib.Route{
		{
			Prefix:    netip.MustParsePrefix("192.0.2.7/24"),
			NextHop:   netip.MustParseAddr("::ffff:192.0.2.1"),
			Peer:      netip.MustParseAddr("2001:db8::1"),
			RD:        1<<42 + 7,
			GlobalID:  8,
			Ifindex:   9,
			Med:       10,
			Pref:      11,
			ASPath:    []uint32{64512, 64513, 64514},
			ASPathLen: 300,
			SourceID:  rib.RouteSourceBird,
			LargeCommunities: []rib.LargeCommunity{
				{ASN: 64512, Function: 1, Value: 2},
				{ASN: 64513, Function: 3, Value: 4},
			},
			MplsLabelStack: []uint32{100, 200},
		},
		{
			Prefix:   netip.MustParsePrefix("::ffff:192.0.2.7/120"),
			NextHop:  netip.MustParseAddr("192.0.2.1"),
			Peer:     netip.MustParseAddr("::"),
			ToRemove: true,
		},
		{
			Prefix:           netip.MustParsePrefix("2001:db8:1::/48"),
			NextHop:          netip.MustParseAddr("2001:db8::1"),
			Peer:             netip.MustParseAddr("198.51.100.1"),
			LargeCommunities: []rib.LargeCommunity{{ASN: 64514, Function: 5, Value: 6}},
			MplsLabelStack:   []uint32{300},
		},
	}
	message, count := rib.NewFeedBatch("route0", routes)
	require.Equal(t, len(routes), count)
	batch := fbtest.Receive(message)
	require.NoError(t, batch.Validate())
	var first operatorfb.Update
	require.True(t, batch.Updates(&first, 0))
	require.Equal(t, routes[0].ASPathLen, first.AsPathLen())
	require.Equal(t, uint32(64512), first.PeerAs())
	require.Equal(t, uint32(64514), first.OriginAs())

	idx := 0
	for route, err := range batch.RIBRoutes() {
		require.NoError(t, err)
		want := routes[idx]
		require.Equal(t, want.Prefix.Masked(), route.Prefix)
		require.Equal(t, want.NextHop, route.NextHop)
		require.Equal(t, want.Peer, route.Peer)
		require.Equal(t, want.RD, route.RD)
		require.Equal(t, want.GlobalID, route.GlobalID)
		require.Equal(t, want.Ifindex, route.Ifindex)
		require.Equal(t, want.Med, route.Med)
		require.Equal(t, want.Pref, route.Pref)
		require.Equal(t, uint8(min(want.ASPathLen, math.MaxUint8)), route.ASPathLen)
		require.Equal(t, want.SourceID, rib.RouteSourceID(route.SourceID))
		require.Equal(t, want.ToRemove, route.ToRemove)
		require.Equal(t, len(want.LargeCommunities), len(route.LargeCommunities))
		for idx, community := range route.LargeCommunities {
			require.Equal(t, want.LargeCommunities[idx], rib.LargeCommunity{
				ASN: community.GlobalAdministrator, Function: community.LocalDataPart1, Value: community.LocalDataPart2,
			})
		}
		require.Equal(t, len(want.MplsLabelStack), len(route.MplsLabelStack))
		for idx, label := range route.MplsLabelStack {
			require.Equal(t, want.MplsLabelStack[idx], label)
		}
		idx++
	}
	require.Equal(t, len(routes), idx)
}

// Test_NewFeedBatch_OversizedRoute verifies that an indivisible route travels
// alone even when it exceeds the normal message limit.
func Test_NewFeedBatch_OversizedRoute(t *testing.T) {
	route := rib.Route{
		Prefix:  netip.MustParsePrefix("192.0.2.0/24"),
		NextHop: netip.MustParseAddr("192.0.2.1"),
		Peer:    netip.MustParseAddr("198.51.100.1"),
	}
	large := route
	large.MplsLabelStack = make([]uint32, (2<<20)/4)
	routes := []rib.Route{route, large, route}
	for idx := range routes {
		message, count := rib.NewFeedBatch("route0", routes[idx:])
		require.Equal(t, 1, count)
		batch := fbtest.Receive(message)
		require.NoError(t, batch.Validate())
		require.Equal(t, 1, batch.UpdatesLength())
		require.Equal(t, len(routes[idx].MplsLabelStack), batch.MplsLabelStackLength())
	}
}
