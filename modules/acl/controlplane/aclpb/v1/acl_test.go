package aclpb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"

	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
)

// Test_ShowConfigRequest_Validate verifies that an empty configuration name
// is rejected with the request's field-level error.
func Test_ShowConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *aclpb.ShowConfigRequest
		message string
	}{
		{name: "empty name", request: &aclpb.ShowConfigRequest{}, message: "name is required"},
		{name: "named request", request: &aclpb.ShowConfigRequest{Name: "acl0"}},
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

// Test_UpdateConfigRequest_Validate verifies that update-only request rules
// report their own field-level errors.
func Test_UpdateConfigRequest_Validate(t *testing.T) {
	excessActions := make([]*aclpb.Action, 9)
	for idx := range excessActions {
		excessActions[idx] = &aclpb.Action{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}
	}

	cases := []struct {
		name    string
		request *aclpb.UpdateConfigRequest
		message string
	}{
		{name: "empty name", request: &aclpb.UpdateConfigRequest{}, message: "name is required"},
		{
			name:    "nil request",
			request: nil,
			message: "name is required",
		},
		{
			name: "nil rules",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
			},
			message: "rules must contain at least one rule",
		},
		{
			name: "empty rules",
			request: &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{},
			},
			message: "rules must contain at least one rule",
		},
		{
			name: "v4 map name contains NUL",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind: aclpb.RuleKind_RULE_KIND_L3, Sources4: []*commonpb.IPv4Network{{}},
					Destinations4: []*commonpb.IPv4Network{{}},
				}},
				FwtableNameV4: "map\x00name",
			},
			message: "fwtable_name_v4 must not contain NUL",
		},
		{
			name: "v4 map name reaches byte limit",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind: aclpb.RuleKind_RULE_KIND_L3, Sources4: []*commonpb.IPv4Network{{}},
					Destinations4: []*commonpb.IPv4Network{{}},
				}},
				FwtableNameV4: strings.Repeat("a", fwstatemappb.MaxMapNameLen),
			},
			message: "fwtable_name_v4 must be shorter than 80 bytes",
		},
		{
			name: "v6 map name contains NUL",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind: aclpb.RuleKind_RULE_KIND_L3, Sources4: []*commonpb.IPv4Network{{}},
					Destinations4: []*commonpb.IPv4Network{{}},
				}},
				FwtableNameV6: "map\x00name",
			},
			message: "fwtable_name_v6 must not contain NUL",
		},
		{
			name: "v6 map name reaches byte limit",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind: aclpb.RuleKind_RULE_KIND_L3, Sources4: []*commonpb.IPv4Network{{}},
					Destinations4: []*commonpb.IPv4Network{{}},
				}},
				FwtableNameV6: strings.Repeat("a", fwstatemappb.MaxMapNameLen),
			},
			message: "fwtable_name_v6 must be shorter than 80 bytes",
		},
		{
			name: "empty device name alongside wildcard",
			request: &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Devices: []*filterpb.Device{{Name: "*"}, {Name: ""}}}},
			},
			message: "rules[0]: devices[1]: name must not be empty, use * for all devices",
		},
		{
			name: "device name contains NUL at repeated indices",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{
					{Kind: aclpb.RuleKind_RULE_KIND_L2},
					{
						Devices: []*filterpb.Device{
							{Name: "eth0"},
							{Name: "eth0\x00suffix"},
						},
					},
				},
			},
			message: "rules[1]: devices[1]: name must not contain NUL",
		},
		{
			name: "counter contains NUL at repeated index",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{
					{Kind: aclpb.RuleKind_RULE_KIND_L2},
					{Counter: "allow\x00suffix"},
				},
			},
			message: "rules[1]: counter must not contain NUL",
		},
		{
			name: "counter reaches byte limit at repeated index",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{
					{Kind: aclpb.RuleKind_RULE_KIND_L2},
					{Counter: strings.Repeat("c", commonpb.MaxCounterNameLen)},
				},
			},
			message: "rules[1]: counter must be shorter than 128 bytes",
		},
		{
			name: "nine valid actions exceed storage at repeated index",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{
					{Kind: aclpb.RuleKind_RULE_KIND_L2},
					{Actions: excessActions},
				},
			},
			message: "rules[1]: actions must contain at most 8 actions",
		},
		{
			name: "unknown action kind",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Actions: []*aclpb.Action{{Kind: aclpb.ActionKind(3)}},
				}},
			},
			message: "rules[0]: actions[0]: kind unknown value 3",
		},
		{
			name: "L2 rule without networks accepted",
			request: &aclpb.UpdateConfigRequest{
				Name:  "acl0",
				Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2}},
			},
		},
		{
			name: "L3 accepts a complete IPv4 pair",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind: aclpb.RuleKind_RULE_KIND_L3, Sources4: []*commonpb.IPv4Network{{}},
					Destinations4: []*commonpb.IPv4Network{{}},
				}},
			},
		},
		{
			name: "valid request at map name boundary",
			request: &aclpb.UpdateConfigRequest{
				Name: "acl0",
				Rules: []*aclpb.Rule{{
					Kind: aclpb.RuleKind_RULE_KIND_L3, Sources4: []*commonpb.IPv4Network{{}},
					Destinations4: []*commonpb.IPv4Network{{}},
				}},
				FwtableNameV4: strings.Repeat("a", fwstatemappb.MaxMapNameLen-1),
				FwtableNameV6: strings.Repeat("b", fwstatemappb.MaxMapNameLen-1),
			},
		},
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

