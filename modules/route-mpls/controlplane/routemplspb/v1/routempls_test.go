package routemplspb_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
)

// Test_CreateConfigRequest_Validate verifies that a config name is required
// and that nested next-hop labels retain their repeated-field path.
func Test_CreateConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *routemplspb.CreateConfigRequest
		message string
	}{
		{
			name:    "empty name",
			request: &routemplspb.CreateConfigRequest{},
			message: "name is required",
		},
		{
			name: "missing prefix",
			request: &routemplspb.CreateConfigRequest{
				Name: "mpls0",
				Rules: []*routemplspb.Rule{{
					Nexthop: &routemplspb.NextHop{},
				}},
			},
			message: "rules[0]: prefix is required",
		},
		{
			name: "label above maximum",
			request: &routemplspb.CreateConfigRequest{
				Name: "mpls0",
				Rules: []*routemplspb.Rule{{
					Prefix:  &commonpb.IPPrefix{},
					Nexthop: &routemplspb.NextHop{Label: 1048576},
				}},
			},
			message: "rules[0]: nexthop: label 1048576 must be in range 0..1048575",
		},
		{
			name: "maximum label",
			request: &routemplspb.CreateConfigRequest{
				Name: "mpls0",
				Rules: []*routemplspb.Rule{{
					Prefix:  &commonpb.IPPrefix{},
					Nexthop: &routemplspb.NextHop{Label: 1048575},
				}},
			},
		},
		{
			name: "parser-owned fields omitted",
			request: &routemplspb.CreateConfigRequest{
				Name: "mpls0",
				Rules: []*routemplspb.Rule{{
					Prefix:  &commonpb.IPPrefix{},
					Nexthop: &routemplspb.NextHop{},
				}},
			},
		},
		{
			name: "counter containing NUL",
			request: &routemplspb.CreateConfigRequest{
				Name: "mpls0",
				Rules: []*routemplspb.Rule{{
					Prefix:  &commonpb.IPPrefix{},
					Nexthop: &routemplspb.NextHop{Counter: "unsafe\x00suffix"},
				}},
			},
			message: "rules[0]: nexthop: counter must not contain NUL",
		},
		{name: "nil request", message: "name is required"},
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

// Test_ShowConfigRequest_Validate verifies that a name is required and both
// family filters together are rejected.
func Test_ShowConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *routemplspb.ShowConfigRequest
		message string
	}{
		{name: "empty name", request: &routemplspb.ShowConfigRequest{}, message: "name is required"},
		{name: "name set", request: &routemplspb.ShowConfigRequest{Name: "mpls0"}},
		{name: "IPv4 only", request: &routemplspb.ShowConfigRequest{Name: "mpls0", Ipv4Only: true}},
		{name: "IPv6 only", request: &routemplspb.ShowConfigRequest{Name: "mpls0", Ipv6Only: true}},
		{
			name:    "both family filters",
			request: &routemplspb.ShowConfigRequest{Name: "mpls0", Ipv4Only: true, Ipv6Only: true},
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

// Test_DeleteConfigRequest_Validate verifies that an empty or nil request is
// rejected while a named request passes.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *routemplspb.DeleteConfigRequest
		message string
	}{
		{name: "empty name", request: &routemplspb.DeleteConfigRequest{}, message: "name is required"},
		{name: "name set", request: &routemplspb.DeleteConfigRequest{Name: "mpls0"}},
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

// Test_Rule_Validate verifies that prefix and next-hop messages are required
// while parser-owned address fields remain outside validation.
func Test_Rule_Validate(t *testing.T) {
	cases := []struct {
		name    string
		rule    *routemplspb.Rule
		message string
	}{
		{
			name:    "missing next hop",
			rule:    &routemplspb.Rule{Prefix: &commonpb.IPPrefix{}},
			message: "nexthop is required",
		},
		{
			name: "label at maximum",
			rule: &routemplspb.Rule{
				Prefix:  &commonpb.IPPrefix{},
				Nexthop: &routemplspb.NextHop{Label: 1048575},
			},
		},
		{
			name:    "label above maximum",
			rule:    &routemplspb.Rule{Prefix: &commonpb.IPPrefix{}, Nexthop: &routemplspb.NextHop{Label: 1048576}},
			message: "nexthop: label 1048576 must be in range 0..1048575",
		},
		{name: "nil rule", message: "prefix is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.rule.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_NextHop_Validate verifies that the 20-bit label boundary is inclusive
// and that a label above it is rejected.
func Test_NextHop_Validate(t *testing.T) {
	cases := []struct {
		name    string
		nexthop *routemplspb.NextHop
		message string
	}{
		{name: "zero label", nexthop: &routemplspb.NextHop{}},
		{name: "maximum label", nexthop: &routemplspb.NextHop{Label: 1048575}},
		{
			name:    "label above maximum",
			nexthop: &routemplspb.NextHop{Label: 1048576},
			message: "label 1048576 must be in range 0..1048575",
		},
		{name: "nil next hop"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.nexthop.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
