// Package unrdupconfig holds the normalized services shared by the wire
// decoder and the native configuration builder.
package unrdupconfig

import (
	"net/netip"

	"github.com/yanet-platform/xnetip"
)

// Config contains the tunnel sources and services published together.
// A zero network means the family has no peers to reach.
type Config struct {
	SourceV4 xnetip.Network4
	SourceV6 xnetip.Network6
	Services []Service
}

// Endpoint is a served transport endpoint; its port is in host byte order.
type Endpoint struct {
	Port uint16
	// Proto is the IP protocol number of the transport.
	Proto         uint8
	VSIncarnation [32]byte
}

// Service is a VIP whose ICMP errors are cloned to its peers when they
// quote one of its endpoints.
type Service struct {
	Incarnation       [32]byte
	ModuleIncarnation [32]byte
	VIP               netip.Addr
	Peers             []netip.Addr
	Locals            []netip.Addr
	Ingress           string
	FanoutRate        uint32
	FanoutBurst       uint32
	Endpoints         []Endpoint
}

// ValidSource excludes multicast and limited broadcast even for dormant families.
func ValidSource(addr netip.Addr) bool {
	return addr.IsValid() && addr.Zone() == "" && !addr.IsUnspecified() && !addr.Is4In6() && !addr.IsMulticast() && (!addr.Is4() || addr.As4()[0] != 0 && addr.As4() != [4]byte{255, 255, 255, 255})
}
