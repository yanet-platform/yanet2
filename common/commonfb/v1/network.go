package commonfb

import (
	"errors"

	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/xnetip"
)

// NewIPv4Network builds an object from a normalized address and mask.
func NewIPv4Network(network xnetip.Network4) *IPv4NetworkT {
	return &IPv4NetworkT{
		Addr: NewIPv4Address(network.Addr().As4()),
		Mask: NewIPv4Address(network.Mask().As4()),
	}
}

// PutIPv4Network writes one inline network in an open table or vector.
func PutIPv4Network(builder *flatbuffers.Builder, network xnetip.Network4) {
	address := NewIPv4Address(network.Addr().As4())
	mask := NewIPv4Address(network.Mask().As4())
	CreateIPv4Network(builder, address.Addr, mask.Addr)
}

// NewIPv6Network preserves both halves of an arbitrary IPv6 mask.
func NewIPv6Network(network xnetip.Network6) *IPv6NetworkT {
	return &IPv6NetworkT{
		Addr: NewIPv6Address(network.Addr().As16()),
		Mask: NewIPv6Address(network.Mask().As16()),
	}
}

// PutIPv6Network writes one inline network in an open table or vector.
func PutIPv6Network(builder *flatbuffers.Builder, network xnetip.Network6) {
	address := NewIPv6Address(network.Addr().As16())
	mask := NewIPv6Address(network.Mask().As16())
	CreateIPv6Network(builder, address.Hi, address.Lo, mask.Hi, mask.Lo)
}

// ToContiguous masks host bits and enforces the IPv4 filter's mask class.
func (m *IPv4Network) ToContiguous() (xnetip.Contiguous[xnetip.Network4], error) {
	network, err := xnetip.Network4From(m.Addr(nil).ToAddr(), m.Mask(nil).ToAddr())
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
	network, err := xnetip.Network6From(m.Addr(nil).ToAddr(), m.Mask(nil).ToAddr())
	if err != nil {
		return xnetip.BiContiguous{}, err
	}
	block, ok := xnetip.BiContiguousFrom6(network)
	if !ok {
		return block, errors.New("mask must be bi-contiguous")
	}
	return block, nil
}

// NewIPNetwork preserves the family and mask of a tunnel's source network.
func NewIPNetwork(network xnetip.Network) *IPNetworkT {
	if ipv4, ok := network.IPv4(); ok {
		return &IPNetworkT{V4: NewIPv4Network(ipv4)}
	}
	ipv6, _ := network.IPv6()
	return &IPNetworkT{V6: NewIPv6Network(ipv6)}
}

// ToNetwork requires one address family and normalizes arbitrary masks.
func (m *IPNetwork) ToNetwork() (xnetip.Network, error) {
	if m == nil {
		return xnetip.Network{}, errors.New("missing IP network")
	}
	ipv4, ipv6 := m.V4(nil), m.V6(nil)
	switch {
	case ipv4 != nil && ipv6 == nil:
		return xnetip.NetworkFrom(ipv4.Addr(nil).ToAddr(), ipv4.Mask(nil).ToAddr())
	case ipv6 != nil && ipv4 == nil:
		return xnetip.NetworkFrom(ipv6.Addr(nil).ToAddr(), ipv6.Mask(nil).ToAddr())
	default:
		return xnetip.Network{}, errors.New("expected exactly one IP network family")
	}
}
