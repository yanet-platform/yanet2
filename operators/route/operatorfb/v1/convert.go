package operatorfb

import (
	"fmt"
	"iter"
	"math"
	"net/netip"
	"slices"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// PutRIBRoute writes one route and marks it as best when the caller selected it.
func PutRIBRoute(builder *flatbuffers.Builder, route *rib.Route, best bool) (flatbuffers.UOffsetT, error) {
	var communities flatbuffers.UOffsetT
	if count := len(route.LargeCommunities); count > 0 {
		RouteStartLargeCommunitiesVector(builder, count)
		for idx := count - 1; idx >= 0; idx-- {
			community := route.LargeCommunities[idx]
			CreateLargeCommunity(builder, community.GlobalAdministrator, community.LocalDataPart1, community.LocalDataPart2)
		}
		communities = builder.EndVector(count)
	}
	prefix, err := commonfb.PutIPPrefix(builder, route.Prefix)
	if err != nil {
		return 0, err
	}
	nextHop := commonfb.PutIPAddress(builder, route.NextHop)
	var peer, labels flatbuffers.UOffsetT
	if route.Peer.IsValid() {
		peer = commonfb.PutIPAddress(builder, route.Peer)
	}
	if len(route.MplsLabelStack) != 0 {
		RouteStartMplsLabelStackVector(builder, len(route.MplsLabelStack))
		for _, label := range slices.Backward(route.MplsLabelStack) {
			builder.PrependUint32(label)
		}
		labels = builder.EndVector(len(route.MplsLabelStack))
	}
	RouteStart(builder)
	RouteAddPrefix(builder, prefix)
	RouteAddNextHop(builder, nextHop)
	RouteAddPeer(builder, peer)
	RouteAddRouteDistinguisher(builder, route.RD)
	RouteAddPeerAs(builder, route.PeerAS)
	RouteAddOriginAs(builder, route.OriginAS)
	RouteAddMed(builder, route.Med)
	RouteAddPref(builder, route.Pref)
	RouteAddAsPathLen(builder, uint32(route.ASPathLen))
	RouteAddSource(builder, RouteSourceID(route.SourceID))
	RouteAddLargeCommunities(builder, communities)
	RouteAddIsBest(builder, best)
	RouteAddGlobalId(builder, route.GlobalID)
	RouteAddIfindex(builder, route.Ifindex)
	RouteAddMplsLabelStack(builder, labels)
	return RouteEnd(builder), nil
}

// RIBRoutes decodes a validated batch in wire order. Both attribute
// vectors advance past rejected routes as well as accepted ones.
func (m *FeedRIBRequest) RIBRoutes() iter.Seq2[rib.Route, error] {
	return func(yield func(rib.Route, error) bool) {
		var update Update
		var communityOffset, labelOffset int
		for idx := range m.UpdatesLength() {
			m.Updates(&update, idx)
			route, err := m.decodeRoute(&update, communityOffset, labelOffset)
			communityOffset += int(update.LargeCommunityCount())
			labelOffset += int(update.MplsLabelCount())
			if !yield(route, err) {
				return
			}
		}
	}
}

func updateAddress(address *commonfb.IPv6Address, family AddressFamily) (netip.Addr, error) {
	value := address.ToAddr()
	switch family {
	case AddressFamilyIPV4:
		if !value.Is4In6() {
			return netip.Addr{}, fmt.Errorf("expected IPv4-mapped address, got %s", value)
		}
		return value.Unmap(), nil
	case AddressFamilyIPV6:
		return value, nil
	default:
		return netip.Addr{}, fmt.Errorf("invalid address family %d", family)
	}
}

func (m *FeedRIBRequest) decodeRoute(update *Update, communityOffset, labelOffset int) (rib.Route, error) {
	var address commonfb.IPv6Address
	network, err := updateAddress(update.Prefix(&address), update.PrefixFamily())
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid prefix: %w", err)
	}
	prefix, err := network.Prefix(int(update.PrefixLen()))
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid prefix: %w", err)
	}
	nextHop, err := updateAddress(update.NextHop(&address), update.NextHopFamily())
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid next_hop: %w", err)
	}
	peer, err := updateAddress(update.Peer(&address), update.PeerFamily())
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid peer: %w", err)
	}

	// One long-lived route must not retain the rest of the batch.
	communities := make([]rib.LargeCommunity, update.LargeCommunityCount())
	var community LargeCommunity
	for idx := range communities {
		m.LargeCommunities(&community, communityOffset+idx)
		communities[idx] = rib.LargeCommunity{
			GlobalAdministrator: community.GlobalAdministrator(),
			LocalDataPart1:      community.LocalDataPart1(),
			LocalDataPart2:      community.LocalDataPart2(),
		}
	}
	labels := make([]uint32, update.MplsLabelCount())
	for idx := range labels {
		labels[idx] = m.MplsLabelStack(labelOffset + idx)
	}
	source := rib.RouteSourceUnknown
	switch update.Source() {
	case RouteSourceIDROUTE_SOURCE_ID_BIRD:
		source = rib.RouteSourceBird
	case RouteSourceIDROUTE_SOURCE_ID_STATIC:
		source = rib.RouteSourceStatic
	}

	return rib.Route{
		Prefix:           prefix,
		NextHop:          nextHop,
		Peer:             peer,
		GlobalID:         update.GlobalId(),
		Ifindex:          update.Ifindex(),
		RD:               update.RouteDistinguisher(),
		LargeCommunities: communities,
		UpdatedAt:        time.Now(),
		PeerAS:           update.PeerAs(),
		OriginAS:         update.OriginAs(),
		Med:              update.Med(),
		Pref:             update.Pref(),
		// Saturation keeps an overlong AS path from wrapping to the best cost.
		ASPathLen:      uint8(min(update.AsPathLen(), math.MaxUint8)),
		SourceID:       source,
		MplsLabelStack: labels,
		ToRemove:       update.IsDelete(),
	}, nil
}
