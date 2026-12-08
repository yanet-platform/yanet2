package aclshm

import aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"

// transportSet collects the union of the alternatives in a validated rule.
// A whole IP protocol subsumes every header condition on that protocol.
type transportSet struct {
	Protocols   []LineRange
	Any         bool
	ByNumber    [256]bool
	TCPFlags    []LineRange
	UDP         bool
	ICMPv4Types []LineRange
	ICMPv6Types []LineRange
}

func collectTransports(transports []*aclpb.Transport) transportSet {
	var set transportSet
	var tcpFlags, icmpv4Types, icmpv6Types byteSet

	for _, transport := range transports {
		switch protocol := transport.GetProtocol().(type) {
		case *aclpb.Transport_Any:
			return transportSet{Any: true, Protocols: []LineRange{{From: 0, To: 255}}}
		case *aclpb.Transport_IpProtocol:
			set.ByNumber[protocol.IpProtocol] = true
		case *aclpb.Transport_Tcp:
			value, mask := protocol.Tcp.Flags()
			for flags := range tcpFlags {
				if uint8(flags)&mask == value {
					tcpFlags[flags] = true
				}
			}
		case *aclpb.Transport_Udp:
			set.UDP = true
		case *aclpb.Transport_Icmp:
			icmpv4Types.AddICMPTypes(protocol.Icmp)
		case *aclpb.Transport_Icmpv6:
			icmpv6Types.AddICMPTypes(protocol.Icmpv6)
		}
	}

	set.TCPFlags = tcpFlags.Ranges()
	set.ICMPv4Types = icmpv4Types.Ranges()
	set.ICMPv6Types = icmpv6Types.Ranges()
	withHeader := [256]bool{
		ipProtoTCP:    len(set.TCPFlags) != 0,
		ipProtoUDP:    set.UDP,
		ipProtoICMPv4: len(set.ICMPv4Types) != 0,
		ipProtoICMPv6: len(set.ICMPv6Types) != 0,
	}
	for number, byNumber := range set.ByNumber {
		if byNumber || withHeader[number] {
			set.Protocols = append(set.Protocols, LineRange{From: uint32(number), To: uint32(number)})
		}
	}
	return set
}

// MatchesByNumber reports whether matching the IP protocol alone is sufficient.
func (m *transportSet) MatchesByNumber(number uint32) bool {
	return m.Any || m.ByNumber[number]
}

type byteSet [256]bool

func (m *byteSet) AddICMPTypes(icmp *aclpb.Icmp) {
	if icmp.Types == nil {
		for idx := range m {
			m[idx] = true
		}
		return
	}
	for _, value := range icmp.Types.Values {
		m[value] = true
	}
}

func (m *byteSet) Ranges() []LineRange {
	if *m == (byteSet{}) {
		return nil
	}
	var ranges []LineRange
	for idx := 0; idx < len(m); idx++ {
		if !m[idx] {
			continue
		}
		first := idx
		for idx+1 < len(m) && m[idx+1] {
			idx++
		}
		ranges = append(ranges, LineRange{From: uint32(first), To: uint32(idx)})
	}
	return ranges
}
