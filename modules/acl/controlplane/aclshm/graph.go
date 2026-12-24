//go:build linux && (amd64 || arm64)

package aclshm

import (
	"fmt"
	"math"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm/internal/decision"
)

// The line groups later fragments, TCP flags and ICMP types into
// separate byte ranges shared with the packet lookup.
const (
	fragmentBase = uint32(layout.AclGraphFragmentBase)
	tcpBase      = uint32(layout.AclGraphTcpBase)
	icmpBase     = uint32(layout.AclGraphIcmpBase)
)

func graphRange(base uint32, span classify.LineRange) classify.LineRange {
	return classify.LineRange{From: base + span.From, To: base + span.To}
}

func includesProtocol(span classify.LineRange, protocol uint8) bool {
	return span.From <= uint32(protocol) && uint32(protocol) <= span.To
}

// An L3 protocol match covers every TCP flag combination or ICMP type.
// Later fragments only carry the IP protocol number.
func plainProtocols(item *rule, icmp uint8) []classify.LineRange {
	ranges := make([]classify.LineRange, 0, len(item.IPProto))
	for _, span := range item.IPProto {
		if item.Fragment != classify.FragmentNone {
			ranges = append(ranges, graphRange(fragmentBase, span))
		}
		if item.Fragment == classify.FragmentFrag {
			continue
		}
		ranges = append(ranges, span)
		if includesProtocol(span, ipProtoTCP) {
			ranges = append(ranges, classify.LineRange{From: tcpBase, To: tcpBase + math.MaxUint8})
		}
		if includesProtocol(span, icmp) {
			ranges = append(ranges, classify.LineRange{From: icmpBase, To: icmpBase + math.MaxUint8})
		}
	}
	return ranges
}

// graphSelectors splits a rule into alternatives with the same priority.
// Only TCP and UDP can require a port match.
func (m *ruleset) graphSelectors(idx int, icmp uint8) (plain, restricted []classify.LineRange) {
	item := &m.Rules[idx]
	if m.Plain.Members[idx] {
		return plainProtocols(item, icmp), nil
	}
	if m.ICMP.Members[idx] {
		for _, span := range item.ICMPTypes(icmp) {
			plain = append(plain, graphRange(icmpBase, span))
		}
	}
	if m.TCP.Members[idx] {
		for _, span := range item.TCPFlags {
			restricted = append(restricted, graphRange(tcpBase, span))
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

// graphGroups shares a group's class list among all its rules. A nil
// list matches every class, an empty non-nil list matches none.
func graphGroups(stage *classify.Stage) [][]uint32 {
	values := make([][]uint32, stage.GroupCount())
	for group := range stage.GroupCount() {
		classes := stage.Group(group)
		switch uint32(len(classes)) {
		case stage.MaxValue() + 1:
			values[group] = nil
		case 0:
			values[group] = []uint32{}
		default:
			values[group] = classes
		}
	}
	groups := stage.RuleGroups()
	out := make([][]uint32, len(groups))
	for idx, group := range groups {
		if group == classify.InvalidGroup {
			out[idx] = []uint32{}
			continue
		}
		out[idx] = values[group]
	}
	return out
}

type graphStages [len(decision.Classes{})]*classify.Stage

// graphRules keeps protocol conditions and candidates in the same order.
// The alternatives of a rule share its priority, even when both match.
func (m *ruleset) graphRules(
	members []bool,
	icmp uint8,
	stages graphStages,
) ([]decision.Rule, []classify.LineRule) {
	devices := graphGroups(stages[decision.Device])
	sources := graphGroups(stages[decision.Source])
	destinations := graphGroups(stages[decision.Destination])
	sourcePorts := graphGroups(stages[decision.SourcePort])
	destinationPorts := graphGroups(stages[decision.DestinationPort])
	rules := make([]decision.Rule, 0, len(m.Rules))
	lines := make([]classify.LineRule, 0, len(m.Rules))
	for idx, member := range members {
		if !member {
			continue
		}
		candidate := decision.Rule{Index: uint32(idx)}
		candidate.Match[decision.Device] = devices[idx]
		candidate.Match[decision.Source] = sources[idx]
		candidate.Match[decision.Destination] = destinations[idx]

		plain, restricted := m.graphSelectors(idx, icmp)
		if len(plain) != 0 {
			lines = append(lines, classify.LineRule{Ranges: plain})
			rules = append(rules, candidate)
		}
		if len(restricted) != 0 {
			candidate.Match[decision.SourcePort] = sourcePorts[idx]
			candidate.Match[decision.DestinationPort] = destinationPorts[idx]
			lines = append(lines, classify.LineRule{Ranges: restricted})
			rules = append(rules, candidate)
		}
	}

	return rules, lines
}

// BuildGraph builds the port and protocol lines and the decision graph
// of one family.
//
// Only this family's rules may split the port classes. Each source class
// multiplies the root and each destination class widens a page.
func (m *ruleset) BuildGraph(
	entity *layout.CpEntity,
	device, source, destination *classify.Stage,
	tables coreTables,
) error {
	paths := tables.Paths
	ports := make([]bool, len(tables.Members))
	for idx, member := range tables.Members {
		ports[idx] = member && m.PortsRestricted.Members[idx]
	}
	context := &entity.MemoryContext
	sourcePort, destinationPort, err := buildPorts(context, m, ports, paths)
	if err != nil {
		return err
	}

	stages := graphStages{
		decision.Device:          device,
		decision.SourcePort:      sourcePort,
		decision.DestinationPort: destinationPort,
		decision.Destination:     destination,
		decision.Source:          source,
	}
	rules, lines := m.graphRules(tables.Members, paths.ICMPProto, stages)
	protocol, err := classify.CompileLine(lines, uint32(layout.AclGraphProtocolPoints))
	if err != nil {
		return err
	}
	if err := protocol.Commit(tables.IPProto, context, paths.Prefix+":ipproto"); err != nil {
		return err
	}
	stages[decision.Protocol] = protocol.Stage()
	for idx, classes := range graphGroups(stages[decision.Protocol]) {
		rules[idx].Match[decision.Protocol] = classes
	}

	var classes decision.Classes
	for axis, stage := range stages {
		classes[axis] = stage.MaxValue() + 1
	}
	graph, err := classes.Compile(rules)
	if err != nil {
		return fmt.Errorf("%s decision graph: %w: %w", paths.Prefix, ErrInvalidRule, err)
	}
	*tables.PlainCount = m.Plain.Count
	*paths.TCPCount = m.TCP.Count
	*paths.UDPCount = m.UDP.Count
	*paths.ICMPCount = m.ICMP.Count
	return storeGraph(
		entity,
		tables.Graph,
		paths.Prefix+":graph",
		classes,
		graph,
	)
}
