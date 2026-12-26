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

// GraphSelectors splits a rule into alternatives with the same priority.
// Only TCP and UDP can require a port match.
func (m *ruleset) GraphSelectors(idx int, icmp uint8) (plain, restricted []classify.LineRange) {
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

// buildDAG limits port classes to this family. Each source class
// multiplies the root and each destination class widens a page.
func (m *family) buildDAG(target *layout.AclGraphConfig) error {
	ports := make([]bool, len(m.Members))
	for idx, member := range m.Members {
		ports[idx] = member && m.Set.PortsRestricted.Members[idx]
	}
	sourcePort, destinationPort, err := m.buildPorts(ports)
	if err != nil {
		return err
	}

	var projection graphProjection
	graph, err := projection.Build(m, sourcePort, destinationPort)
	if err != nil {
		return err
	}
	return graph.Commit(target, m.Entity, m.Prefix+":graph")
}

// A graphProjection keeps one protocol condition per candidate. A rule can
// contribute two candidates with the same original index and priority.
type graphProjection struct {
	classes   decision.Classes
	rules     []decision.Rule
	protocols []classify.LineRule
}

// Build commits the protocol line and binds its classes to the candidates.
// The other five axes use the original rule index.
func (m *graphProjection) Build(
	inputs *family,
	sourcePort, destinationPort *classify.Stage,
) (decision.Graph, error) {
	m.collect(inputs, sourcePort, destinationPort)
	protocol, err := classify.CompileLine(m.protocols, uint32(layout.AclGraphProtocolPoints))
	if err != nil {
		return decision.Graph{}, err
	}
	if err := protocol.Commit(inputs.IPProto, &inputs.Entity.MemoryContext, inputs.Prefix+":ipproto"); err != nil {
		return decision.Graph{}, err
	}
	for idx, classes := range m.bindAxis(decision.Protocol, protocol.Stage()) {
		m.rules[idx].Match[decision.Protocol] = classes
	}
	graph, err := m.classes.Compile(m.rules)
	if err != nil {
		return decision.Graph{}, fmt.Errorf("%s decision graph: %w: %w", inputs.Prefix, ErrInvalidRule, err)
	}
	return graph, nil
}

// collect expands each rule into candidates with and without ports.
func (m *graphProjection) collect(inputs *family, sourcePort, destinationPort *classify.Stage) {
	devices := m.bindAxis(decision.Device, inputs.Device)
	sources := m.bindAxis(decision.Source, inputs.Source)
	destinations := m.bindAxis(decision.Destination, inputs.Destination)
	sourcePorts := m.bindAxis(decision.SourcePort, sourcePort)
	destinationPorts := m.bindAxis(decision.DestinationPort, destinationPort)

	m.rules = make([]decision.Rule, 0, len(inputs.Members))
	m.protocols = make([]classify.LineRule, 0, len(inputs.Members))
	for idx, member := range inputs.Members {
		if !member {
			continue
		}
		candidate := decision.Rule{Index: uint32(idx)}
		candidate.Match[decision.Device] = devices[idx]
		candidate.Match[decision.Source] = sources[idx]
		candidate.Match[decision.Destination] = destinations[idx]

		plain, restricted := inputs.Set.GraphSelectors(idx, inputs.ICMPProto)
		if len(plain) != 0 {
			m.add(candidate, plain)
		}
		if len(restricted) != 0 {
			candidate.Match[decision.SourcePort] = sourcePorts[idx]
			candidate.Match[decision.DestinationPort] = destinationPorts[idx]
			m.add(candidate, restricted)
		}
	}
}

func (m *graphProjection) add(candidate decision.Rule, selectors []classify.LineRange) {
	m.rules = append(m.rules, candidate)
	m.protocols = append(m.protocols, classify.LineRule{Ranges: selectors})
}

// bindAxis records the dimension and shares each group's classes across
// its rules. A nil list matches every class. An empty non-nil list matches none.
func (m *graphProjection) bindAxis(axis int, stage *classify.Stage) [][]uint32 {
	m.classes[axis] = stage.MaxValue() + 1
	values := make([][]uint32, stage.GroupCount())
	for group := range stage.GroupCount() {
		classes := stage.Group(group)
		switch uint32(len(classes)) {
		case m.classes[axis]:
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
