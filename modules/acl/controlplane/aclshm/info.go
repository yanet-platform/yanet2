//go:build linux && (amd64 || arm64)

package aclshm

import "github.com/yanet-platform/yanet2/controlplane/native/layout"

// Info returns the compile time and the rule counts of the projections an
// ACL configuration was built with, as acl_module_config_get_info does.
func Info(module *layout.CpModule) ConfigInfo {
	config := configOf(module)
	return ConfigInfo{
		CompilationTimeNs:      config.CompilationTimeNs,
		FilterRuleCountL2:      config.FilterRuleCountL2,
		FilterRuleCountIp4:     config.FilterRuleCountIp4,
		FilterRuleCountIp4Tcp:  config.FilterRuleCountIp4Tcp,
		FilterRuleCountIp4Udp:  config.FilterRuleCountIp4Udp,
		FilterRuleCountIp4Icmp: config.FilterRuleCountIp4Icmp,
		FilterRuleCountIp6:     config.FilterRuleCountIp6,
		FilterRuleCountIp6Tcp:  config.FilterRuleCountIp6Tcp,
		FilterRuleCountIp6Udp:  config.FilterRuleCountIp6Udp,
		FilterRuleCountIp6Icmp: config.FilterRuleCountIp6Icmp,
	}
}
