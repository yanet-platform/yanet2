package commonfb

import (
	"encoding/binary"
	"net/netip"
)

// NewIPv4Address converts address octets in network order to the wire value.
func NewIPv4Address(address [4]byte) *IPv4AddressT {
	return &IPv4AddressT{Addr: binary.BigEndian.Uint32(address[:])}
}

// NewIPv6Address preserves the two halves in network order.
func NewIPv6Address(address [16]byte) *IPv6AddressT {
	return &IPv6AddressT{
		Hi: binary.BigEndian.Uint64(address[:8]),
		Lo: binary.BigEndian.Uint64(address[8:]),
	}
}

func (m *IPv4Address) ToAddr() netip.Addr {
	var address [4]byte
	binary.BigEndian.PutUint32(address[:], m.Addr())
	return netip.AddrFrom4(address)
}

// ToAddr preserves IPv4-mapped addresses as IPv6.
func (m *IPv6Address) ToAddr() netip.Addr {
	var address [16]byte
	binary.BigEndian.PutUint64(address[:8], m.Hi())
	binary.BigEndian.PutUint64(address[8:], m.Lo())
	return netip.AddrFrom16(address)
}
