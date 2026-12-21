package aclshm

import (
	"errors"
	"fmt"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

// RuleKind declares the network layers a rule speaks about: which
// conditions of the rule are defined. The values mirror the aclpb
// RuleKind enum.
type RuleKind uint32

const (
	// RuleKindUnspecified keeps the historical inference: the kind is
	// read out of the authored conditions themselves.
	RuleKindUnspecified RuleKind = iota
	// RuleKindL2 speaks about the packets without an IP header: only
	// the devices condition is defined.
	RuleKindL2
	// RuleKindL3 speaks about the IP layer: the network, the protocol
	// and the fragment conditions are defined, the transport specific
	// ones are not.
	RuleKindL3
	// RuleKindL4 speaks about the transport layer on top of the L3
	// conditions.
	RuleKindL4
)

// transportByteConstrained reports whether the typed transports carry
// a transport specific byte condition: a TCP flags set, an ICMP or an
// ICMPv6 type set.
func transportByteConstrained(transports []*aclpb.Transport) bool {
	for _, transport := range transports {
		switch protocol := transport.GetProtocol().(type) {
		case *aclpb.Transport_Tcp:
			if _, mask := protocol.Tcp.Flags(); mask != 0 {
				return true
			}
		case *aclpb.Transport_Icmp:
			if protocol.Icmp.GetTypes() != nil {
				return true
			}
		case *aclpb.Transport_Icmpv6:
			if protocol.Icmpv6.GetTypes() != nil {
				return true
			}
		}
	}
	return false
}

// l3TransportByteConstrained reports whether the authored protocol
// ranges of an l3 rule restrict the transport specific byte of a
// protocol that carries one - TCP, ICMP or ICMPv6.
//
// The whole byte spans leave it alone, and so do the forms the
// ShowConfig conversion of a typed transport emits: an unconstrained
// byte protocol exports as two adjacent ranges covering the byte, and
// a protocol without a byte - UDP - exports as its zero subtype pin,
// the point its packets resolve at.
func l3TransportByteConstrained(ranges filter.ProtoRanges) bool {
	has := func(span filter.ProtoRange) bool {
		for _, r := range ranges {
			if r == span {
				return true
			}
		}
		return false
	}
	for _, r := range ranges {
		lo, hi := r.From&0xff, r.To&0xff
		base := r.From & 0xff00
		switch {
		case lo == 0 && hi == 0xff:
			// a whole transport byte span
		case lo == 0 && hi == 0x7f && has(filter.ProtoRange{From: base | 0x80, To: base | 0xff}):
			// the low half of the split whole byte span
		case lo == 0x80 && hi == 0xff && has(filter.ProtoRange{From: base, To: base | 0x7f}):
			// the high half of the split whole byte span
		case r.From == r.To && lo == 0 && uint8(base>>8) != ipProtoTCP &&
			uint8(base>>8) != ipProtoICMPv4 && uint8(base>>8) != ipProtoICMPv6:
			// the zero subtype pin of a protocol without a byte
		default:
			return true
		}
	}
	return false
}

// ExpandRuleKind validates a rule against its declared kind and spells
// the absent conditions inside the kind out as the explicit wildcards
// the compile expects: a family of the rule participates when either
// of its sides is authored and the absent partner side becomes the
// whole address domain, an absent port side becomes the whole port
// domain, and an absent protocol set becomes the whole 16 bit range.
//
// A condition authored outside the declared kind is an error: the kind
// states the layers the rule may speak about, and a field outside them
// would be silently ignored otherwise. An unspecified kind changes
// nothing - the rule travels as authored and the compile reads the
// kind out of the conditions themselves.
func ExpandRuleKind(rule *ACLRule) error {
	switch rule.Kind {
	case RuleKindUnspecified:
		return nil

	case RuleKindL2:
		hasNets := len(rule.Src4s) > 0 || len(rule.Dst4s) > 0 ||
			len(rule.Src6s) > 0 || len(rule.Dst6s) > 0
		if hasNets || len(rule.ProtoRanges) > 0 ||
			len(rule.SrcPortRanges) > 0 || len(rule.DstPortRanges) > 0 {
			return errors.New(
				"an l2 rule carries no network, protocol or port condition",
			)
		}
		if rule.Fragment != filter.FragmentAny {
			return errors.New(
				"the fragment condition of an l2 rule must stay absent",
			)
		}
		return nil

	case RuleKindL3, RuleKindL4:
		if rule.Kind == RuleKindL3 {
			if len(rule.SrcPortRanges) > 0 || len(rule.DstPortRanges) > 0 {
				return errors.New("an l3 rule carries no port condition")
			}
			if l3TransportByteConstrained(rule.ProtoRanges) {
				return errors.New(
					"an l3 rule carries no transport byte condition",
				)
			}
			if transportByteConstrained(rule.Transports) {
				return errors.New(
					"an l3 rule carries no transport byte condition",
				)
			}
		}

		authored4 := len(rule.Src4s) > 0 || len(rule.Dst4s) > 0
		if !authored4 && len(rule.Src6s) == 0 && len(rule.Dst6s) == 0 {
			return errors.New("an ip rule names no network side")
		}
		if authored4 {
			if len(rule.Src4s) == 0 {
				rule.Src4s = []xnetip.Contiguous[xnetip.Network4]{
					filter.UnspecifiedIPv4,
				}
			}
			if len(rule.Dst4s) == 0 {
				rule.Dst4s = []xnetip.Contiguous[xnetip.Network4]{
					filter.UnspecifiedIPv4,
				}
			}
		}
		authored6 := len(rule.Src6s) > 0 || len(rule.Dst6s) > 0
		if authored6 {
			if len(rule.Src6s) == 0 {
				rule.Src6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
			}
			if len(rule.Dst6s) == 0 {
				rule.Dst6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
			}
		}
		if len(rule.ProtoRanges) == 0 && len(rule.Transports) == 0 {
			// A fresh slice per rule: the wildcard is the rule's own
			// storage from here on.
			rule.ProtoRanges = filter.ProtoRanges{{From: 0, To: 0xffff}}
		}
		// The ports are not defined at the l3 layer and unrestricted at
		// an l4 rule leaving them out: either way the absent side spells
		// the whole port domain, so the path selection never reads it as
		// a restriction.
		if len(rule.SrcPortRanges) == 0 {
			rule.SrcPortRanges = filter.PortRanges{{From: 0, To: 65535}}
		}
		if len(rule.DstPortRanges) == 0 {
			rule.DstPortRanges = filter.PortRanges{{From: 0, To: 65535}}
		}
		return nil

	default:
		return fmt.Errorf("unknown rule kind %d", uint32(rule.Kind))
	}
}
