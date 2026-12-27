//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Test_Info_ReportsProjectionRuleCounts verifies that the info of a
// configuration reports the rules of each projection it was built over,
// counted over the whole ruleset, whatever the rules' families.
func Test_Info_ReportsProjectionRuleCounts(t *testing.T) {
	want := aclshm.ConfigInfo{
		FilterRuleCountL2:      1,
		FilterRuleCountIp4:     3,
		FilterRuleCountIp4Tcp:  3,
		FilterRuleCountIp4Udp:  2,
		FilterRuleCountIp4Icmp: 1,
		FilterRuleCountIp6:     3,
		FilterRuleCountIp6Tcp:  3,
		FilterRuleCountIp6Udp:  2,
		FilterRuleCountIp6Icmp: 1,
	}
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierFieldmark} {
		t.Run(string(classifier), func(t *testing.T) {
			config := newConfig(t, newOwner(), mixedRules(), "", "", aclshm.WithClassifier(classifier))
			info := aclshm.Info(&config.CpModule)
			require.NotZero(t, info.CompilationTimeNs)
			info.CompilationTimeNs = 0
			require.Equal(t, want, info)
		})
	}
}
