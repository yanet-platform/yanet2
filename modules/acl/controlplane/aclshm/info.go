//go:build linux && (amd64 || arm64)

package aclshm

import "github.com/yanet-platform/yanet2/controlplane/native/layout"

// Both families report projection sizes across the entire ruleset.
func setRuleCounts(config *layout.AclModuleConfig, set *ruleset) {
	config.FilterRuleCountL2 = set.L2.Count
	config.FilterRuleCountPlain = set.Plain.Count
	config.FilterRuleCountTcp = set.TCP.Count
	config.FilterRuleCountUdp = set.UDP.Count
	config.FilterRuleCountIcmp = set.ICMP.Count
}

// Info returns the compile time and the rule counts of the projections an
// ACL configuration was built with.
func Info(module *layout.CpModule) ConfigInfo {
	config := configOf(module)
	return ConfigInfo{
		CompilationTimeNs:      config.CompilationTimeNs,
		FilterRuleCountL2:      config.FilterRuleCountL2,
		FilterRuleCountIp4:     config.FilterRuleCountPlain,
		FilterRuleCountIp4Tcp:  config.FilterRuleCountTcp,
		FilterRuleCountIp4Udp:  config.FilterRuleCountUdp,
		FilterRuleCountIp4Icmp: config.FilterRuleCountIcmp,
		FilterRuleCountIp6:     config.FilterRuleCountPlain,
		FilterRuleCountIp6Tcp:  config.FilterRuleCountTcp,
		FilterRuleCountIp6Udp:  config.FilterRuleCountUdp,
		FilterRuleCountIp6Icmp: config.FilterRuleCountIcmp,
	}
}
