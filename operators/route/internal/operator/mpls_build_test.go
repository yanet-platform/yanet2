package operator_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/route/internal/operator"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// testMPLSSources are the tunnel sources of the MPLS tests.
var testMPLSSources = op.MPLSConfig{
	SourceV4: netip.MustParseAddr("192.0.2.254"),
	SourceV6: netip.MustParseAddr("2001:db8::fe"),
}

// testMPLSRoute returns an MPLS route to the prefix through the nexthop with
// one label, weighted by a 13238:1 large community when weight is nonzero.
func testMPLSRoute(prefix string, nexthop string, label uint32, weight uint32) rib.Route {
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
	return route
}

// Test_BuildMPLSRules_TunnelFamilyFollowsNexthop verifies that each rule
// takes the source of its nexthop's family, an IPv4-mapped nexthop counting
// as IPv4, carries the outermost label and the route's weight and no counter
// name, and that the rules keep the order of the routes.
func Test_BuildMPLSRules_TunnelFamilyFollowsNexthop(t *testing.T) {
	rules, skipped := op.BuildMPLSRules([]rib.Route{
		testMPLSRoute("2001:db8:1::/48", "2001:db8::1", 200, 0),
		testMPLSRoute("10.0.0.0/24", "::ffff:198.51.100.1", 100, 5),
	}, testMPLSSources)

	require.Empty(t, skipped)
	require.Len(t, rules, 2)

	v6 := rules[0]
	v4 := rules[1]
	prefix, err := v4.GetPrefix().ToPrefix()
	require.NoError(t, err)
	require.Equal(t, netip.MustParsePrefix("10.0.0.0/24"), prefix)
	require.Empty(t, v4.GetNexthop().GetCounter(), "MPLS rules carry no counter name")
	destination, err := v4.GetNexthop().GetDestinationIp().ToAddr()
	require.NoError(t, err)
	require.Equal(t, netip.MustParseAddr("198.51.100.1"), destination)
	source, err := v4.GetNexthop().GetSourceIp().ToAddr()
	require.NoError(t, err)
	require.Equal(t, testMPLSSources.SourceV4, source)
	require.Equal(t, uint32(100), v4.GetNexthop().GetLabel())
	require.Equal(t, uint64(5), v4.GetNexthop().GetWeight())

	source, err = v6.GetNexthop().GetSourceIp().ToAddr()
	require.NoError(t, err)
	require.Equal(t, testMPLSSources.SourceV6, source)
	require.Equal(t, uint64(1), v6.GetNexthop().GetWeight(), "a route without a weight community weighs 1")
}

// Test_BuildMPLSRules_Empty verifies that an empty RIB builds an empty
// table rather than failing.
func Test_BuildMPLSRules_Empty(t *testing.T) {
	rules, skipped := op.BuildMPLSRules(nil, testMPLSSources)

	require.Empty(t, rules)
	require.Empty(t, skipped)
}

// Test_BuildMPLSRules_TunnelFamily verifies that a tunnel's destination and
// source take the nexthop's family, whatever the prefix's family.
func Test_BuildMPLSRules_TunnelFamily(t *testing.T) {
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
			rules, skipped := op.BuildMPLSRules(
				[]rib.Route{testMPLSRoute(tc.prefix, tc.nexthop, 100, 0)},
				testMPLSSources,
			)
			require.Empty(t, skipped)
			require.Len(t, rules, 1)

			destination, err := rules[0].GetNexthop().GetDestinationIp().ToAddr()
			require.NoError(t, err)
			source, err := rules[0].GetNexthop().GetSourceIp().ToAddr()
			require.NoError(t, err)
			require.Equal(t, netip.MustParseAddr(tc.destination), destination)
			require.Equal(t, tc.source, source)
		})
	}
}

// Test_BuildMPLSRules_FirstWeightCommunity verifies that a route carrying
// two weight communities is published with the first one's, the weight
// the MPLS RIB ranks it by.
func Test_BuildMPLSRules_FirstWeightCommunity(t *testing.T) {
	route := testMPLSRoute("2001:db8:1::/48", "2001:db8::1", 100, 5)
	route.LargeCommunities = append(route.LargeCommunities, rib.LargeCommunity{
		GlobalAdministrator: 13238,
		LocalDataPart1:      1,
		LocalDataPart2:      7,
	})

	rules, _ := op.BuildMPLSRules([]rib.Route{route}, testMPLSSources)
	require.Len(t, rules, 1)
	require.Equal(t, uint64(5), rules[0].GetNexthop().GetWeight())
}
