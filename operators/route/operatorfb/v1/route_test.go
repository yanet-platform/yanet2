package operatorfb_test

import (
	"math"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	operatorfb "github.com/yanet-platform/yanet2/operators/route/operatorfb/v1"
)

// receiveRequest supplies the same view as a handler receives, preserving nil.
func receiveRequest[Root any](message interface {
	Pack(*flatbuffers.Builder) flatbuffers.UOffsetT
}) *Root {
	builder := flatbuffers.NewBuilder(0)
	offset := message.Pack(builder)
	if offset == 0 {
		return nil
	}
	builder.Finish(offset)
	return fbtest.Receive(xgrpc.TakeFlatBuffer[Root](builder))
}

// Test_ShowRoutesRequest_Validate verifies that route listing requires a
// config name and rejects both family filters together.
func Test_ShowRoutesRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorfb.ShowRoutesRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.ShowRoutesRequestT{}, message: "name is required"},
		{name: "name set", request: &operatorfb.ShowRoutesRequestT{Name: "route0"}},
		{name: "IPv4 only", request: &operatorfb.ShowRoutesRequestT{Name: "route0", Ipv4Only: true}},
		{name: "IPv6 only", request: &operatorfb.ShowRoutesRequestT{Name: "route0", Ipv6Only: true}},
		{
			name:    "both family filters",
			request: &operatorfb.ShowRoutesRequestT{Name: "route0", Ipv4Only: true, Ipv6Only: true},
			message: "ipv4_only and ipv6_only must not both be set",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.ShowRoutesRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_LookupRouteRequest_Validate verifies that lookup requires a config
// name while leaving address decoding to the handler.
func Test_LookupRouteRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorfb.LookupRouteRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.LookupRouteRequestT{}, message: "name is required"},
		{name: "name set without address", request: &operatorfb.LookupRouteRequestT{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.LookupRouteRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_InsertRouteRequest_Validate verifies that route insertion requires
// nexthops and limits non-static routes to one nexthop.
//
// An unset or unknown route source is rejected.
func Test_InsertRouteRequest_Validate(t *testing.T) {
	nexthops := []*commonfb.IPAddressT{{}, {}}

	cases := []struct {
		name    string
		request *operatorfb.InsertRouteRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.InsertRouteRequestT{}, message: "name is required"},
		{
			name:    "empty nexthops",
			request: &operatorfb.InsertRouteRequestT{Name: "route0"},
			message: "nexthop_addrs is required",
		},
		{
			name: "multiple bird nexthops",
			request: &operatorfb.InsertRouteRequestT{
				Name:         "route0",
				NexthopAddrs: nexthops,
				SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
			},
			message: "nexthop_addrs must contain at most one address for non-static source",
		},
		{
			name: "single bird nexthop",
			request: &operatorfb.InsertRouteRequestT{
				Name:         "route0",
				NexthopAddrs: []*commonfb.IPAddressT{{}},
				SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_BIRD,
			},
		},
		{
			name: "multiple static nexthops",
			request: &operatorfb.InsertRouteRequestT{
				Name:         "route0",
				NexthopAddrs: nexthops,
				SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
			},
		},
		{
			name: "unset source",
			request: &operatorfb.InsertRouteRequestT{
				Name:         "route0",
				NexthopAddrs: nexthops,
			},
			message: "source_id is required",
		},
		{
			name: "source outside enum",
			request: &operatorfb.InsertRouteRequestT{
				Name:         "route0",
				NexthopAddrs: nexthops,
				SourceId:     3,
			},
			message: "source_id unknown value 3",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.InsertRouteRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_DeleteRouteRequest_Validate verifies that route deletion requires a
// name and at least one nexthop while leaving address and prefix parsing out.
func Test_DeleteRouteRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorfb.DeleteRouteRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.DeleteRouteRequestT{}, message: "name is required"},
		{
			name:    "empty nexthops",
			request: &operatorfb.DeleteRouteRequestT{Name: "route0"},
			message: "nexthop_addrs is required",
		},
		{
			name: "name and nexthop set without parsable values",
			request: &operatorfb.DeleteRouteRequestT{
				Name:         "route0",
				NexthopAddrs: []*commonfb.IPAddressT{{}},
				SourceId:     operatorfb.RouteSourceIDROUTE_SOURCE_ID_STATIC,
			},
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.DeleteRouteRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_FlushRoutesRequest_Validate verifies that flushing requires a config
// name and has no parser-dependent validation.
func Test_FlushRoutesRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorfb.FlushRoutesRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.FlushRoutesRequestT{}, message: "name is required"},
		{name: "name set", request: &operatorfb.FlushRoutesRequestT{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.FlushRoutesRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_FeedRIBRequest_Validate verifies that batches, flushes and
// heartbeats all require a RIB name.
func Test_FeedRIBRequest_Validate(t *testing.T) {
	var missing *operatorfb.FeedRIBRequest
	require.EqualError(t, missing.Validate(), "name is required")

	for _, request := range []*operatorfb.FeedRIBRequestT{
		{},
		{Heartbeat: true},
		{Updates: []*operatorfb.UpdateT{countedUpdate(0, 0)}},
	} {
		require.EqualError(t, receiveRequest[operatorfb.FeedRIBRequest](request).Validate(), "name is required")
		request.Name = "route0"
		require.NoError(t, receiveRequest[operatorfb.FeedRIBRequest](request).Validate())
	}
}

// countedUpdate leaves address families unset to isolate batch validation.
func countedUpdate(communities, labels uint32) *operatorfb.UpdateT {
	return &operatorfb.UpdateT{
		Prefix:              &commonfb.IPv6AddressT{},
		NextHop:             &commonfb.IPv6AddressT{},
		Peer:                &commonfb.IPv6AddressT{},
		LargeCommunityCount: communities,
		MplsLabelCount:      labels,
	}
}

// Test_FeedRIBRequest_AttributeCounts verifies that both sums must match
// their vectors exactly, even when a sum overflows 32 bits.
func Test_FeedRIBRequest_AttributeCounts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updates []*operatorfb.UpdateT
		field   string
	}{
		{name: "one entry in each vector", updates: []*operatorfb.UpdateT{countedUpdate(1, 0), countedUpdate(0, 1)}},
		{name: "missing community", updates: []*operatorfb.UpdateT{countedUpdate(2, 1)}, field: "large_communities"},
		{name: "extra community", updates: []*operatorfb.UpdateT{countedUpdate(0, 1)}, field: "large_communities"},
		{name: "missing label", updates: []*operatorfb.UpdateT{countedUpdate(1, 2)}, field: "mpls_label_stack"},
		{name: "extra label", updates: []*operatorfb.UpdateT{countedUpdate(1, 0)}, field: "mpls_label_stack"},
		{
			name:    "counts wrap to the vector length",
			updates: []*operatorfb.UpdateT{countedUpdate(math.MaxUint32, 0), countedUpdate(2, 1)},
			field:   "large_communities",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := receiveRequest[operatorfb.FeedRIBRequest](&operatorfb.FeedRIBRequestT{
				Name:             "route0",
				Updates:          tc.updates,
				LargeCommunities: []*operatorfb.LargeCommunityT{{}},
				MplsLabelStack:   []uint32{100},
			})
			err := batch.Validate()
			if tc.field == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.field)
			}
		})
	}
}

// Test_CountMPLSRoutesRequest_Validate verifies that MPLS route counting
// requires a config name and rejects both family filters together.
func Test_CountMPLSRoutesRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorfb.CountMPLSRoutesRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.CountMPLSRoutesRequestT{}, message: "name is required"},
		{name: "name set", request: &operatorfb.CountMPLSRoutesRequestT{Name: "route0"}},
		{
			name:    "both family filters",
			request: &operatorfb.CountMPLSRoutesRequestT{Name: "route0", Ipv4Only: true, Ipv6Only: true},
			message: "ipv4_only and ipv6_only must not both be set",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.CountMPLSRoutesRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_LookupMPLSRouteRequest_Validate verifies that MPLS lookup requires a
// config name while leaving address decoding to the handler.
func Test_LookupMPLSRouteRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorfb.LookupMPLSRouteRequestT
		message string
	}{
		{name: "empty name", request: &operatorfb.LookupMPLSRouteRequestT{}, message: "name is required"},
		{name: "name set without address", request: &operatorfb.LookupMPLSRouteRequestT{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := receiveRequest[operatorfb.LookupMPLSRouteRequest](tc.request).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
