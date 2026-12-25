package aclshm

import (
	"fmt"
	"slices"

	"github.com/yanet-platform/yanet2/controlplane/native/classify"
)

// transportSet collects the union of the alternatives in a validated rule.
type transportSet struct {
	TCPFlags    byteSet
	UDP         bool
	ICMPv4Types byteSet
	ICMPv6Types byteSet
}

func validateTransports(transports []Transport) error {
	for idx, transport := range transports {
		switch transport.Protocol {
		case TransportTCP:
			if transport.TCPFlags.Value&^transport.TCPFlags.Mask != 0 {
				return fmt.Errorf("transports[%d]: tcp flag value exceeds its mask", idx)
			}
			if transport.ICMPTypes != nil {
				return fmt.Errorf("transports[%d]: tcp condition carries icmp types", idx)
			}
		case TransportUDP:
			if transport.TCPFlags != (TCPFlags{}) || transport.ICMPTypes != nil {
				return fmt.Errorf("transports[%d]: udp condition carries extra fields", idx)
			}
		case TransportICMPv4, TransportICMPv6:
			if transport.TCPFlags != (TCPFlags{}) {
				return fmt.Errorf("transports[%d]: icmp condition carries tcp flags", idx)
			}
			for typeIdx, value := range transport.ICMPTypes {
				if value > 255 {
					return fmt.Errorf("transports[%d]: icmp types[%d] must be in 0..255", idx, typeIdx)
				}
			}
		default:
			return fmt.Errorf("transports[%d]: protocol is required", idx)
		}
	}
	return nil
}

func collectTransports(transports []Transport) transportSet {
	var set transportSet
	for _, transport := range transports {
		switch transport.Protocol {
		case TransportTCP:
			value, mask := transport.TCPFlags.Value, transport.TCPFlags.Mask
			for flags := range set.TCPFlags {
				if uint8(flags)&mask == value {
					set.TCPFlags[flags] = true
				}
			}
		case TransportUDP:
			set.UDP = true
		case TransportICMPv4:
			set.ICMPv4Types.AddICMPTypes(transport.ICMPTypes)
		case TransportICMPv6:
			set.ICMPv6Types.AddICMPTypes(transport.ICMPTypes)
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
func EqualTransports(left, right []Transport) bool {
	return collectTransports(left) == collectTransports(right)
}

type byteSet [256]bool

func (m *byteSet) AddICMPTypes(types []uint32) {
	if types == nil {
		for idx := range m {
			m[idx] = true
		}
		return
	}
	for _, value := range types {
		m[uint8(value)] = true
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
