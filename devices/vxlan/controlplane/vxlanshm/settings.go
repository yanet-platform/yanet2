//go:build linux && (amd64 || arm64)

package vxlanshm

import (
	"errors"
	"fmt"
	"net/netip"
)

// ErrInvalidDevice marks tunnel settings a vxlan device cannot carry.
var ErrInvalidDevice = errors.New("invalid vxlan device")

// Settings are the tunnel parameters copied verbatim into the shared-memory
// configuration.
//
// VNI and DstPort carry host-order values, the addresses are IPv4, and the
// MACs hold raw wire bytes, matching the device's shared-memory
// configuration.
type Settings struct {
	VNI     uint32
	DstPort uint16
	SrcMAC  [6]byte
	DstMAC  [6]byte
	SrcIP   netip.Addr
	DstIP   netip.Addr
}

// Check checks the tunnel parameters against what the device's
// shared-memory configuration and the dataplane can carry.
func (m Settings) Check() error {
	if m.VNI > 0xFFFFFF {
		return fmt.Errorf("%w: vni %d exceeds the 24-bit limit", ErrInvalidDevice, m.VNI)
	}
	if m.DstPort == 0 {
		return fmt.Errorf("%w: destination port must not be zero", ErrInvalidDevice)
	}
	if !m.SrcIP.IsValid() || !m.SrcIP.Is4() {
		return fmt.Errorf("%w: source ip %q must be an IPv4 address", ErrInvalidDevice, m.SrcIP)
	}
	if !m.DstIP.IsValid() || !m.DstIP.Is4() {
		return fmt.Errorf("%w: destination ip %q must be an IPv4 address", ErrInvalidDevice, m.DstIP)
	}
	return nil
}
