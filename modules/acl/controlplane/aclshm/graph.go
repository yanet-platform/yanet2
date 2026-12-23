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
		types := item.ICMPv4Types
		if icmp == ipProtoICMPv6 {
			types = item.ICMPv6Types
		}
		for _, span := range types {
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

type graphPlan struct {
	Graph           decision.Graph
	Classes         decision.Classes
	Protocol        *classify.Line
	SourcePort      *classify.Port
	DestinationPort *classify.Port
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

func (m *ruleset) planGraph(members []bool, device, source, destination *classify.Stage, icmp uint8) (*graphPlan, error) {
	ports := m.PortsRestricted.Members
	sourcePort := classify.CompilePort(m.Ports(ports, func(item *rule) []classify.PortRange { return item.SrcPorts }))
	destinationPort := classify.CompilePort(m.Ports(ports, func(item *rule) []classify.PortRange { return item.DstPorts }))

	devices := graphGroups(device)
	sources, destinations := graphGroups(source), graphGroups(destination)
	sourcePorts, destinationPorts := graphGroups(sourcePort.Stage()), graphGroups(destinationPort.Stage())

	// Each alternative has its own protocol condition and keeps the
	// original rule index, including when both alternatives match.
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

	protocol, err := classify.CompileLine(lines, uint32(layout.AclGraphProtocolPoints))
	if err != nil {
		return nil, err
	}
	for idx, classes := range graphGroups(protocol.Stage()) {
		rules[idx].Match[decision.Protocol] = classes
	}
	classes := decision.Classes{
		decision.Device:          device.MaxValue() + 1,
		decision.Protocol:        protocol.Stage().MaxValue() + 1,
		decision.SourcePort:      sourcePort.Stage().MaxValue() + 1,
		decision.DestinationPort: destinationPort.Stage().MaxValue() + 1,
		decision.Destination:     destination.MaxValue() + 1,
		decision.Source:          source.MaxValue() + 1,
	}
	graph, err := classes.Compile(rules)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRule, err)
	}
	return &graphPlan{
		Graph: graph, Classes: classes, Protocol: protocol,
		SourcePort: sourcePort, DestinationPort: destinationPort,
	}, nil
}
