//go:build linux && (amd64 || arm64)

package aclshm

import (
	"math"
	"net/netip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// A ruleset preserves the original rule order across all projections.
type ruleset struct {
	Rules []rule
	// Only declared L2 rules bypass network matching. IP projections
	// require both address sets of the same family.
	L2, Has4, Has6 projection
	// Plain, TCP, UDP and ICMP hold the rules of each path.
	Plain, TCP, UDP, ICMP projection
	// TCP and UDP rules restricting either port share the port lines.
	// The vacuous projections contain the remaining rules on each path.
	PortsRestricted, TCPVacuous, UDPVacuous projection
}

// A projection records which rules participate in one path.
type projection struct {
	Members []bool
	Count   uint64
}

// Set records whether a rule belongs to the projection.
func (m *projection) Set(idx int, member bool) {
	m.Members[idx] = member
	if member {
		m.Count++
	}
}

// rule is one rule as the classifier attributes read it.
type rule struct {
	Devices            []uint32
	Src4, Dst4         []netip.Prefix
	Src6, Dst6         []classify.Net6Network
	IPProto            []classify.LineRange
	PlainIPProto       []classify.LineRange
	TCPFlags           []classify.LineRange
	ICMPv4Types        []classify.LineRange
	ICMPv6Types        []classify.LineRange
	SrcPorts, DstPorts []classify.PortRange
	Fragment           classify.Fragment
}

// takeValues gives one rule a disjoint part of a ruleset's storage.
func takeValues[T any](storage *[]T, count int) []T {
	values := (*storage)[:count:count]
	*storage = (*storage)[count:]
	return values
}

// newRuleset normalizes rule attributes once for both address families.
func newRuleset(rules []ACLRule, devices [][]uint32) *ruleset {
	set := &ruleset{Rules: make([]rule, len(rules))}
	for _, item := range []*projection{
		&set.L2, &set.Has4, &set.Has6, &set.Plain, &set.TCP, &set.UDP, &set.ICMP,
		&set.PortsRestricted, &set.TCPVacuous, &set.UDPVacuous,
	} {
		item.Members = make([]bool, len(rules))
	}
	var prefixes, networks, ports int
	for idx := range rules {
		source := &rules[idx]
		prefixes += len(source.Src4s) + len(source.Dst4s)
		networks += len(source.Src6s) + len(source.Dst6s)
		ports += len(source.SrcPortRanges) + len(source.DstPortRanges)
	}
	ip4 := make([]netip.Prefix, prefixes)
	ip6 := make([]classify.Net6Network, networks)
	ranges := make([]classify.PortRange, ports)
	var lines []classify.LineRange
	for idx := range rules {
		source := &rules[idx]
		converted := &set.Rules[idx]
		converted.Devices = devices[idx]
		converted.Src4 = takeValues(&ip4, len(source.Src4s))
		for pos, network := range source.Src4s {
			converted.Src4[pos] = network.Prefix()
		}
		converted.Dst4 = takeValues(&ip4, len(source.Dst4s))
		for pos, network := range source.Dst4s {
			converted.Dst4[pos] = network.Prefix()
		}
		converted.Src6 = takeValues(&ip6, len(source.Src6s))
		for pos, network := range source.Src6s {
			converted.Src6[pos] = classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()}
		}
		converted.Dst6 = takeValues(&ip6, len(source.Dst6s))
		for pos, network := range source.Dst6s {
			converted.Dst6[pos] = classify.Net6Network{Addr: network.Network().Addr().As16(), Mask: network.Network().Mask().As16()}
		}
		converted.SrcPorts = portRanges(&ranges, source.SrcPortRanges)
		converted.DstPorts = portRanges(&ranges, source.DstPortRanges)
		converted.Fragment = fragment(source.Fragment)
		restricted := !portSideAny(converted.SrcPorts) || !portSideAny(converted.DstPorts)

		flags := converted.SetTransport(source, &lines)
		set.L2.Set(idx, source.Kind == RuleKindL2)
		set.Has4.Set(idx, len(converted.Src4) > 0 && len(converted.Dst4) > 0)
		set.Has6.Set(idx, len(converted.Src6) > 0 && len(converted.Dst6) > 0)
		set.Plain.Set(idx, flags.Plain)
		set.TCP.Set(idx, flags.TCP)
		set.UDP.Set(idx, flags.UDP)
		set.ICMP.Set(idx, flags.ICMP)
		set.PortsRestricted.Set(idx, (flags.TCP || flags.UDP) && restricted)
		set.TCPVacuous.Set(idx, flags.TCP && !restricted)
		set.UDPVacuous.Set(idx, flags.UDP && !restricted)
	}
	return set
}

