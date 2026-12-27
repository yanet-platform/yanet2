package rib

import (
	"net/netip"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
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

// NewFeedBatch packs the leading routes of a dump and returns their count.
//
// The adapter splits at 2 MiB between routes. A single oversized route
// travels alone. The fixed allowance covers the root offset, table and
// vtable (38 bytes), four lengths, the name terminator and alignment.
func NewFeedBatch(name string, routes []Route) (*xgrpc.FlatBuffer[operatorfb.FeedRIBRequest], int) {
	const (
		maxUpdateBytes = 2 << 20
		envelope       = 72
		updateSize     = 104
	)
	size := envelope + len(name)
	var communityCount, labelCount int
	for idx := range routes {
		communities := len(routes[idx].LargeCommunities)
		labels := len(routes[idx].MplsLabelStack)
		additional := updateSize + (3*communities+labels)*flatbuffers.SizeUint32
		if idx > 0 && size+additional > maxUpdateBytes {
			routes = routes[:idx]
			break
		}
		size += additional
		communityCount += communities
		labelCount += labels
	}

	builder := flatbuffers.NewBuilder(size)
	operatorfb.FeedRIBRequestStartUpdatesVector(builder, len(routes))
	for idx := len(routes) - 1; idx >= 0; idx-- {
		routes[idx].PutUpdate(builder)
	}
	updates := builder.EndVector(len(routes))

	var communities, labels flatbuffers.UOffsetT
	if communityCount > 0 {
		operatorfb.FeedRIBRequestStartLargeCommunitiesVector(builder, communityCount)
		for idx := range slices.Backward(routes) {
			for _, community := range slices.Backward(routes[idx].LargeCommunities) {
				operatorfb.CreateLargeCommunity(builder, community.ASN, community.Function, community.Value)
			}
		}
		communities = builder.EndVector(communityCount)
	}
	if labelCount > 0 {
		operatorfb.FeedRIBRequestStartMplsLabelStackVector(builder, labelCount)
		for idx := range slices.Backward(routes) {
			for _, label := range slices.Backward(routes[idx].MplsLabelStack) {
				builder.PrependUint32(label)
			}
		}
		labels = builder.EndVector(labelCount)
	}

	target := builder.CreateString(name)
	operatorfb.FeedRIBRequestStart(builder)
	operatorfb.FeedRIBRequestAddName(builder, target)
	operatorfb.FeedRIBRequestAddUpdates(builder, updates)
	operatorfb.FeedRIBRequestAddLargeCommunities(builder, communities)
	operatorfb.FeedRIBRequestAddMplsLabelStack(builder, labels)
	builder.Finish(operatorfb.FeedRIBRequestEnd(builder))
	return xgrpc.TakeFlatBuffer[operatorfb.FeedRIBRequest](builder), len(routes)
}

// PutUpdate appends the fixed part of a route to an open update vector.
func (m *Route) PutUpdate(builder *flatbuffers.Builder) {
	update := operatorfb.UpdateT{
		Prefix:              commonfb.NewIPv6Address(m.Prefix.Masked().Addr().As16()),
		NextHop:             commonfb.NewIPv6Address(m.NextHop.As16()),
		Peer:                commonfb.NewIPv6Address(m.Peer.As16()),
		PrefixFamily:        operatorfb.AddressFamily(m.Prefix.Addr().BitLen()),
		NextHopFamily:       operatorfb.AddressFamily(m.NextHop.BitLen()),
		PeerFamily:          operatorfb.AddressFamily(m.Peer.BitLen()),
		PrefixLen:           uint8(m.Prefix.Bits()),
		RouteDistinguisher:  m.RD,
		Med:                 m.Med,
		Pref:                m.Pref,
		AsPathLen:           m.ASPathLen,
		Source:              operatorfb.RouteSourceID(m.SourceID),
		GlobalId:            m.GlobalID,
		Ifindex:             m.Ifindex,
		LargeCommunityCount: uint32(len(m.LargeCommunities)),
		MplsLabelCount:      uint32(len(m.MplsLabelStack)),
		IsDelete:            m.ToRemove,
	}
	if len(m.ASPath) > 0 {
		update.PeerAs = m.ASPath[0]
		update.OriginAs = m.ASPath[len(m.ASPath)-1]
	}
	update.Pack(builder)
}
