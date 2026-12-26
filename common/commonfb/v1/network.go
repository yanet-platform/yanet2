package commonfb

import (
	"encoding/binary"
	"errors"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
)

func ipv4NetworkParts(network xnetip.Network4) (IPv4AddressT, IPv4AddressT) {
	address, mask := network.Addr().As4(), network.Mask().As4()
	return IPv4AddressT{Addr: binary.BigEndian.Uint32(address[:])},
		IPv4AddressT{Addr: binary.BigEndian.Uint32(mask[:])}
}

// NewIPv4Network builds an object from a normalized address and mask.
func NewIPv4Network(network xnetip.Network4) *IPv4NetworkT {
	address, mask := ipv4NetworkParts(network)
	return &IPv4NetworkT{Addr: &address, Mask: &mask}
}

// PutIPv4Network writes one inline network in an open table or vector.
func PutIPv4Network(builder *flatbuffers.Builder, network xnetip.Network4) {
	address, mask := ipv4NetworkParts(network)
	CreateIPv4Network(builder, address.Addr, mask.Addr)
}

func ipv6NetworkParts(network xnetip.Network6) (IPv6AddressT, IPv6AddressT) {
	address, mask := network.Addr().As16(), network.Mask().As16()
	return IPv6AddressT{Hi: binary.BigEndian.Uint64(address[:8]), Lo: binary.BigEndian.Uint64(address[8:])},
		IPv6AddressT{Hi: binary.BigEndian.Uint64(mask[:8]), Lo: binary.BigEndian.Uint64(mask[8:])}
}

// NewIPv6Network preserves both halves of an arbitrary IPv6 mask.
func NewIPv6Network(network xnetip.Network6) *IPv6NetworkT {
	address, mask := ipv6NetworkParts(network)
	return &IPv6NetworkT{Addr: &address, Mask: &mask}
}

// PutIPv6Network writes one inline network in an open table or vector.
func PutIPv6Network(builder *flatbuffers.Builder, network xnetip.Network6) {
	address, mask := ipv6NetworkParts(network)
	CreateIPv6Network(builder, address.Hi, address.Lo, mask.Hi, mask.Lo)
}

// ToContiguous masks host bits and enforces the IPv4 filter's mask class.
func (m *IPv4Network) ToContiguous() (xnetip.Contiguous[xnetip.Network4], error) {
	var address, mask [4]byte
	binary.BigEndian.PutUint32(address[:], m.Addr(nil).Addr())
	binary.BigEndian.PutUint32(mask[:], m.Mask(nil).Addr())
	network, err := xnetip.Network4From(netip.AddrFrom4(address), netip.AddrFrom4(mask))
	if err != nil {
		return xnetip.Contiguous[xnetip.Network4]{}, err
	}
	block, ok := xnetip.ContiguousFrom(network)
	if !ok {
		return block, errors.New("mask must be contiguous")
	}
	return block, nil
}

// ToBiContiguous accepts a separate prefix in each half of an IPv6 mask.
func (m *IPv6Network) ToBiContiguous() (xnetip.BiContiguous, error) {
	network, err := xnetip.Network6From(address6(m.Addr(nil)), address6(m.Mask(nil)))
	if err != nil {
		return xnetip.BiContiguous{}, err
	}
	block, ok := xnetip.BiContiguousFrom6(network)
	if !ok {
		return block, errors.New("mask must be bi-contiguous")
	}
	return block, nil
}

func address6(value *IPv6Address) netip.Addr {
	var data [16]byte
	binary.BigEndian.PutUint64(data[:8], value.Hi())
	binary.BigEndian.PutUint64(data[8:], value.Lo())
	return netip.AddrFrom16(data)
}
