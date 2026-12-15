//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

func buildSource(value *layout.VirtualService, entity *layout.CpEntity, rules []SourceFilterRule) error {
	context := &entity.MemoryContext
	for _, family := range []bool{true, false} {
		members := make([]bool, len(rules))
		ports := make([]classify.PortRule, len(rules))
		for idx, rule := range rules {
			members[idx] = family && len(rule.Net4s) != 0 || !family && len(rule.Net6s) != 0
			ports[idx].Absent = !members[idx]
			for _, span := range rule.PortRanges {
				ports[idx].Ranges = append(ports[idx].Ranges, classify.PortRange(span))
			}
			if members[idx] && len(ports[idx].Ranges) == 0 {
				// The service ports a source filter rule leaves
				// absent are unrestricted: the wildcard is spelled
				// explicitly, since an empty range set matches
				// nothing.
				ports[idx].Ranges = []classify.PortRange{{From: 0, To: 65535}}
			}
		}
		var stage *classify.Stage
		var port *layout.ClassifyAttrPort
		var joint *layout.ValueTable
		var decoded *layout.Vline
		if family {
			networks := make([]classify.Net4Rule, len(rules))
			for idx, rule := range rules {
				networks[idx].Absent = !members[idx]
				for _, network := range rule.Net4s {
					networks[idx].Prefixes = append(networks[idx].Prefixes, network.Prefix())
				}
			}
			compiled, err := classify.CompileNet4(networks)
			if err != nil {
				return err
			}
			if err := compiled.Commit(&value.ClassifierIp4.SrcAttr, entity, "ip4:net4_src"); err != nil {
				return err
			}
			stage = compiled.Stage()
			port, joint, decoded = &value.ClassifierIp4.PortAttr, &value.ClassifierIp4.RootJoint, &value.ClassifierIp4.RuleMap
		} else {
			networks := make([]classify.Net6Rule, len(rules))
			for idx, rule := range rules {
				networks[idx].Absent = !members[idx]
				for _, network := range rule.Net6s {
					networks[idx].Networks = append(networks[idx].Networks, classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()})
				}
			}
			compiled, err := classify.CompileNet6(networks, &value.ClassifierIp6.SrcAttr, entity, "ip6:net6_src")
			if err != nil {
				return err
			}
			stage = compiled.Stage()
			port, joint, decoded = &value.ClassifierIp6.PortAttr, &value.ClassifierIp6.RootJoint, &value.ClassifierIp6.RuleMap
		}
		// A context name is part of its memory metric's path, so each family
		// keeps the names the C build gave it.
		familyName := "ip6"
		if family {
			familyName = "ip4"
		}
		compiled := classify.CompilePort(ports)
		if err := compiled.Commit(port, context, familyName+":port"); err != nil {
			return err
		}
		joined, err := stage.Join(compiled.Stage(), joint, entity, familyName+":root_joint")
		if err != nil {
			return err
		}
		if err := joined.Decode(members, decoded, context, familyName+":rules"); err != nil {
			return err
		}
	}
	return nil
}
