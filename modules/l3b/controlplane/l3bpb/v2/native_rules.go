package l3bpb

import (
	"errors"
	"fmt"
	"math/bits"
	"unicode/utf8"

	"google.golang.org/protobuf/reflect/protoreflect"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	filterpb "github.com/yanet-platform/yanet2/common/filterpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
)

func validateServiceRule(rule *aclpb.Rule) error {
	if err := validateNativeChildren(rule.ProtoReflect()); err != nil {
		return err
	}
	if err := rule.Validate(); err != nil {
		return err
	}
	for idx, action := range rule.GetActions() {
		switch action.GetKind() {
		case aclpb.ActionKind_ACTION_KIND_PASS, aclpb.ActionKind_ACTION_KIND_DENY, aclpb.ActionKind_ACTION_KIND_COUNT:
		default:
			return fmt.Errorf("actions[%d]: %s is not a Service policy action", idx, action.GetKind())
		}
	}
	if rule.GetCounter() == "" || !utf8.ValidString(rule.GetCounter()) {
		return errors.New("counter must be nonempty UTF-8")
	}
	if len(rule.GetDevices()) != 0 || len(rule.GetVlanRanges()) != 0 {
		return errors.New("devices and vlan_ranges must be empty")
	}
	fragment := rule.GetFragment().GetKind()
	if fragment != filterpb.FragmentKind_Any && fragment != filterpb.FragmentKind_None && fragment != filterpb.FragmentKind_Frag {
		return errors.New("fragment kind must be Any, None or Frag")
	}
	if (len(rule.GetSources4()) == 0) != (len(rule.GetDestinations4()) == 0) ||
		(len(rule.GetSources6()) == 0) != (len(rule.GetDestinations6()) == 0) {
		return errors.New("sources and destinations must be paired within each network family")
	}
	if len(rule.GetSources4()) == 0 && len(rule.GetSources6()) == 0 &&
		(len(rule.GetProtoRanges()) != 0 || len(rule.GetSrcPortRanges()) != 0 ||
			len(rule.GetDstPortRanges()) != 0 || fragment != filterpb.FragmentKind_Any) {
		return errors.New("an all-network-empty rule must be unconditional")
	}
	for idx, interval := range rule.GetProtoRanges() {
		if interval.GetFrom() > interval.GetTo() || interval.GetTo() > 255 {
			return fmt.Errorf("proto_ranges[%d] is not an ordered 0..255 interval", idx)
		}
	}
	for _, ranges := range []struct {
		Name      string
		Intervals []*filterpb.PortRange
	}{
		{"src_port_ranges", rule.GetSrcPortRanges()},
		{"dst_port_ranges", rule.GetDstPortRanges()},
	} {
		for idx, interval := range ranges.Intervals {
			if interval.GetFrom() > interval.GetTo() || interval.GetTo() > maxPort {
				return fmt.Errorf("%s[%d] is not an ordered 0..65535 interval", ranges.Name, idx)
			}
		}
	}
	for _, networks := range [][]*commonpb.IPv4Network{rule.GetSources4(), rule.GetDestinations4()} {
		for _, network := range networks {
			if network.GetAddr() == nil || network.GetMask() == nil {
				return errors.New("IPv4 network requires addr and mask")
			}
			mask := network.GetMask().GetAddr()
			if bits.LeadingZeros32(^mask) != bits.OnesCount32(mask) {
				return errors.New("IPv4 mask must be a contiguous prefix")
			}
		}
	}
	for _, networks := range [][]*commonpb.IPv6Network{rule.GetSources6(), rule.GetDestinations6()} {
		for _, network := range networks {
			if network.GetAddr() == nil || network.GetMask() == nil {
				return errors.New("IPv6 network requires addr and mask")
			}
			mask := network.GetMask()
			hi := mask.GetHi()
			lo := mask.GetLo()
			if bits.LeadingZeros64(^hi) != bits.OnesCount64(hi) ||
				(hi != ^uint64(0) && lo != 0) ||
				(hi == ^uint64(0) && bits.LeadingZeros64(^lo) != bits.OnesCount64(lo)) {
				return errors.New("IPv6 mask must be a contiguous 128-bit prefix")
			}
		}
	}
	return nil
}

// validateNativeChildren refuses to silently discard intent on native ACL conversion.
func validateNativeChildren(message protoreflect.Message) error {
	if !message.IsValid() {
		return errors.New("message is required")
	}
	if len(message.GetUnknown()) != 0 {
		return errors.New("message carries unknown fields")
	}
	var err error
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if field.Message() == nil {
			return true
		}
		if field.IsList() {
			list := value.List()
			for idx := range list.Len() {
				if childErr := validateNativeChildren(list.Get(idx).Message()); childErr != nil {
					err = fmt.Errorf("%s[%d]: %w", field.Name(), idx, childErr)
					return false
				}
			}
		} else if childErr := validateNativeChildren(value.Message()); childErr != nil {
			err = fmt.Errorf("%s: %w", field.Name(), childErr)
		}
		return err == nil
	})
	return err
}
