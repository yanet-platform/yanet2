package aclpb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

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
