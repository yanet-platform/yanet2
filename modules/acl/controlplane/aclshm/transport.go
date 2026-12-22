package aclshm

import (
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// transportSet collects the union of the alternatives in a validated rule.
type transportSet struct {
	Protocols   []classify.LineRange
	TCPFlags    []classify.LineRange
	UDP         bool
	ICMPv4Types []classify.LineRange
	ICMPv6Types []classify.LineRange
}

func collectTransports(transports []*aclpb.Transport) transportSet {
	var set transportSet
	var tcpFlags, icmpv4Types, icmpv6Types byteSet

	for _, transport := range transports {
		switch protocol := transport.GetProtocol().(type) {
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
	for number, present := range withHeader {
		if present {
			set.Protocols = append(set.Protocols, classify.LineRange{From: uint32(number), To: uint32(number)})
		}
	}
	return set
}

// EqualTransports reports whether two validated lists select the same headers.
func EqualTransports(left, right []*aclpb.Transport) bool {
	a, b := collectTransports(left), collectTransports(right)
	return a.UDP == b.UDP && slices.Equal(a.TCPFlags, b.TCPFlags) &&
		slices.Equal(a.ICMPv4Types, b.ICMPv4Types) && slices.Equal(a.ICMPv6Types, b.ICMPv6Types)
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

func (m *byteSet) Ranges() []classify.LineRange {
	if *m == (byteSet{}) {
		return nil
	}
	var ranges []classify.LineRange
	for idx := 0; idx < len(m); idx++ {
		if !m[idx] {
			continue
		}
		first := idx
		for idx+1 < len(m) && m[idx+1] {
			idx++
		}
		ranges = append(ranges, classify.LineRange{From: uint32(first), To: uint32(idx)})
	}
	return ranges
}
