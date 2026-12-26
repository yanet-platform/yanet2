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

// Endpoint is a served transport endpoint. Its port is in host byte order.
type Endpoint struct {
	Port uint16
	// Proto is the IP protocol number of the transport.
	Proto uint8
}

// Service is a VIP whose ICMP errors are cloned to its peers when they
// quote one of its endpoints.
type Service struct {
	VIP       netip.Addr
	Peers     []netip.Addr
	Endpoints []Endpoint
}
