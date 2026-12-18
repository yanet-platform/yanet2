package aclshm

import "github.com/yanet-platform/yanet2/common/go/filter"

// The IP protocol numbers of the transport specific attributes.
const (
	ipProtoICMPv4 uint8 = 1
	ipProtoTCP    uint8 = 6
	ipProtoUDP    uint8 = 17
	ipProtoICMPv6 uint8 = 58
)

// LineRange is one derived domain interval of a line attribute,
// inclusive bounds.
type LineRange struct {
	From uint32
	To   uint32
}

// ProtoSplit is the byte split of the authored 16 bit protocol
// ranges of one rule: the encoding packs the IP protocol number in
// the high byte and the transport specific byte in the low one, and
// every line attribute consumes one side of it.
type ProtoSplit struct {
	// IpProto holds the high byte span of every authored range: the
	// declared protocol interval the shared core discriminates.
	IpProto []LineRange
	// TCPFlags holds the low byte sub-span of every TCP covering
	// range, clamped to the whole byte at the edges outside TCP: the
	// only protocol the flags leaf discriminates.
	TCPFlags []LineRange
	// ICMPTypes combines the type intervals extracted from both ICMP protocols.
	ICMPTypes []LineRange
	// Plain holds the plain path protocol ranges of the rule, kept
	// in the authored 16 bit encoding: every range contributes the
	// span of the protocols it leaves the transport byte whole for.
	// The packets without a transport byte - the other protocols and
	// the fragments - resolve at the zero subtype, so only these
	// ranges match them: one alternative restricting a transport byte
	// keeps its protocols out of every span, so it never matches a
	// packet without one.
	Plain filter.ProtoRanges
	// WholeL4 reports that every authored range leaves the low byte
	// whole: such a rule is fully owned by the plain path - it matches
	// any transport specific byte, the fragments without one included,
	// so the protocol paths carry no copy of it.
	WholeL4 bool
}

// subspan returns the low byte sub-span of one range for the
// protocol, clamped to the whole byte where the range extends beyond
// the protocol; ok reports whether the range covers the protocol at
// all.
func subspan(r filter.ProtoRange, proto uint8) (LineRange, bool) {
	lo := uint32(r.From >> 8)
	hi := uint32(r.To >> 8)
	if uint32(proto) < lo || uint32(proto) > hi {
		return LineRange{}, false
	}

	from := uint32(0)
	if lo == uint32(proto) {
		from = uint32(r.From & 0xff)
	}
	to := uint32(0xff)
	if hi == uint32(proto) {
		to = uint32(r.To & 0xff)
	}
	return LineRange{From: from, To: to}, true
}

// coversZero reports whether some sub-span for the protocol covers
// the zero subtype: the packets of a protocol without a transport
// specific byte resolve at the zero subtype, so only such a rule
// matches them.
func coversZero(ranges filter.ProtoRanges, proto uint8) bool {
	for _, r := range ranges {
		if interval, ok := subspan(r, proto); ok && interval.From == 0 {
			return true
		}
	}
	return false
}

// plainRange returns the plain path interval of one authored range,
// kept in the authored 16 bit encoding: the span of the protocols the
// range leaves the transport byte whole for. An edge protocol stays
// only when the range leaves its byte whole at that edge - the byte
// of a covered interior protocol is never constrained - and a range
// constraining the byte of every protocol it covers keeps no plain
// span at all.
func plainRange(protoRange filter.ProtoRange) (filter.ProtoRange, bool) {
	from := uint32(protoRange.From >> 8)
	to := uint32(protoRange.To >> 8)
	if protoRange.From&0xff != 0 {
		from++
	}
	if protoRange.To&0xff != 0xff {
		if to == 0 {
			return filter.ProtoRange{}, false
		}
		to--
	}
	if from > to {
		return filter.ProtoRange{}, false
	}
	return filter.ProtoRange{
		From: uint16(from << 8),
		To:   uint16(to<<8 | 0xff),
	}, true
}

