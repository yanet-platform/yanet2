package operatorfb

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"time"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

// RouteRecord writes both BIRD announcements and RIB snapshots directly
// from native addresses. The community vector must belong to this builder.
type RouteRecord struct {
	Prefix      netip.Prefix
	NextHop     netip.Addr
	Peer        netip.Addr
	RD          uint64
	PeerAS      uint32
	OriginAS    uint32
	Med         uint32
	Pref        uint32
	ASPathLen   uint32
	Source      RouteSourceID
	Communities flatbuffers.UOffsetT
	IsBest      bool
	GlobalID    uint32
	Ifindex     uint32
	Labels      []uint32
}

func (m *RouteRecord) Put(builder *flatbuffers.Builder) (flatbuffers.UOffsetT, error) {
	prefix, err := commonfb.PutIPPrefix(builder, m.Prefix)
	if err != nil {
		return 0, err
	}
	nextHop := commonfb.PutIPAddress(builder, m.NextHop)
	var peer, labels flatbuffers.UOffsetT
	if m.Peer.IsValid() {
		peer = commonfb.PutIPAddress(builder, m.Peer)
	}
	if len(m.Labels) != 0 {
		RouteStartMplsLabelStackVector(builder, len(m.Labels))
		for _, label := range slices.Backward(m.Labels) {
			builder.PrependUint32(label)
		}
		labels = builder.EndVector(len(m.Labels))
	}
	RouteStart(builder)
	RouteAddPrefix(builder, prefix)
	RouteAddNextHop(builder, nextHop)
	RouteAddPeer(builder, peer)
	RouteAddRouteDistinguisher(builder, m.RD)
	RouteAddPeerAs(builder, m.PeerAS)
	RouteAddOriginAs(builder, m.OriginAS)
	RouteAddMed(builder, m.Med)
	RouteAddPref(builder, m.Pref)
	RouteAddAsPathLen(builder, m.ASPathLen)
	RouteAddSource(builder, m.Source)
	RouteAddLargeCommunities(builder, m.Communities)
	RouteAddIsBest(builder, m.IsBest)
	RouteAddGlobalId(builder, m.GlobalID)
	RouteAddIfindex(builder, m.Ifindex)
	RouteAddMplsLabelStack(builder, labels)
	return RouteEnd(builder), nil
}

// PutRIBRoute writes one route and marks it as best when the caller selected it.
func PutRIBRoute(builder *flatbuffers.Builder, route *rib.Route, best bool) (flatbuffers.UOffsetT, error) {
	record := RouteRecord{
		Prefix:    route.Prefix,
		NextHop:   route.NextHop,
		Peer:      route.Peer,
		RD:        route.RD,
		PeerAS:    route.PeerAS,
		OriginAS:  route.OriginAS,
		Med:       route.Med,
		Pref:      route.Pref,
		ASPathLen: uint32(route.ASPathLen),
		Source:    RouteSourceID(route.SourceID),
		IsBest:    best,
		GlobalID:  route.GlobalID,
		Ifindex:   route.Ifindex,
		Labels:    route.MplsLabelStack,
	}
	if count := len(route.LargeCommunities); count > 0 {
		RouteStartLargeCommunitiesVector(builder, count)
		for idx := count - 1; idx >= 0; idx-- {
			community := route.LargeCommunities[idx]
			CreateLargeCommunity(builder, community.GlobalAdministrator, community.LocalDataPart1, community.LocalDataPart2)
		}
		record.Communities = builder.EndVector(count)
	}
	return record.Put(builder)
}

// ToRIBRoute copies attributes retained by the RIB out of the incoming batch.
func (m *Update) ToRIBRoute() (rib.Route, error) {
	var route Route
	if m.Route(&route) == nil {
		return rib.Route{}, errors.New("route is required")
	}
	var network commonfb.IPPrefix
	prefix, err := route.Prefix(&network).ToPrefix()
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid prefix: %w", err)
	}
	var address commonfb.IPAddress
	nextHop, err := route.NextHop(&address).ToAddr()
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid next_hop: %w", err)
	}
	peer, err := route.Peer(&address).ToAddr()
	if err != nil {
		return rib.Route{}, fmt.Errorf("invalid peer: %w", err)
	}

	communities := make([]rib.LargeCommunity, route.LargeCommunitiesLength())
	var community LargeCommunity
	for idx := range communities {
		route.LargeCommunities(&community, idx)
		communities[idx] = rib.LargeCommunity{
			GlobalAdministrator: community.GlobalAdministrator(),
			LocalDataPart1:      community.LocalDataPart1(),
			LocalDataPart2:      community.LocalDataPart2(),
		}
	}
	labels := make([]uint32, route.MplsLabelStackLength())
	for idx := range labels {
		labels[idx] = route.MplsLabelStack(idx)
	}
	source := rib.RouteSourceUnknown
	switch route.Source() {
	case RouteSourceIDROUTE_SOURCE_ID_BIRD:
		source = rib.RouteSourceBird
	case RouteSourceIDROUTE_SOURCE_ID_STATIC:
		source = rib.RouteSourceStatic
	}

	return rib.Route{
		Prefix:           prefix,
		NextHop:          nextHop,
		Peer:             peer,
		GlobalID:         route.GlobalId(),
		Ifindex:          route.Ifindex(),
		RD:               route.RouteDistinguisher(),
		LargeCommunities: communities,
		UpdatedAt:        time.Now(),
		PeerAS:           route.PeerAs(),
		OriginAS:         route.OriginAs(),
		Med:              route.Med(),
		Pref:             route.Pref(),
		// Saturation keeps an overlong AS path from wrapping to the best cost.
		ASPathLen:      uint8(min(route.AsPathLen(), math.MaxUint8)),
		SourceID:       source,
		MplsLabelStack: labels,
		ToRemove:       m.IsDelete(),
	}, nil
}
