//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

func buildDestination(target *layout.L3bModuleConfig, context *layout.MemoryContext, rules []DestinationFilterRule) error {
	if len(rules) == 0 {
		return nil
	}
	target.DestinationFilterRuleCount = uint32(len(rules))
	{
		classifier := &target.ClassifierIp4
		networks := make([]classify.Net4Rule, len(rules))
		ports := make([]classify.PortRule, len(rules))
		members := make([]bool, len(rules))
		for idx, rule := range rules {
			members[idx] = len(rule.Net4s) > 0 && len(rule.ProtoRanges) > 0
			networks[idx].Absent, ports[idx].Absent = !members[idx], !members[idx]
			for _, network := range rule.Net4s {
				networks[idx].Prefixes = append(networks[idx].Prefixes, network.Prefix())
			}
			for _, span := range rule.ProtoRanges {
				ports[idx].Ranges = append(ports[idx].Ranges, classify.PortRange{From: uint16(span.From), To: uint16(span.To)})
			}
		}
		network, err := classify.CompileNet4(networks)
		if err != nil {
			return err
		}
		if err := network.Commit(&classifier.DstAttr, context, "ip4:net4_dst"); err != nil {
			return err
		}
		port := classify.CompilePort(ports)
		if err := port.Commit(&classifier.ProtoAttr, context, "ip4:ipproto"); err != nil {
			return err
		}
		joint, err := network.Stage().Join(port.Stage(), &classifier.RootJoint, context, "ip4:root_joint")
		if err != nil {
			return err
		}
		if err := joint.Decode(members, &classifier.RuleMap, context, "ip4:rules"); err != nil {
			return err
		}
	}
	{
		classifier := &target.ClassifierIp6
		networks := make([]classify.Net6Rule, len(rules))
		ports := make([]classify.PortRule, len(rules))
		members := make([]bool, len(rules))
		for idx, rule := range rules {
			members[idx] = len(rule.Net6s) > 0 && len(rule.ProtoRanges) > 0
			networks[idx].Absent, ports[idx].Absent = !members[idx], !members[idx]
			for _, network := range rule.Net6s {
				networks[idx].Networks = append(networks[idx].Networks, classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()})
			}
			for _, span := range rule.ProtoRanges {
				ports[idx].Ranges = append(ports[idx].Ranges, classify.PortRange{From: uint16(span.From), To: uint16(span.To)})
			}
		}
		network, err := classify.CompileNet6(networks, &classifier.DstAttr, context, "ip6:net6_dst")
		if err != nil {
			return err
		}
		port := classify.CompilePort(ports)
		if err := port.Commit(&classifier.ProtoAttr, context, "ip6:ipproto"); err != nil {
			return err
		}
		joint, err := network.Stage().Join(port.Stage(), &classifier.RootJoint, context, "ip6:root_joint")
		if err != nil {
			return err
		}
		if err := joint.Decode(members, &classifier.RuleMap, context, "ip6:rules"); err != nil {
			return err
		}
	}
	return nil
}
