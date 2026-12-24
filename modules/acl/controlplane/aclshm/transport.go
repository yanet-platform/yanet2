package aclshm

import (
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// transportSet collects the union of the alternatives in a validated rule.
type transportSet struct {
	TCPFlags    byteSet
	UDP         bool
	ICMPv4Types byteSet
	ICMPv6Types byteSet
}

func collectTransports(transports []*aclpb.Transport) transportSet {
	var set transportSet
	for _, transport := range transports {
		switch protocol := transport.GetProtocol().(type) {
		case *aclpb.Transport_Tcp:
			value, mask := protocol.Tcp.Flags()
			for flags := range set.TCPFlags {
				if uint8(flags)&mask == value {
					set.TCPFlags[flags] = true
				}
			}
		case *aclpb.Transport_Udp:
			set.UDP = true
		case *aclpb.Transport_Icmp:
			set.ICMPv4Types.AddICMPTypes(protocol.Icmp)
		case *aclpb.Transport_Icmpv6:
			set.ICMPv6Types.AddICMPTypes(protocol.Icmpv6)
		}
	}
	return set
}

// Protocols appends the selected header numbers in ascending order.
func (m *transportSet) Protocols(lines *[]classify.LineRange) []classify.LineRange {
	start := len(*lines)
	withHeader := [256]bool{
		ipProtoTCP:    m.TCPFlags != (byteSet{}),
		ipProtoUDP:    m.UDP,
		ipProtoICMPv4: m.ICMPv4Types != (byteSet{}),
		ipProtoICMPv6: m.ICMPv6Types != (byteSet{}),
	}
	for number, present := range withHeader {
		if present {
			*lines = append(*lines, classify.LineRange{From: uint32(number), To: uint32(number)})
		}
	}
	return slices.Clip((*lines)[start:])
}

// EqualTransports reports whether two validated lists select the same headers.
func EqualTransports(left, right []*aclpb.Transport) bool {
	return collectTransports(left) == collectTransports(right)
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

func (m *byteSet) Ranges(lines *[]classify.LineRange) []classify.LineRange {
	if *m == (byteSet{}) {
		return nil
	}
	start := len(*lines)
	for idx := 0; idx < len(m); idx++ {
		if !m[idx] {
			continue
		}
		first := idx
		for idx+1 < len(m) && m[idx+1] {
			idx++
		}
		*lines = append(*lines, classify.LineRange{From: uint32(first), To: uint32(idx)})
	}
	return slices.Clip((*lines)[start:])
}
