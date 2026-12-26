package commonfb

import (
	"encoding/binary"
	"fmt"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"
)

// NewIPAddressFromAddr preserves the address family in an object for packing.
func NewIPAddressFromAddr(address netip.Addr) *IPAddressT {
	return &IPAddressT{Addr: address.AsSlice()}
}

// PutIPAddress writes an unzoned address in network byte order.
func PutIPAddress(builder *flatbuffers.Builder, address netip.Addr) flatbuffers.UOffsetT {
	octets := builder.CreateByteVector(address.AsSlice())
	IPAddressStart(builder)
	IPAddressAddAddr(builder, octets)
	return IPAddressEnd(builder)
}

// ToAddr preserves the wire family, including IPv4-mapped IPv6 addresses.
func (m *IPAddress) ToAddr() (netip.Addr, error) {
	if m == nil {
		return netip.Addr{}, fmt.Errorf("IP address is required")
	}
	address, ok := netip.AddrFromSlice(m.AddrBytes())
	if !ok {
		return netip.Addr{}, fmt.Errorf("invalid IP address length: %d", m.AddrLength())
	}
	return address, nil
}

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