// Test_UpdateConfigRequest_DecodeLegacyWireForm pins the wire contract of the
// reserved sync slots: an update an old client still fills carries the removed
// sync_config in field 5; the decoder must skip the slot and the request must
// stay valid, so the cutover never strands an old client on a decode error.
func Test_UpdateConfigRequest_DecodeLegacyWireForm(t *testing.T) {
	base := &aclpb.UpdateConfigRequest{
		Name:  "acl0",
		Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2}},
	}
	wire, err := proto.Marshal(base)
	require.NoError(t, err)

	// Field 5, wire type 2 (tag 0x2a), wrapping an embedded message with
	// field 2 set to 1000: the shape of the removed SyncConfig - a source
	// address with a multicast port - an old client still sends.
	wire = append(wire, 0x2a, 0x03, 0x10, 0xe8, 0x07)

	var request aclpb.UpdateConfigRequest
	require.NoError(t, proto.Unmarshal(wire, &request))
	require.NoError(t, request.Validate())
	require.Equal(t, "acl0", request.GetName())
}

// Test_DeleteConfigRequest_Validate verifies that an empty configuration name
// is rejected with the request's field-level error.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *aclpb.DeleteConfigRequest
		message string
	}{
		{name: "empty name", request: &aclpb.DeleteConfigRequest{}, message: "name is required"},
		{name: "named request", request: &aclpb.DeleteConfigRequest{Name: "acl0"}},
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

// Test_GetRulesCountersRequest_Validate verifies that an empty name selects
// every config while a set name obeys the module config name rules.
func Test_GetRulesCountersRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *aclpb.GetRulesCountersRequest
		message string
	}{
		{name: "every config", request: &aclpb.GetRulesCountersRequest{}},
		{name: "named config", request: &aclpb.GetRulesCountersRequest{Name: "acl0"}},
		{
			name:    "name with NUL",
			request: &aclpb.GetRulesCountersRequest{Name: "acl0\x00acl1"},
			message: "name must not contain NUL",
		},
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

// Test_GetMetricsRulesRequest_Validate verifies that each selector rejects
// values that cannot fit in its fixed counter-tag value field.
func Test_GetMetricsRulesRequest_Validate(t *testing.T) {
	overlong := strings.Repeat("a", ynpb.MaxCounterTagValueLen)
	cases := []struct {
		name    string
		request *aclpb.GetMetricsRulesRequest
		message string
	}{
		{name: "nil request", request: nil},
		{name: "empty request", request: &aclpb.GetMetricsRulesRequest{}},
		{
			name:    "config contains NUL",
			request: &aclpb.GetMetricsRulesRequest{Config: "acl\x00"},
			message: "config must not contain NUL",
		},
		{
			name:    "device contains NUL",
			request: &aclpb.GetMetricsRulesRequest{Device: "port\x00"},
			message: "device must not contain NUL",
		},
		{
			name:    "pipeline contains NUL",
			request: &aclpb.GetMetricsRulesRequest{Pipeline: "pipe\x00"},
			message: "pipeline must not contain NUL",
		},
		{
			name:    "function contains NUL",
			request: &aclpb.GetMetricsRulesRequest{Function: "function\x00"},
			message: "function must not contain NUL",
		},
		{
			name:    "chain contains NUL",
			request: &aclpb.GetMetricsRulesRequest{Chain: "chain\x00"},
			message: "chain must not contain NUL",
		},
		{
			name:    "config reaches byte limit",
			request: &aclpb.GetMetricsRulesRequest{Config: overlong},
			message: "config must be shorter than 80 bytes",
		},
		{
			name:    "device reaches byte limit",
			request: &aclpb.GetMetricsRulesRequest{Device: overlong},
			message: "device must be shorter than 80 bytes",
		},
		{
			name:    "pipeline reaches byte limit",
			request: &aclpb.GetMetricsRulesRequest{Pipeline: overlong},
			message: "pipeline must be shorter than 80 bytes",
		},
		{
			name:    "function reaches byte limit",
			request: &aclpb.GetMetricsRulesRequest{Function: overlong},
			message: "function must be shorter than 80 bytes",
		},
		{
			name:    "chain reaches byte limit",
			request: &aclpb.GetMetricsRulesRequest{Chain: overlong},
			message: "chain must be shorter than 80 bytes",
		},
		{
			name: "wildcard selectors",
			request: &aclpb.GetMetricsRulesRequest{
				Config:   "*",
				Device:   "*",
				Pipeline: "*",
				Function: "*",
				Chain:    "*",
			},
		},
		{
			name: "selectors at accepted byte boundary",
			request: &aclpb.GetMetricsRulesRequest{
				Config: strings.Repeat(
					"a",
					ynpb.MaxCounterTagValueLen-1,
				),
			},
		},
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
