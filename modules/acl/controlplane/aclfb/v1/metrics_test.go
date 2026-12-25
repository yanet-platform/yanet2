package aclfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/tests/acltest"
)

// Test_GetMetricsRulesRequest_Validate verifies that each selector rejects
// values that cannot fit in its fixed counter-tag value field.
func Test_GetMetricsRulesRequest_Validate(t *testing.T) {
	require.NoError(t, (*aclfb.GetMetricsRulesRequest)(nil).Validate())
	overlong := strings.Repeat("a", ynpb.MaxCounterTagValueLen)
	cases := []struct {
		name    string
		request acltest.RuleSelector
		message string
	}{
		{name: "invalid UTF-8", request: acltest.RuleSelector{Chain: "\xff"}, message: "chain must be valid UTF-8"},
		{name: "empty request", request: acltest.RuleSelector{}},
		{
			name:    "config contains NUL",
			request: acltest.RuleSelector{Config: "acl\x00"},
			message: "config must not contain NUL",
		},
		{
			name:    "device contains NUL",
			request: acltest.RuleSelector{Device: "port\x00"},
			message: "device must not contain NUL",
		},
		{
			name:    "pipeline contains NUL",
			request: acltest.RuleSelector{Pipeline: "pipe\x00"},
			message: "pipeline must not contain NUL",
		},
		{
			name:    "function contains NUL",
			request: acltest.RuleSelector{Function: "function\x00"},
			message: "function must not contain NUL",
		},
		{
			name:    "chain contains NUL",
			request: acltest.RuleSelector{Chain: "chain\x00"},
			message: "chain must not contain NUL",
		},
		{
			name:    "config reaches byte limit",
			request: acltest.RuleSelector{Config: overlong},
			message: "config must be shorter than 80 bytes",
		},
		{
			name:    "device reaches byte limit",
			request: acltest.RuleSelector{Device: overlong},
			message: "device must be shorter than 80 bytes",
		},
		{
			name:    "pipeline reaches byte limit",
			request: acltest.RuleSelector{Pipeline: overlong},
			message: "pipeline must be shorter than 80 bytes",
		},
		{
			name:    "function reaches byte limit",
			request: acltest.RuleSelector{Function: overlong},
			message: "function must be shorter than 80 bytes",
		},
		{
			name:    "chain reaches byte limit",
			request: acltest.RuleSelector{Chain: overlong},
			message: "chain must be shorter than 80 bytes",
		},
		{
			name: "literal asterisks",
			request: acltest.RuleSelector{
				Config:   "*",
				Device:   "*",
				Pipeline: "*",
				Function: "*",
				Chain:    "*",
			},
		},
		{
			name: "selectors at accepted byte boundary",
			request: acltest.RuleSelector{
				Config: strings.Repeat(
					"a",
					ynpb.MaxCounterTagValueLen-1,
				),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Request().Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
