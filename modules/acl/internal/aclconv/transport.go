package aclconv

import (
	"fmt"

	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// Transports converts validated protobuf alternatives into the domain model.
func Transports(protoTransports []*aclpb.Transport, storage []aclshm.Transport) ([]aclshm.Transport, error) {
	if len(storage) < len(protoTransports) {
		return nil, fmt.Errorf("transport storage holds %d alternatives, need %d", len(storage), len(protoTransports))
	}
	transports := storage[:len(protoTransports):len(protoTransports)]
	for idx, protoTransport := range protoTransports {
		switch protocol := protoTransport.GetProtocol().(type) {
		case *aclpb.Transport_Tcp:
			value, mask := protocol.Tcp.Flags()
			transports[idx] = aclshm.Transport{
				Protocol: aclshm.TransportTCP,
				TCPFlags: aclshm.TCPFlags{Value: value, Mask: mask},
			}
		case *aclpb.Transport_Udp:
			transports[idx] = aclshm.Transport{Protocol: aclshm.TransportUDP}
		case *aclpb.Transport_Icmp:
			transports[idx] = aclshm.Transport{
				Protocol:  aclshm.TransportICMPv4,
				ICMPTypes: icmpTypes(protocol.Icmp),
			}
		case *aclpb.Transport_Icmpv6:
			transports[idx] = aclshm.Transport{
				Protocol:  aclshm.TransportICMPv6,
				ICMPTypes: icmpTypes(protocol.Icmpv6),
			}
		default:
			return nil, fmt.Errorf("transports[%d]: protocol is required", idx)
		}
	}
	return transports, nil
}

func icmpTypes(protoICMP *aclpb.Icmp) []uint32 {
	protoTypes := protoICMP.GetTypes()
	if protoTypes == nil {
		return nil
	}
	values := protoTypes.GetValues()
	if values == nil {
		return []uint32{}
	}
	return values
}
