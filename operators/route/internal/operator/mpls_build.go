package operator

import (
	"fmt"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// BuildMPLSRules turns the best routes of an MPLS RIB into the route-mpls
// rules of the whole table, one rule per route in route order.
//
// The routes are those MPLSRIB.Best returns, one per tunnel of a prefix, so
// no two rules name the same tunnel. The tunnel takes the family of the
// nexthop, not of the prefix, and starts at the configured source address of
// that family: BIRD hands over an IPv4 nexthop as an IPv4-mapped address, for
// an IPv6 route as well. The rules carry no counter name. It also returns,
// for every route it left out, why the wire cannot carry it.
func BuildMPLSRules(routes []rib.Route, sources MPLSConfig) ([]*routemplspb.Rule, []error) {
	rules := make([]*routemplspb.Rule, 0, len(routes))
	var skipped []error
	for idx := range routes {
		rule, err := mplsRule(&routes[idx], sources)
		if err != nil {
			skipped = append(skipped, err)
			continue
		}
		rules = append(rules, rule)
	}
	return rules, skipped
}

// mplsRule converts one MPLS route to its route-mpls rule.
func mplsRule(route *rib.Route, sources MPLSConfig) (*routemplspb.Rule, error) {
	destination := route.NextHop.Unmap()
	source := sources.SourceV6
	if destination.Is4() {
		source = sources.SourceV4
	}

	prefix, err := commonpb.NewIPPrefixFromPrefix(route.Prefix)
	if err != nil {
		return nil, fmt.Errorf("invalid prefix %q: %w", route.Prefix, err)
	}

	return &routemplspb.Rule{
		Prefix: prefix,
		Nexthop: &routemplspb.NextHop{
			Kind:          routemplspb.ActionKind_ACTION_KIND_TUNNEL,
			Label:         route.Label(),
			DestinationIp: commonpb.NewIPAddressFromAddr(destination),
			SourceIp:      commonpb.NewIPAddressFromAddr(source),
			Weight:        route.Weight(),
		},
	}, nil
}
