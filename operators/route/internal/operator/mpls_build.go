package operator

import (
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// BuildMPLSTable preserves the order of the best routes, skipping invalid
// prefixes. The tunnel family follows the nexthop even for a cross-family VPN.
func BuildMPLSTable(
	name string, routes []*rib.Route, sources MPLSConfig,
) (*xgrpc.FlatBuffer[routemplsfb.CreateConfigRequest], int, []error) {
	builder := routemplsfb.NewRulesBuilder(len(routes))
	offsets := make([]flatbuffers.UOffsetT, 0, len(routes))
	var source4, source6 flatbuffers.UOffsetT
	var skipped []error
	community := sources.WeightCommunity.Community()
	for _, route := range routes {
		prefix, err := commonfb.PutIPPrefix(builder, route.Prefix)
		if err != nil {
			skipped = append(skipped, fmt.Errorf("invalid prefix %q: %w", route.Prefix, err))
			continue
		}

		// BIRD reports IPv4 nexthops as IPv4-mapped addresses.
		destination := route.NextHop.Unmap()
		source, address := &source6, sources.SourceV6
		if destination.Is4() {
			source, address = &source4, sources.SourceV4
		}
		if *source == 0 {
			*source = commonfb.PutIPAddress(builder, address)
		}
		offsets = append(offsets, routemplsfb.PutTunnelRule(
			builder, prefix, *source, destination, route.Label(), route.Weight(community), "",
		))
	}
	if len(offsets) == 0 {
		return nil, 0, skipped
	}

	target := builder.CreateString(name)
	rules := builder.CreateVectorOfTables(offsets)
	routemplsfb.CreateConfigRequestStart(builder)
	routemplsfb.CreateConfigRequestAddName(builder, target)
	routemplsfb.CreateConfigRequestAddRules(builder, rules)
	builder.Finish(routemplsfb.CreateConfigRequestEnd(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.CreateConfigRequest](builder), len(offsets), skipped
}
