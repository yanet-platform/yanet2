package rib

import (
	"net"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

type RouteSourceID uint8

const (
	RouteSourceUnknown RouteSourceID = iota
	RouteSourceStatic
	RouteSourceBird
)

type Community struct {
	ASN   uint16
	Value uint16
}

type ExtCommunity struct {
	Type    uint8
	SubType uint8
	Value   uint64
}

type LargeCommunity struct {
	ASN      uint32
	Function uint32
	Value    uint32
}

// Route stores information about network routes and associated BGP attributes.
// This information helps compute route costs, enabling the data plane to select
// the optimal route for traffic forwarding
type Route struct {
	// Prefix is used as a key in routing databases (RIB and FIB). An IPv4
	// prefix keeps its 4-byte address.
	Prefix netip.Prefix
	// NextHop is the IP address where traffic should be forwarded next.
	NextHop netip.Addr
	// Peer is the IP address of the BGP peer that advertised this route.
	//
	// This field is used to distinguish similar routes from different peers.
	// The same routes can have different costs.
	Peer netip.Addr
	// GlobalID identifies the peer globally, as reported by BIRD on the wire
	// immediately after the peer address.
	GlobalID uint32
	// RD stands for Route Distinguisher, as defined in RFC 4364.
	//
	// This field is used to distinguish similar routes to different systems.
	RD uint64
	// Communities are used to encode complementary route information
	Communities []Community
	// ExtCommunities are used to encode complementary route information
	ExtCommunities []ExtCommunity
	// LargeCommunities are used to encode complementary route information
	LargeCommunities []LargeCommunity
	// Ifindex is the egress interface index advertised by BIRD.
	//
	// BIRD sends it as a u32 attribute (id 0x12) in the route update.
	Ifindex uint32
	// Med (MULTI_EXIT_DISC) guides route selection, per RFC 4271 Section 5.1.4.
	//
	// This field participates in route cost calculation.
	Med uint32
	// Pref refers to Local Preference, influencing route choice,
	// as per RFC 4271 Section 5.1.5.
	//
	// This field participates in route cost calculation.
	Pref uint32
	// ASPath encodes the sequence of ASes to reach the target.
	ASPath []uint32
	// ASPathLen is the BGP decision-process AS-path length per RFC 4271 §9.1.2.2
	// and RFC 5065 §5.3: AS_SEQUENCE segments contribute their ASN count,
	// AS_SET contributes 1, AS_CONFED_SEQUENCE and AS_CONFED_SET contribute 0.
	ASPathLen uint32
	// Label stack corresponding to the route
	MplsLabelStack []uint32
	// Cluster list used to detect announce loops
	ClusterList []uint32
	// SourceID identifies the origin of this route's information,
	// such as static or Bird.
	SourceID RouteSourceID
	// ToRemove signals whether the route has been withdrawn from the routing table.
	ToRemove bool
}

// UpdateSizeBound reserves space for one more route before committing it
// to a batch. All preceding routes are charged at their actual size.
//
// Each of the update, route, prefix and two address tables can have its
// own vtable. Allow one aligned 64-bit slot per field, including the
// vtable pointer, plus inline prefix bytes and all four vector lengths.
func (m *Route) UpdateSizeBound() int {
	const (
		tables  = 5
		fields  = 2 + 15 + 2 + 2
		objects = (fields+tables)*flatbuffers.SizeUint64 + (fields+2*tables)*flatbuffers.SizeVOffsetT
		vectors = 4*flatbuffers.SizeUOffsetT + 2*net.IPv6len
	)
	return objects + commonfb.IPv6PrefixSize + vectors +
		(3*len(m.LargeCommunities)+len(m.MplsLabelStack))*flatbuffers.SizeUint32
}

// PutUpdate writes an announcement or withdrawal with its original path
// length and the first and last AS of the exported path.
func (m *Route) PutUpdate(builder *flatbuffers.Builder) (flatbuffers.UOffsetT, error) {
	record := operatorfb.RouteRecord{
		Prefix:    m.Prefix,
		NextHop:   m.NextHop,
		Peer:      m.Peer,
		RD:        m.RD,
		Med:       m.Med,
		Pref:      m.Pref,
		ASPathLen: m.ASPathLen,
		Source:    operatorfb.RouteSourceID(m.SourceID),
		GlobalID:  m.GlobalID,
		Ifindex:   m.Ifindex,
		Labels:    m.MplsLabelStack,
	}
	if len(m.ASPath) > 0 {
		record.PeerAS = m.ASPath[0]
		record.OriginAS = m.ASPath[len(m.ASPath)-1]
	}
	if count := len(m.LargeCommunities); count > 0 {
		operatorfb.RouteStartLargeCommunitiesVector(builder, count)
		for idx := count - 1; idx >= 0; idx-- {
			community := m.LargeCommunities[idx]
			operatorfb.CreateLargeCommunity(builder, community.ASN, community.Function, community.Value)
		}
		record.Communities = builder.EndVector(count)
	}
	route, err := record.Put(builder)
	if err != nil {
		return 0, err
	}
	operatorfb.UpdateStart(builder)
	operatorfb.UpdateAddRoute(builder, route)
	operatorfb.UpdateAddIsDelete(builder, m.ToRemove)
	return operatorfb.UpdateEnd(builder), nil
}
