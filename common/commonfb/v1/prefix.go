package commonfb

import (
	"fmt"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"
)

// Wire sizes include the padding that aligns successive IPv6 addresses.
const (
	IPv4PrefixSize = 8
	IPv6PrefixSize = 24
)

// PutIPv4Prefix writes one inline prefix in an open table or vector.
func PutIPv4Prefix(builder *flatbuffers.Builder, prefix netip.Prefix) error {
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return fmt.Errorf("not a valid IPv4 prefix: %s", prefix)
	}
	address := NewIPv4Address(prefix.Masked().Addr().As4())
	CreateIPv4Prefix(builder, address.Addr, uint32(prefix.Bits()))
	return nil
}

// PutIPv6Prefix writes one inline prefix, preserving IPv4-mapped addresses.
func PutIPv6Prefix(builder *flatbuffers.Builder, prefix netip.Prefix) error {
	if !prefix.IsValid() || !prefix.Addr().Is6() {
		return fmt.Errorf("not a valid IPv6 prefix: %s", prefix)
	}
	address := NewIPv6Address(prefix.Masked().Addr().As16())
	CreateIPv6Prefix(builder, address.Hi, address.Lo, uint32(prefix.Bits()))
	return nil
}

// ToPrefix returns the IPv4 network with host bits cleared.
func (m *IPv4Prefix) ToPrefix() (netip.Prefix, error) {
	length := m.PrefixLen()
	if length > 32 {
		return netip.Prefix{}, fmt.Errorf("IPv4 prefix length %d exceeds 32", length)
	}
	return netip.PrefixFrom(m.Addr(nil).ToAddr(), int(length)).Masked(), nil
}

// ToPrefix returns the IPv6 network with host bits cleared.
func (m *IPv6Prefix) ToPrefix() (netip.Prefix, error) {
	length := m.PrefixLen()
	if length > 128 {
		return netip.Prefix{}, fmt.Errorf("IPv6 prefix length %d exceeds 128", length)
	}
	return netip.PrefixFrom(m.Addr(nil).ToAddr(), int(length)).Masked(), nil
}

// PutIPPrefix writes the family selected by the address, clearing host bits.
func PutIPPrefix(builder *flatbuffers.Builder, prefix netip.Prefix) (flatbuffers.UOffsetT, error) {
	if !prefix.IsValid() {
		return 0, fmt.Errorf("invalid IP prefix: %s", prefix)
	}
	IPPrefixStart(builder)
	if prefix.Addr().Is4() {
		if err := PutIPv4Prefix(builder, prefix); err != nil {
			return 0, err
		}
		IPPrefixAddV4(builder, builder.Offset())
	} else {
		if err := PutIPv6Prefix(builder, prefix); err != nil {
			return 0, err
		}
		IPPrefixAddV6(builder, builder.Offset())
	}
	return IPPrefixEnd(builder), nil
}

// ToPrefix requires exactly one family and clears host bits.
func (m *IPPrefix) ToPrefix() (netip.Prefix, error) {
	if m == nil {
		return netip.Prefix{}, fmt.Errorf("prefix is required")
	}
	var prefix4 IPv4Prefix
	var prefix6 IPv6Prefix
	ipv4, ipv6 := m.V4(&prefix4), m.V6(&prefix6)
	switch {
	case ipv4 != nil && ipv6 == nil:
		return ipv4.ToPrefix()
	case ipv6 != nil && ipv4 == nil:
		return ipv6.ToPrefix()
	default:
		return netip.Prefix{}, fmt.Errorf("expected exactly one IP prefix family")
	}
}
