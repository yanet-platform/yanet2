package operator

import (
	"fmt"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// BuildMPLSRules turns the routes MPLSRIB.Best returns into route-mpls
// rules, one per route, and returns why each skipped route was left out.
//
// A tunnel starts at the source of its nexthop's family, not the prefix's.
// BIRD hands over an IPv4 nexthop as an IPv4-mapped address. A manual rule
// brings its own source and counter, the others carry no counter name.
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

func mplsRule(route *rib.Route, sources MPLSConfig) (*routemplspb.Rule, error) {
	destination := route.NextHop.Unmap()
	source := sources.SourceV6
	if destination.Is4() {
		source = sources.SourceV4
	}
	var counter string
	if route.Tunnel != nil {
		source = route.Tunnel.Source
		counter = route.Tunnel.Counter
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
			Weight:        route.Weight(sources.WeightCommunity.Community()),
			Counter:       counter,
		},
	}, nil
}
