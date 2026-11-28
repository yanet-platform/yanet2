//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Test_Info_ReportsProjectionRuleCounts verifies that the info of a
// configuration reports the rules of each projection it was built over,
// counted over the whole ruleset as the C build counts them, whatever the
// rules' families.
func Test_Info_ReportsProjectionRuleCounts(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "")

	info := aclshm.Info((*layout.CpModule)(unsafe.Pointer(config)))

	require.NotZero(t, info.CompilationTimeNs)
	info.CompilationTimeNs = 0
	require.Equal(t, aclshm.ConfigInfo{
		FilterRuleCountL2:      1,
		FilterRuleCountIp4:     5,
		FilterRuleCountIp4Tcp:  3,
		FilterRuleCountIp4Udp:  2,
		FilterRuleCountIp4Icmp: 1,
		FilterRuleCountIp6:     5,
		FilterRuleCountIp6Tcp:  3,
		FilterRuleCountIp6Udp:  2,
		FilterRuleCountIp6Icmp: 1,
	}, info)
}
