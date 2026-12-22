package aclshm_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Test_ACLRule_ValidateKind verifies that a missing condition stays empty
// and conditions outside the declared layer are rejected.
func Test_ACLRule_ValidateKind(t *testing.T) {
	src := []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")}
	for _, tc := range []struct {
		name    string
		rule    aclshm.ACLRule
		invalid bool
	}{
		{"kind is required", aclshm.ACLRule{}, true},
		{"unknown kind", aclshm.ACLRule{Kind: 99}, true},
		{"L2 without devices", aclshm.ACLRule{Kind: aclshm.RuleKindL2}, false},
		{"network on L2", aclshm.ACLRule{Kind: aclshm.RuleKindL2, Src4s: src}, true},
		{"one side on L3", aclshm.ACLRule{Kind: aclshm.RuleKindL3, Src4s: src}, false},
		{"protocol on L3", aclshm.ACLRule{Kind: aclshm.RuleKindL3, ProtoRanges: filter.ProtoRanges{{To: 255}}, Fragment: filter.FragmentFrag}, false},
		{"fragment on L4", aclshm.ACLRule{Kind: aclshm.RuleKindL4, Fragment: filter.FragmentFrag}, true},
		{"invalid protocol on L3", aclshm.ACLRule{Kind: aclshm.RuleKindL3, ProtoRanges: filter.ProtoRanges{{From: 0, To: 65535}}}, true},
		{"empty L4", aclshm.ACLRule{Kind: aclshm.RuleKindL4}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := tc.rule
			if tc.invalid {
				require.Error(t, rule.ValidateKind())
			} else {
				require.NoError(t, rule.ValidateKind())
			}
			require.Equal(t, tc.rule, rule)
		})
	}
}