// SplitProtoRanges splits the authored protocol ranges of one rule
// into the derived line intervals.
func SplitProtoRanges(ranges filter.ProtoRanges) ProtoSplit {
	// An empty authored set matches nothing: no derived interval is
	// whole, so the rule resolves through no path.
	split := ProtoSplit{WholeL4: len(ranges) > 0}
	for _, r := range ranges {
		split.IpProto = append(split.IpProto, LineRange{
			From: uint32(r.From >> 8),
			To:   uint32(r.To >> 8),
		})

		if interval, ok := subspan(r, ipProtoTCP); ok {
			split.TCPFlags = append(split.TCPFlags, interval)
		}
		if interval, ok := subspan(r, ipProtoICMPv4); ok {
			split.ICMPTypes = append(split.ICMPTypes, interval)
		}
		if interval, ok := subspan(r, ipProtoICMPv6); ok {
			split.ICMPTypes = append(split.ICMPTypes, interval)
		}
		if plain, ok := plainRange(r); ok {
			split.Plain = append(split.Plain, plain)
		}

		if r.From&0xff != 0 || r.To&0xff != 0xff {
			split.WholeL4 = false
		}
	}
	return split
}

// hasFullPorts reports whether the port range set leaves the side
// unconstrained: a single whole range, spelled explicitly. An empty
// set matches nothing.
func hasFullPorts(ranges filter.PortRanges) bool {
	return len(ranges) > 0 &&
		ranges[0].From == 0 && ranges[0].To == 65535
}

// PathFlags is the family path membership of one ACL rule: the paths
// the rule's packets resolve through.
type PathFlags struct {
	// Plain takes the rules matching the packets without a transport
	// header: the whole transport byte alternatives of the rule and
	// the fragment constrained ones.
	Plain bool
	// TCP takes the rules that can match an offset zero TCP packet.
	TCP bool
	// UDP takes the rules that can match an offset zero UDP packet.
	UDP bool
	// ICMP takes the rules that can match an ICMP or an ICMPv6
	// packet.
	ICMP bool
}

// RulePathMembership decides the family paths one rule's packets
// resolve through, out of the authored protocol ranges, port ranges
// and fragment constraint.
//
// The plain path takes the rules matching the packets without a
// transport header: such a packet resolves at the zero subtype, so
// only a range leaving the byte whole of its protocols matches it,
// and the plain ranges of the split carry exactly those - an
// alternative restricting a transport byte keeps the rule out of the
// plain path for its own protocols alone, the whole byte
// alternatives of the same rule stay. The fragment constrained rules
// resolve through the fragment suffix beside that. The protocol
// paths take every rule that can match a packet of their protocol
// and is not fully owned by the plain path: the tcp and the icmp
// paths discriminate through their byte leaves, any covering span
// resolves; the udp path has no leaf, a UDP packet resolves at the
// zero subtype, so only a rule whose UDP sub-span covers the zero
// subtype can match one. The icmp path takes only whole port rules:
// an ICMP packet carries no ports, a port constrained ICMP coverage
// never matched a packet in the former port filter either.
func RulePathMembership(
	protos filter.ProtoRanges,
	srcPorts, dstPorts filter.PortRanges,
	fragment filter.Fragment,
) PathFlags {
	_, paths := splitLegacyTransport(protos, srcPorts, dstPorts, fragment)
	return paths
}

func splitLegacyTransport(
	protos filter.ProtoRanges,
	srcPorts, dstPorts filter.PortRanges,
	fragment filter.Fragment,
) (ProtoSplit, PathFlags) {
	split := SplitProtoRanges(protos)
	paths := PathFlags{
		Plain: len(split.Plain) != 0,
		TCP:   len(split.TCPFlags) != 0,
		UDP:   coversZero(protos, ipProtoUDP),
		ICMP:  len(split.ICMPTypes) != 0,
	}
	return split, constrainPaths(paths, split.WholeL4, srcPorts, dstPorts, fragment)
}

// constrainPaths applies the same port and fragment constraints to both
// representations. Whole protocols with unrestricted ports use the plain path.
func constrainPaths(paths PathFlags, allMatchByNumber bool, srcPorts, dstPorts filter.PortRanges, fragment filter.Fragment) PathFlags {
	fullPorts := hasFullPorts(srcPorts) && hasFullPorts(dstPorts)
	if fragment == filter.FragmentFrag {
		// The ports and the transport specific byte are not defined
		// for a non-initial fragment, so the rule's conditions on
		// them are ignored rather than required, and the rule
		// resolves through the plain path outright.
		return PathFlags{Plain: true}
	}
	if allMatchByNumber && fullPorts {
		return PathFlags{Plain: paths.Plain}
	}

	paths.Plain = paths.Plain && fullPorts
	paths.ICMP = paths.ICMP && fullPorts
	return paths
}
