package cacl

//#include "modules/acl/api/controlplane.h"
//#include "lib/fwstate/types.h"
import "C"

import (
	"runtime"
	"unsafe"

	cfilter "github.com/yanet-platform/yanet2/bindings/go/filter"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// The action kinds carry the values of the C enum: a kind that differs
// indexes outside the array and fails the build.
func _() {
	var kinds [1]struct{}
	_ = kinds[aclshm.ActionAllow-C.ACL_RULE_ACTION_KIND_ALLOW]
	_ = kinds[aclshm.ActionDeny-C.ACL_RULE_ACTION_KIND_DENY]
	_ = kinds[aclshm.ActionCount-C.ACL_RULE_ACTION_KIND_COUNT]
	_ = kinds[aclshm.ActionCheckState-C.ACL_RULE_ACTION_KIND_CHECK_STATE]
	_ = kinds[aclshm.ActionCreateState-C.ACL_RULE_ACTION_KIND_CREATE_STATE]
	_ = kinds[aclshm.ActionLog-C.ACL_RULE_ACTION_KIND_LOG]
}

const (
	FragmentNone = C.FILTER_IP_FRAG_NONE
	FragmentFrag = C.FILTER_IP_FRAG_FRAG
	FragmentAny  = C.FILTER_IP_FRAG_ANY
)

// GetInfo returns compiled configuration metadata for this ACL module.
func (m *ModuleConfig) GetInfo() *aclshm.ConfigInfo {
	var cInfo C.struct_acl_config_info
	C.acl_module_config_get_info(m.asRawPtr(), &cInfo)
	return &aclshm.ConfigInfo{
		CompilationTimeNs:      uint64(cInfo.compilation_time_ns),
		FilterRuleCountL2:      uint64(cInfo.filter_rule_count_l2),
		FilterRuleCountIp4:     uint64(cInfo.filter_rule_count_ip4),
		FilterRuleCountIp4Tcp:  uint64(cInfo.filter_rule_count_ip4_tcp),
		FilterRuleCountIp4Udp:  uint64(cInfo.filter_rule_count_ip4_udp),
		FilterRuleCountIp4Icmp: uint64(cInfo.filter_rule_count_ip4_icmp),
		FilterRuleCountIp6:     uint64(cInfo.filter_rule_count_ip6),
		FilterRuleCountIp6Tcp:  uint64(cInfo.filter_rule_count_ip6_tcp),
		FilterRuleCountIp6Udp:  uint64(cInfo.filter_rule_count_ip6_udp),
		FilterRuleCountIp6Icmp: uint64(cInfo.filter_rule_count_ip6_icmp),
	}
}

// cBuildLineRanges writes the derived line intervals into the C rule
// view: the pinned slice stays alive through the compile call.
func cBuildLineRanges(
	dst *C.struct_classify_line_ranges,
	intervals []aclshm.LineRange,
	pinner *runtime.Pinner,
) {
	if len(intervals) == 0 {
		return
	}

	cIntervals := make([]C.struct_classify_line_range, len(intervals))
	for idx, interval := range intervals {
		cIntervals[idx].from = C.uint32_t(interval.From)
		cIntervals[idx].to = C.uint32_t(interval.To)
	}

	pinner.Pin(&cIntervals[0])
	dst.items = &cIntervals[0]
	dst.count = C.uint32_t(len(cIntervals))
}

// toLineRanges widens the authored 16 bit encoded plain ranges into
// the derived line interval view.
func toLineRanges(ranges filter.ProtoRanges) []aclshm.LineRange {
	if len(ranges) == 0 {
		return nil
	}
	intervals := make([]aclshm.LineRange, len(ranges))
	for idx, r := range ranges {
		intervals[idx] = aclshm.LineRange{
			From: uint32(r.From), To: uint32(r.To),
		}
	}
	return intervals
}

// cBuildActions writes packet actions into the C rule representation.
func cBuildActions(dst *C.struct_acl_rule, actions []aclshm.ACLAction, pinner *runtime.Pinner) {
	if len(actions) == 0 {
		return
	}

	cActions := make([]C.struct_acl_action, len(actions))

	for idx, a := range actions {
		cActions[idx].kind = C.enum_acl_rule_action_kind(a.Kind)
	}

	pinner.Pin(&cActions[0])
	dst.actions = &cActions[0]
	dst.action_count = C.uint64_t(len(cActions))
}

func cBuildRule(m *aclshm.ACLRule, pinner *runtime.Pinner) C.struct_acl_rule {
	cRule := C.struct_acl_rule{}

	cBuildActions(&cRule, m.Actions, pinner)

	counter := unsafe.Slice((*byte)(unsafe.Pointer(&cRule.counter[0])), C.COUNTER_NAME_LEN)
	copy(counter, m.Counter)

	cfilter.CBuildDevices(&cRule.devices, m.Devices, pinner)
	cfilter.CBuildNet4s(&cRule.src_net4s, m.Src4s, pinner)
	cfilter.CBuildNet4s(&cRule.dst_net4s, m.Dst4s, pinner)
	cfilter.CBuildNet6s(&cRule.src_net6s, m.Src6s, pinner)
	cfilter.CBuildNet6s(&cRule.dst_net6s, m.Dst6s, pinner)
	split := aclshm.SplitProtoRanges(m.ProtoRanges)
	cBuildLineRanges(&cRule.ipproto_ranges, split.IpProto, pinner)
	cBuildLineRanges(&cRule.tcp_flags_ranges, split.TCPFlags, pinner)
	cBuildLineRanges(&cRule.icmp_type_ranges, split.ICMPTypes, pinner)
	cBuildLineRanges(
		&cRule.plain_ipproto_ranges, toLineRanges(split.Plain), pinner,
	)

	flags := aclshm.RulePathMembership(
		m.ProtoRanges, m.SrcPortRanges, m.DstPortRanges, m.Fragment,
	)
	cRule.path_plain = C.bool(flags.Plain)
	cRule.path_tcp = C.bool(flags.TCP)
	cRule.path_udp = C.bool(flags.UDP)
	cRule.path_icmp = C.bool(flags.ICMP)
	cfilter.CBuildPortRanges(&cRule.src_port_ranges, m.SrcPortRanges, pinner)
	cfilter.CBuildPortRanges(&cRule.dst_port_ranges, m.DstPortRanges, pinner)

	switch m.Fragment {
	case filter.FragmentNone:
		cRule.fragment = FragmentNone
	case filter.FragmentFrag:
		cRule.fragment = FragmentFrag
	case filter.FragmentAny:
		cRule.fragment = FragmentAny
	}

	return cRule
}
