// Package unrdupshm builds unrdup module configurations in shared memory
// without cgo, and holds the services they are built from.
//
// A configuration holds the module header and its counters, the outer
// tunnel sources, the services with their peers, and per family the
// endpoints and the classifier that finds the endpoint an ICMP error
// quotes.
package unrdupshm

import (
	"net/netip"
)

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
