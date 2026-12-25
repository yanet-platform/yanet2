package acl

import (
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	filterpbconv "github.com/yanet-platform/yanet2/common/go/filterpbconv/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// toActions converts proto actions into backend ACL actions.
//
// Returns an error if any action carries an unrecognized kind so the caller
// can reject the request rather than silently mapping the action to ALLOW.
func toActions(protoActions []*aclpb.Action) ([]aclshm.ACLAction, error) {
	out := make([]aclshm.ACLAction, len(protoActions))
	for idx, action := range protoActions {
		kind, err := toCACLKind(action)
		if err != nil {
			return nil, fmt.Errorf("action %d: %w", idx, err)
		}

		out[idx].Kind = kind
	}

	return out, nil
}

// toCACLKind maps the proto kind enum to the backend action kind.
func toCACLKind(action *aclpb.Action) (uint32, error) {
	switch action.GetKind() {
	case aclpb.ActionKind_ACTION_KIND_PASS:
		return uint32(aclshm.ActionAllow), nil
	case aclpb.ActionKind_ACTION_KIND_DENY:
		return uint32(aclshm.ActionDeny), nil
	case aclpb.ActionKind_ACTION_KIND_COUNT:
		return uint32(aclshm.ActionCount), nil
	case aclpb.ActionKind_ACTION_KIND_CHECK_STATE:
		return uint32(aclshm.ActionCheckState), nil
	case aclpb.ActionKind_ACTION_KIND_CREATE_STATE:
		return uint32(aclshm.ActionCreateState), nil
	case aclpb.ActionKind_ACTION_KIND_LOG:
		return uint32(aclshm.ActionLog), nil
	default:
		return 0, fmt.Errorf("unknown action kind %d", action.GetKind())
	}
}

// toTransports converts validated protobuf alternatives into the domain model.
func toTransports(protoTransports []*aclpb.Transport, storage []aclshm.Transport) ([]aclshm.Transport, error) {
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

// ConvertRules builds native classifier inputs for embedded L3B policies.
func ConvertRules(reqRules []*aclpb.Rule) ([]aclshm.ACLRule, error) {
	transportCount := 0
	for idx, reqRule := range reqRules {
		if reqRule == nil {
			return nil, fmt.Errorf("rules[%d]: missing rule", idx)
		}
		if err := aclpb.ValidateTransports(reqRule.Transports); err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", idx, err)
		}
		transportCount += len(reqRule.Transports)
	}
	transportStorage := make([]aclshm.Transport, transportCount)
	rules := make([]aclshm.ACLRule, 0, len(reqRules))
	for idx, reqRule := range reqRules {
		devices, err := filterpbconv.ToDevices(reqRule.Devices)
		if err != nil {
			return nil, err
		}
		src4s, err := filterpbconv.ToNet4sFromNetworks(reqRule.Sources4)
		if err != nil {
			return nil, err
		}
		dst4s, err := filterpbconv.ToNet4sFromNetworks(reqRule.Destinations4)
		if err != nil {
			return nil, err
		}
		src6s, err := filterpbconv.ToNet6sFromNetworks(reqRule.Sources6)
		if err != nil {
			return nil, err
		}
		dst6s, err := filterpbconv.ToNet6sFromNetworks(reqRule.Destinations6)
		if err != nil {
			return nil, err
		}
		protoRanges, err := filterpbconv.ToProtoRanges(reqRule.ProtoRanges)
		if err != nil {
			return nil, err
		}
		srcPortRanges, err := filterpbconv.ToPortRanges(reqRule.SrcPortRanges)
		if err != nil {
			return nil, err
		}
		dstPortRanges, err := filterpbconv.ToPortRanges(reqRule.DstPortRanges)
		if err != nil {
			return nil, err
		}
		transports, err := toTransports(
			reqRule.Transports,
			transportStorage,
		)
		if err != nil {
			return nil, err
		}
		transportStorage = transportStorage[len(transports):]
		actions, err := toActions(reqRule.Actions)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid actions in rule: %v", err)
		}
		fragment, err := filterpbconv.ToFragment(reqRule.Fragment)
		if err != nil {
			return nil, err
		}
		rule := aclshm.ACLRule{
			Actions:       actions,
			Counter:       reqRule.GetCounter(),
			Devices:       devices,
			Src4s:         src4s,
			Dst4s:         dst4s,
			Src6s:         src6s,
			Dst6s:         dst6s,
			ProtoRanges:   protoRanges,
			Transports:    transports,
			SrcPortRanges: srcPortRanges,
			DstPortRanges: dstPortRanges,
			Fragment:      fragment,
			Kind:          aclshm.RuleKind(reqRule.GetKind()),
		}
		if err := rule.ValidateKind(); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "rule %d: %v", idx, err)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}
