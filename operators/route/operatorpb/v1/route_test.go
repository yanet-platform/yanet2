package operatorpb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	operatorpb "github.com/yanet-platform/yanet2/operators/route/operatorpb/v1"
)

// Test_ShowRoutesRequest_Validate verifies that route listing requires a
// config name and rejects both family filters together.
func Test_ShowRoutesRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorpb.ShowRoutesRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.ShowRoutesRequest{}, message: "name is required"},
		{name: "name set", request: &operatorpb.ShowRoutesRequest{Name: "route0"}},
		{name: "IPv4 only", request: &operatorpb.ShowRoutesRequest{Name: "route0", Ipv4Only: true}},
		{name: "IPv6 only", request: &operatorpb.ShowRoutesRequest{Name: "route0", Ipv6Only: true}},
		{
			name:    "both family filters",
			request: &operatorpb.ShowRoutesRequest{Name: "route0", Ipv4Only: true, Ipv6Only: true},
			message: "ipv4_only and ipv6_only must not both be set",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
		request *operatorpb.LookupRouteRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.LookupRouteRequest{}, message: "name is required"},
		{name: "name set without address", request: &operatorpb.LookupRouteRequest{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
	nexthops := []*commonpb.IPAddress{{}, {}}

	cases := []struct {
		name    string
		request *operatorpb.InsertRouteRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.InsertRouteRequest{}, message: "name is required"},
		{
			name:    "empty nexthops",
			request: &operatorpb.InsertRouteRequest{Name: "route0"},
			message: "nexthop_addrs is required",
		},
		{
			name: "multiple bird nexthops",
			request: &operatorpb.InsertRouteRequest{
				Name:         "route0",
				NexthopAddrs: nexthops,
				SourceId:     operatorpb.RouteSourceID_ROUTE_SOURCE_ID_BIRD,
			},
			message: "nexthop_addrs must contain at most one address for non-static source",
		},
		{
			name: "single bird nexthop",
			request: &operatorpb.InsertRouteRequest{
				Name:         "route0",
				NexthopAddrs: []*commonpb.IPAddress{{}},
				SourceId:     operatorpb.RouteSourceID_ROUTE_SOURCE_ID_BIRD,
			},
		},
		{
			name: "multiple static nexthops",
			request: &operatorpb.InsertRouteRequest{
				Name:         "route0",
				NexthopAddrs: nexthops,
				SourceId:     operatorpb.RouteSourceID_ROUTE_SOURCE_ID_STATIC,
			},
		},
		{
			name: "unset source",
			request: &operatorpb.InsertRouteRequest{
				Name:         "route0",
				NexthopAddrs: nexthops,
			},
			message: "source_id is required",
		},
		{
			name: "source outside enum",
			request: &operatorpb.InsertRouteRequest{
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
			err := tc.request.Validate()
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
		request *operatorpb.DeleteRouteRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.DeleteRouteRequest{}, message: "name is required"},
		{
			name:    "empty nexthops",
			request: &operatorpb.DeleteRouteRequest{Name: "route0"},
			message: "nexthop_addrs is required",
		},
		{
			name: "name and nexthop set without parsable values",
			request: &operatorpb.DeleteRouteRequest{
				Name:         "route0",
				NexthopAddrs: []*commonpb.IPAddress{{}},
				SourceId:     operatorpb.RouteSourceID_ROUTE_SOURCE_ID_STATIC,
			},
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
		request *operatorpb.FlushRoutesRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.FlushRoutesRequest{}, message: "name is required"},
		{name: "name set", request: &operatorpb.FlushRoutesRequest{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_Update_Validate verifies that every streamed update carries its
// target name while a missing route remains a valid flush event.
func Test_Update_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorpb.Update
		message string
	}{
		{name: "empty name", request: &operatorpb.Update{}, message: "name is required"},
		{name: "named flush update", request: &operatorpb.Update{Name: "route0"}},
		{name: "named route update", request: &operatorpb.Update{Name: "route0", Route: &operatorpb.Route{}}},
		{name: "nil update", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_FeedRIBBatchRequest_Validate verifies that batches, flushes and
// heartbeats all require a RIB name.
func Test_FeedRIBBatchRequest_Validate(t *testing.T) {
	for _, request := range []*operatorpb.FeedRIBBatchRequest{
		{},
		{Heartbeat: true},
		{Updates: []*operatorpb.FeedRIBBatchRequest_Update{{Route: &operatorpb.Route{}}}},
	} {
		require.EqualError(t, request.Validate(), "name is required")
		request.Name = "route0"
		require.NoError(t, request.Validate())
	}
}

// Test_CountMPLSRoutesRequest_Validate verifies that MPLS route counting
// requires a config name and rejects both family filters together.
func Test_CountMPLSRoutesRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *operatorpb.CountMPLSRoutesRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.CountMPLSRoutesRequest{}, message: "name is required"},
		{name: "name set", request: &operatorpb.CountMPLSRoutesRequest{Name: "route0"}},
		{
			name:    "both family filters",
			request: &operatorpb.CountMPLSRoutesRequest{Name: "route0", Ipv4Only: true, Ipv6Only: true},
			message: "ipv4_only and ipv6_only must not both be set",
		},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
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
		request *operatorpb.LookupMPLSRouteRequest
		message string
	}{
		{name: "empty name", request: &operatorpb.LookupMPLSRouteRequest{}, message: "name is required"},
		{name: "name set without address", request: &operatorpb.LookupMPLSRouteRequest{Name: "route0"}},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
