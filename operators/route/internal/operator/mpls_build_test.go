package operator_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	op "github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// testMPLSSources are the tunnel sources of the MPLS tests, with the
// default push timeout.
var testMPLSSources = op.MPLSConfig{
	SourceV4: netip.MustParseAddr("192.0.2.254"),
	SourceV6: netip.MustParseAddr("2001:db8::fe"),
	WeightCommunity: op.MPLSWeightCommunityConfig{
		ASN:      13238,
		Function: 1,
	},
	PushTimeout: 10 * time.Second,
}

// testMPLSRoute returns an MPLS route to the prefix through the nexthop with
// one label, weighted by a 64496:1 large community when weight is nonzero.
func testMPLSRoute(prefix string, nexthop string, label uint32, weight uint32) *rib.Route {
	route := rib.Route{
		Prefix:         netip.MustParsePrefix(prefix),
		NextHop:        netip.MustParseAddr(nexthop),
		RD:             1,
		MplsLabelStack: []uint32{label},
	}
	if weight != 0 {
		route.LargeCommunities = []rib.LargeCommunity{{
			GlobalAdministrator: 13238,
			LocalDataPart1:      1,
			LocalDataPart2:      weight,
		}}
	}
	return &route
}

// Test_BuildMPLSTable_TunnelFamilyFollowsNexthop verifies that each rule
// takes the source of its nexthop's family, an IPv4-mapped nexthop counting
// as IPv4, carries the outermost label and the route's weight and no counter
// name, and that the rules keep the order of the routes.
func Test_BuildMPLSTable_TunnelFamilyFollowsNexthop(t *testing.T) {
	mapped := testMPLSRoute("10.0.0.0/24", "::ffff:198.51.100.1", 100, 5)
	mapped.MplsLabelStack = append(mapped.MplsLabelStack, 300)
	request, count, skipped := op.BuildMPLSTable("mpls0", []*rib.Route{
		testMPLSRoute("2001:db8:1::/48", "2001:db8::1", 200, 0),
		mapped,
	}, testMPLSSources)

	require.Empty(t, skipped)
	require.Equal(t, 2, count)

	table := fbtest.Receive(request)
	var v6, v4 routemplsfb.Rule
	require.True(t, table.Rules(&v6, 0))
	require.True(t, table.Rules(&v4, 1))
	prefix, err := v4.Prefix(nil).ToPrefix()
	require.NoError(t, err)
	require.Equal(t, netip.MustParsePrefix("10.0.0.0/24"), prefix)
	require.Empty(t, v4.Nexthop(nil).Counter(), "MPLS rules carry no counter name")
	destination, err := v4.Nexthop(nil).DestinationIp(nil).ToAddr()
	require.NoError(t, err)
	require.Equal(t, netip.MustParseAddr("198.51.100.1"), destination)
	source, err := v4.Nexthop(nil).SourceIp(nil).ToAddr()
	require.NoError(t, err)
	require.Equal(t, testMPLSSources.SourceV4, source)
	require.Equal(t, uint32(100), v4.Nexthop(nil).Label())
	require.Equal(t, uint64(5), v4.Nexthop(nil).Weight())

	source, err = v6.Nexthop(nil).SourceIp(nil).ToAddr()
	require.NoError(t, err)
	require.Equal(t, testMPLSSources.SourceV6, source)
	require.Equal(t, uint64(1), v6.Nexthop(nil).Weight(), "a route without a weight community weighs 1")
}

// Test_BuildMPLSTable_TunnelFamily verifies that a tunnel's destination and
// source take the nexthop's family, whatever the prefix's family.
func Test_BuildMPLSTable_TunnelFamily(t *testing.T) {
	cases := []struct {
		name        string
		prefix      string
		nexthop     string
		destination string
		source      netip.Addr
	}{
		{
			name:        "IPv4 route over an IPv4 nexthop",
			prefix:      "10.0.0.0/8",
			nexthop:     "::ffff:198.51.100.1",
			destination: "198.51.100.1",
			source:      testMPLSSources.SourceV4,
		},
		{
			name:        "IPv4 route over an IPv6 nexthop",
			prefix:      "10.0.0.0/8",
			nexthop:     "2001:db8::1",
			destination: "2001:db8::1",
			source:      testMPLSSources.SourceV6,
		},
		{
			name:        "IPv6 route over an IPv4 nexthop",
			prefix:      "2001:db8:1::/48",
			nexthop:     "::ffff:198.51.100.1",
			destination: "198.51.100.1",
			source:      testMPLSSources.SourceV4,
		},
		{
			name:        "IPv6 route over an IPv6 nexthop",
			prefix:      "2001:db8:1::/48",
			nexthop:     "2001:db8::1",
			destination: "2001:db8::1",
			source:      testMPLSSources.SourceV6,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request, count, skipped := op.BuildMPLSTable(
				"mpls0", []*rib.Route{testMPLSRoute(tc.prefix, tc.nexthop, 100, 0)},
				testMPLSSources,
			)
			require.Empty(t, skipped)
			require.Equal(t, 1, count)
			var rule routemplsfb.Rule
			require.True(t, fbtest.Receive(request).Rules(&rule, 0))

			destination, err := rule.Nexthop(nil).DestinationIp(nil).ToAddr()
			require.NoError(t, err)
			source, err := rule.Nexthop(nil).SourceIp(nil).ToAddr()
			require.NoError(t, err)
			require.Equal(t, netip.MustParseAddr(tc.destination), destination)
			require.Equal(t, tc.source, source)
		})
	}
}
