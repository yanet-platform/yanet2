//go:build linux && (amd64 || arm64)

package aclshm

import (
	"fmt"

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

// graphSelectors splits a rule into alternatives with the same priority.
// Only TCP and UDP can require a port match.
func (m *ruleset) graphSelectors(idx int, icmp uint8) (plain, restricted []classify.LineRange) {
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
		} else {
			out[idx] = values[group]
		}
	}
	return out
}

// BuildGraph builds the port and protocol lines and the decision graph
// of one family. Only its rules may split the port classes, since each
// source class multiplies the root and each destination class widens a page.
func (m *ruleset) BuildGraph(entity *layout.CpEntity, device, source, destination *classify.Stage, tables coreTables) error {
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

	devices := graphGroups(device)
	sources, destinations := graphGroups(source), graphGroups(destination)
	sourcePorts, destinationPorts := graphGroups(sourcePort), graphGroups(destinationPort)

	// Each alternative has its own protocol condition and keeps the
	// original rule index, including when both alternatives match.
	rules := make([]decision.Rule, 0, len(m.Rules))
	lines := make([]classify.LineRule, 0, len(m.Rules))
	for idx, member := range tables.Members {
		if !member {
			continue
		}
		candidate := decision.Rule{Index: uint32(idx)}
		candidate.Match[decision.Device] = devices[idx]
		candidate.Match[decision.Source] = sources[idx]
		candidate.Match[decision.Destination] = destinations[idx]

		plain, restricted := m.graphSelectors(idx, paths.ICMPProto)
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

	protocol, err := classify.CompileLine(lines, uint32(layout.AclGraphProtocolPoints))
	if err != nil {
		return err
	}
	if err := protocol.Commit(tables.IPProto, context, paths.Prefix+":ipproto"); err != nil {
		return err
	}
	for idx, classes := range graphGroups(protocol.Stage()) {
		rules[idx].Match[decision.Protocol] = classes
	}
	classes := decision.Classes{
		decision.Device:          device.MaxValue() + 1,
		decision.Protocol:        protocol.Stage().MaxValue() + 1,
		decision.SourcePort:      sourcePort.MaxValue() + 1,
		decision.DestinationPort: destinationPort.MaxValue() + 1,
		decision.Destination:     destination.MaxValue() + 1,
		decision.Source:          source.MaxValue() + 1,
	}
	graph, err := classes.Compile(rules)
	if err != nil {
		return fmt.Errorf("%s decision graph: %w: %w", paths.Prefix, ErrInvalidRule, err)
	}
	*tables.PlainCount = m.Plain.Count
	*paths.TCPCount = m.TCP.Count
	*paths.UDPCount = m.UDP.Count
	*paths.ICMPCount = m.ICMP.Count
	return storeGraph(entity, tables.Graph, paths.Prefix+":graph", classes, graph)
}
