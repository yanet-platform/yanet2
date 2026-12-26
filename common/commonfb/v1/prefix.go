package commonfb

import (
	"encoding/binary"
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
	address := prefix.Masked().Addr().As4()
	CreateIPv4Prefix(builder, binary.BigEndian.Uint32(address[:]), uint32(prefix.Bits()))
	return nil
}

// PutIPv6Prefix writes one inline prefix, preserving IPv4-mapped addresses.
func PutIPv6Prefix(builder *flatbuffers.Builder, prefix netip.Prefix) error {
	if !prefix.IsValid() || !prefix.Addr().Is6() {
		return fmt.Errorf("not a valid IPv6 prefix: %s", prefix)
	}
	address := prefix.Masked().Addr().As16()
	CreateIPv6Prefix(
		builder, binary.BigEndian.Uint64(address[:8]), binary.BigEndian.Uint64(address[8:]), uint32(prefix.Bits()),
	)
	return nil
}

// ToPrefix returns the IPv4 network with host bits cleared.
func (m *IPv4Prefix) ToPrefix() (netip.Prefix, error) {
	length := m.PrefixLen()
	if length > 32 {
		return netip.Prefix{}, fmt.Errorf("IPv4 prefix length %d exceeds 32", length)
	}
	var address [4]byte
	binary.BigEndian.PutUint32(address[:], m.Addr(nil).Addr())
	return netip.PrefixFrom(netip.AddrFrom4(address), int(length)).Masked(), nil
}

// ToPrefix returns the IPv6 network with host bits cleared.
func (m *IPv6Prefix) ToPrefix() (netip.Prefix, error) {
	length := m.PrefixLen()
	if length > 128 {
		return netip.Prefix{}, fmt.Errorf("IPv6 prefix length %d exceeds 128", length)
	}
	var address [16]byte
	value := m.Addr(nil)
	binary.BigEndian.PutUint64(address[:8], value.Hi())
	binary.BigEndian.PutUint64(address[8:], value.Lo())
	return netip.PrefixFrom(netip.AddrFrom16(address), int(length)).Masked(), nil
}
