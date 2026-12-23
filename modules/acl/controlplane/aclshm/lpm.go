//go:build linux && (amd64 || arm64)

package aclshm

import (
	"errors"
	"fmt"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// The line groups later fragments, TCP flags and ICMP types into
// separate byte ranges shared with the packet lookup.
const (
	fragmentBase = uint32(layout.AclLpmFragmentBase)
	tcpBase      = uint32(layout.AclLpmTcpBase)
	icmpBase     = uint32(layout.AclLpmIcmpBase)
)

// An L3 protocol match covers every TCP flag combination or ICMP type.
func plainProtocols(item *rule, icmp uint8) []classify.LineRange {
	var ranges []classify.LineRange
	for _, span := range item.IPProto {
		if item.Fragment != classify.FragmentNone {
			ranges = append(ranges, classify.LineRange{From: fragmentBase + span.From, To: fragmentBase + span.To})
		}
		if item.Fragment == classify.FragmentFrag {
			continue
		}
		ranges = append(ranges, span)
		if span.From <= uint32(ipProtoTCP) && uint32(ipProtoTCP) <= span.To {
			ranges = append(ranges, classify.LineRange{From: tcpBase, To: tcpBase + 255})
		}
		if span.From <= uint32(icmp) && uint32(icmp) <= span.To {
			ranges = append(ranges, classify.LineRange{From: icmpBase, To: icmpBase + 255})
		}
	}
	return ranges
}

// LPMSelectors splits a rule into alternatives with the same priority.
// Only TCP and UDP can require a port match.
func (m *ruleset) LPMSelectors(idx int, icmp uint8) (plain, restricted []classify.LineRange) {
	item := &m.Rules[idx]
	if m.Plain.Members[idx] {
		return plainProtocols(item, icmp), nil
	}
	if m.ICMP.Members[idx] {
		for _, span := range item.ICMPTypes(icmp) {
			plain = append(plain, classify.LineRange{From: icmpBase + span.From, To: icmpBase + span.To})
		}
	}
	if m.TCP.Members[idx] {
		for _, span := range item.TCPFlags {
			restricted = append(restricted, classify.LineRange{From: tcpBase + span.From, To: tcpBase + span.To})
		}
	}
	if m.UDP.Members[idx] {
		restricted = append(restricted, classify.LineRange{From: uint32(ipProtoUDP), To: uint32(ipProtoUDP)})
	}
	if !m.PortsRestricted.Members[idx] {
		return append(plain, restricted...), nil
	}
	return plain, restricted
}

// Each alternative keeps its original rule priority. Only restricted
// TCP and UDP alternatives consult the two port classifiers.
type lpmAlternative struct {
	Rule  uint32
	Ports bool
}

func lpmAlternatives(set *ruleset, tables familyTables) ([]lpmAlternative, *classify.Line, error) {
	rules := make([]lpmAlternative, 0, len(set.Rules))
	lines := make([]classify.LineRule, 0, len(set.Rules))
	for idx, member := range tables.Members {
		if !member {
			continue
		}
		plain, restricted := set.LPMSelectors(idx, tables.Paths.ICMPProto)
		if len(plain) != 0 {
			lines = append(lines, classify.LineRule{Ranges: plain})
			rules = append(rules, lpmAlternative{Rule: uint32(idx)})
		}
		if len(restricted) != 0 {
			lines = append(lines, classify.LineRule{Ranges: restricted})
			rules = append(rules, lpmAlternative{Rule: uint32(idx), Ports: true})
		}
	}
	protocol, err := classify.CompileLine(lines, uint32(layout.AclLpmProtocolPoints))
	return rules, protocol, err
}

// lpmDimension shares each group's class list across its alternatives.
// The protocol classifier already has one entry for each alternative.
func lpmDimension(stage *classify.Stage, field int, rules []lpmAlternative) lpm.Dimension {
	count := stage.MaxValue() + 1
	sets := make([]lpm.ClassSet, stage.GroupCount())
	for group := range stage.GroupCount() {
		classes := stage.Group(group)
		if uint32(len(classes)) == count {
			sets[group].All = true
		} else {
			sets[group].Classes = classes
		}
	}
	groups := stage.RuleGroups()
	matches := make([]lpm.ClassSet, len(rules))
	for idx, rule := range rules {
		index := rule.Rule
		switch uint64(field) {
		case layout.AclLpmProtocol:
			index = uint32(idx)
		case layout.AclLpmSourcePort, layout.AclLpmDestinationPort:
			if !rule.Ports {
				matches[idx].All = true
				continue
			}
		}
		if group := groups[index]; group != classify.InvalidGroup {
			matches[idx] = sets[group]
		}
	}
	return lpm.Dimension{Count: count, Matches: matches}
}

// compileLPM packs the six classifier outputs in the order chosen for
// this family.
//
// The memory budget applies to one family at a time.
func compileLPM(rules []lpmAlternative, stages [layout.AclLpmFields]*classify.Stage) (*lpm.ClassTree, error) {
	const budget = 1 << 30
	var fields [layout.AclLpmFields]lpm.Dimension
	for idx, stage := range stages {
		fields[idx] = lpmDimension(stage, idx, rules)
	}
	values := make([]uint32, len(rules))
	for idx, rule := range rules {
		values[idx] = rule.Rule
	}
	tree, err := lpm.CompileClasses(fields[:], values, budget)
	if err != nil && !errors.Is(err, shmalloc.ErrNoMemory) {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRule, err)
	}
	return tree, err
}

// buildLPM builds the remaining leaves and publishes one class tree.
//
// Ports only split classes for rules of this family. Wildcard classes
// of the other family must not increase the key width.
func buildLPM(entity *layout.CpEntity, set *ruleset, device, source, destination *classify.Stage, tables familyTables) error {
	paths := tables.Paths
	members := make([]bool, len(tables.Members))
	for idx, member := range tables.Members {
		members[idx] = member && set.PortsRestricted.Members[idx]
	}
	context := &entity.MemoryContext
	sourcePort, destinationPort, err := buildPorts(context, set, members, paths)
	if err != nil {
		return err
	}
	rules, protocol, err := lpmAlternatives(set, tables)
	if err != nil {
		return err
	}
	if err := protocol.Commit(tables.IPProto, context, paths.Prefix+":ipproto"); err != nil {
		return err
	}
	tree, err := compileLPM(rules, [layout.AclLpmFields]*classify.Stage{
		layout.AclLpmDevice:          device,
		layout.AclLpmProtocol:        protocol.Stage(),
		layout.AclLpmSourcePort:      sourcePort,
		layout.AclLpmDestinationPort: destinationPort,
		layout.AclLpmSource:          source,
		layout.AclLpmDestination:     destination,
	})
	if err != nil {
		return fmt.Errorf("%s class tree: %w", paths.Prefix, err)
	}
	*tables.PlainCount = set.Plain.Count
	*paths.TCPCount = set.TCP.Count
	*paths.UDPCount = set.UDP.Count
	*paths.ICMPCount = set.ICMP.Count
	target := tables.LPM
	target.Layout.KeySize = tree.KeySize
	copy(target.Layout.Shifts[:], tree.Shifts)
	return tree.Build(&target.Tree, entity, paths.Prefix+":lpm")
}
