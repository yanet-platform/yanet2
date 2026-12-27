package commonfb

import "github.com/yanet-platform/xnetip"

// NewMACAddressEUI48 packs six octets in network order.
func NewMACAddressEUI48(address [6]byte) *MACAddressT {
	return &MACAddressT{Addr: xnetip.MacAddrFrom6(address).Uint64()}
}

// EUI48 extracts the address after validation of the upper bits.
func (m *MACAddress) EUI48() [6]byte {
	address, _ := xnetip.MacAddrFromUint64(m.Addr())
	return address.As6()
}
