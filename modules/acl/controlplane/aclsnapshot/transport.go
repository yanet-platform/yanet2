package aclsnapshot

import (
	"fmt"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"

	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

func writeTransport(builder *flatbuffers.Builder, transport aclshm.Transport) flatbuffers.UOffsetT {
	var protocol aclfb.Protocol
	var payload flatbuffers.UOffsetT
	switch transport.Protocol {
	case aclshm.TransportTCP:
		protocol = aclfb.ProtocolTcp
		aclfb.TcpStart(builder)
		for bit, add := range [...]func(*flatbuffers.Builder, bool){
			aclfb.TcpAddFin, aclfb.TcpAddSyn, aclfb.TcpAddRst, aclfb.TcpAddPsh,
			aclfb.TcpAddAck, aclfb.TcpAddUrg, aclfb.TcpAddEce, aclfb.TcpAddCwr,
		} {
			if transport.TCPFlags.Mask&(1<<bit) != 0 {
				add(builder, transport.TCPFlags.Value&(1<<bit) != 0)
			}
		}
		payload = aclfb.TcpEnd(builder)
	case aclshm.TransportUDP:
		protocol = aclfb.ProtocolUdp
		aclfb.UdpStart(builder)
		payload = aclfb.UdpEnd(builder)
	case aclshm.TransportICMPv4, aclshm.TransportICMPv6:
		protocol = aclfb.ProtocolIcmp
		if transport.Protocol == aclshm.TransportICMPv6 {
			protocol = aclfb.ProtocolIcmpv6
		}
		var types flatbuffers.UOffsetT
		if transport.ICMPTypes != nil {
			aclfb.IcmpTypesStartValuesVector(builder, len(transport.ICMPTypes))
			for _, value := range slices.Backward(transport.ICMPTypes) {
				builder.PrependUint32(value)
			}
			values := builder.EndVector(len(transport.ICMPTypes))
			aclfb.IcmpTypesStart(builder)
			aclfb.IcmpTypesAddValues(builder, values)
			types = aclfb.IcmpTypesEnd(builder)
		}
		aclfb.IcmpStart(builder)
		aclfb.IcmpAddTypes(builder, types)
		payload = aclfb.IcmpEnd(builder)
	}
	aclfb.TransportStart(builder)
	aclfb.TransportAddProtocolType(builder, protocol)
	aclfb.TransportAddProtocol(builder, payload)
	return aclfb.TransportEnd(builder)
}

// Reject unknown match conditions instead of silently widening a rule.
// A verified table can have trailing slots from a newer schema.
func unknownCondition(table flatbuffers.Table, fields int) bool {
	start := table.Pos - flatbuffers.UOffsetT(table.GetSOffsetT(table.Pos))
	length := int(table.GetVOffsetT(start))
	for slot := 4 + 2*fields; slot < length; slot += 2 {
		if table.GetVOffsetT(start+flatbuffers.UOffsetT(slot)) != 0 {
			return true
		}
	}
	return false
}

func readTransports(rule *aclfb.Rule, storage []aclshm.Transport, budget *vectorBudget) ([]aclshm.Transport, error) {
	out := slices.Grow(storage[:0], rule.TransportsLength())
	for idx := range rule.TransportsLength() {
		var source aclfb.Transport
		var payload flatbuffers.Table
		rule.Transports(&source, idx)
		if !source.Protocol(&payload) {
			return nil, fmt.Errorf("transports[%d]: protocol is required", idx)
		}
		if unknownCondition(source.Table(), 2) {
			return nil, fmt.Errorf("transports[%d]: unknown transport condition", idx)
		}
		var transport aclshm.Transport
		switch source.ProtocolType() {
		case aclfb.ProtocolTcp:
			if unknownCondition(payload, 8) {
				return nil, fmt.Errorf("transports[%d]: unknown TCP condition", idx)
			}
			transport.Protocol = aclshm.TransportTCP
			// The eight optional fields are in TCP bit order. Inspect the
			// slots directly to avoid allocating a *bool per present flag.
			for bit := range 8 {
				offset := payload.Offset(flatbuffers.VOffsetT(4 + 2*bit))
				if offset == 0 {
					continue
				}
				transport.TCPFlags.Mask |= 1 << bit
				if payload.GetBool(payload.Pos + flatbuffers.UOffsetT(offset)) {
					transport.TCPFlags.Value |= 1 << bit
				}
			}
		case aclfb.ProtocolUdp:
			if unknownCondition(payload, 0) {
				return nil, fmt.Errorf("transports[%d]: unknown UDP condition", idx)
			}
			transport.Protocol = aclshm.TransportUDP
		case aclfb.ProtocolIcmp, aclfb.ProtocolIcmpv6:
			if unknownCondition(payload, 1) {
				return nil, fmt.Errorf("transports[%d]: unknown ICMP condition", idx)
			}
			transport.Protocol = aclshm.TransportICMPv4
			if source.ProtocolType() == aclfb.ProtocolIcmpv6 {
				transport.Protocol = aclshm.TransportICMPv6
			}
			var header aclfb.Icmp
			header.Init(payload.Bytes, payload.Pos)
			var types aclfb.IcmpTypes
			if header.Types(&types) != nil {
				if unknownCondition(types.Table(), 1) {
					return nil, fmt.Errorf("transports[%d]: unknown ICMP type condition", idx)
				}
				count := types.ValuesLength()
				if err := budget.Reserve(count); err != nil {
					return nil, fmt.Errorf("transports[%d]: %w", idx, err)
				}
				transport.ICMPTypes = make([]uint32, count)
				for typeIdx := range transport.ICMPTypes {
					value := types.Values(typeIdx)
					if value > 255 {
						return nil, fmt.Errorf("transports[%d]: invalid ICMP type %d", idx, value)
					}
					transport.ICMPTypes[typeIdx] = value
				}
			}
		default:
			return nil, fmt.Errorf("transports[%d]: unknown protocol %d", idx, source.ProtocolType())
		}
		out = append(out, transport)
	}
	return out, nil
}