// L3 uses the plain classifier even for TCP and UDP. L4 always goes
// through the header-specific paths, including when both ports are wildcards.
func (m *rule) SetTransport(source *ACLRule, lines *[]classify.LineRange) pathFlags {
	switch source.Kind {
	case RuleKindL3:
		for _, span := range source.ProtoRanges {
			m.IPProto = append(m.IPProto, classify.LineRange{From: uint32(span.From), To: uint32(span.To)})
		}
		m.PlainIPProto = wholeByteSpans(m.IPProto)
		return pathFlags{Plain: len(m.IPProto) != 0}
	case RuleKindL4:
		// Four protocols and three byte sets with alternating bits are
		// the most ranges one rule can produce. Keep earlier rules in
		// their blocks instead of copying them on each growth.
		const maxRanges = 4 + 3*len(byteSet{})/2
		const rangesPerBlock = 1024
		if cap(*lines)-len(*lines) < maxRanges {
			*lines = make([]classify.LineRange, 0, rangesPerBlock)
		}
		set := collectTransports(source.Transports)
		m.IPProto = set.Protocols(lines)
		m.TCPFlags = set.TCPFlags.Ranges(lines)
		m.ICMPv4Types = set.ICMPv4Types.Ranges(lines)
		m.ICMPv6Types = set.ICMPv6Types.Ranges(lines)
		ports := len(m.SrcPorts) != 0 && len(m.DstPorts) != 0
		return pathFlags{
			TCP:  ports && len(m.TCPFlags) != 0,
			UDP:  ports && set.UDP,
			ICMP: len(m.ICMPv4Types)+len(m.ICMPv6Types) != 0,
		}
	default:
		return pathFlags{}
	}
}

// wholeByteSpans accepts every transport byte for each plain IP protocol.
func wholeByteSpans(spans []classify.LineRange) []classify.LineRange {
	out := make([]classify.LineRange, len(spans))
	for idx, span := range spans {
		out[idx] = classify.LineRange{
			From: span.From << 8,
			To:   span.To<<8 | math.MaxUint8,
		}
	}
	return out
}

// portRanges returns port ranges as the port compile takes them.
func portRanges(storage *[]classify.PortRange, ranges filter.PortRanges) []classify.PortRange {
	out := takeValues(storage, len(ranges))
	for idx, span := range ranges {
		out[idx] = classify.PortRange(span)
	}
	return out
}

// fragment returns the fragment constraint the fragment compile takes; a
// value outside the known ones matches any packet.
func fragment(value filter.Fragment) classify.Fragment {
	switch value {
	case filter.FragmentNone:
		return classify.FragmentNone
	case filter.FragmentFrag:
		return classify.FragmentFrag
	default:
		return classify.FragmentAny
	}
}

// portSideAny reports whether a port side is vacuous: a first range
// spanning the whole domain, as the port compile judges it. An empty
// side matches nothing, so it always counts as restricted.
func portSideAny(ranges []classify.PortRange) bool {
	return len(ranges) > 0 && ranges[0].To-ranges[0].From == math.MaxUint16
}

// Devices returns the device attribute rules of a projection.
func (m *ruleset) Devices(members []bool) []classify.DeviceRule {
	out := make([]classify.DeviceRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.DeviceRule{IDs: m.Rules[idx].Devices, Absent: !members[idx]}
	}
	return out
}

// Net4s returns one side's IPv4 network rules of a projection.
func (m *ruleset) Net4s(members []bool, side func(*rule) []netip.Prefix) []classify.Net4Rule {
	out := make([]classify.Net4Rule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.Net4Rule{Prefixes: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// Net6s returns one side's IPv6 network rules of a projection.
func (m *ruleset) Net6s(members []bool, side func(*rule) []classify.Net6Network) []classify.Net6Rule {
	out := make([]classify.Net6Rule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.Net6Rule{Networks: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// Lines returns the line attribute rules of a projection.
func (m *ruleset) Lines(members []bool, side func(*rule) []classify.LineRange) []classify.LineRule {
	out := make([]classify.LineRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.LineRule{Ranges: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// ICMPTypes selects the type ranges for the packet's address family.
func (m *rule) ICMPTypes(protocol uint8) []classify.LineRange {
	switch protocol {
	case ipProtoICMPv4:
		return m.ICMPv4Types
	case ipProtoICMPv6:
		return m.ICMPv6Types
	}
	return nil
}

// ICMPLines returns the rules for one ICMP protocol. It marks rules without
// a type range as absent because the family has no applicable type condition.
func (m *ruleset) ICMPLines(protocol uint8) []classify.LineRule {
	lines := make([]classify.LineRule, len(m.Rules))
	for idx := range m.Rules {
		types := m.Rules[idx].ICMPTypes(protocol)
		lines[idx] = classify.LineRule{Ranges: types, Absent: len(types) == 0}
	}
	return lines
}

// Ports returns one side's port rules of a projection.
func (m *ruleset) Ports(members []bool, side func(*rule) []classify.PortRange) []classify.PortRule {
	out := make([]classify.PortRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.PortRule{Ranges: side(&m.Rules[idx]), Absent: !members[idx]}
	}
	return out
}

// Fragments returns the fragment attribute rules of a projection.
func (m *ruleset) Fragments(members []bool) []classify.FragmentRule {
	out := make([]classify.FragmentRule, len(m.Rules))
	for idx := range m.Rules {
		out[idx] = classify.FragmentRule{Fragment: m.Rules[idx].Fragment, Absent: !members[idx]}
	}
	return out
}
