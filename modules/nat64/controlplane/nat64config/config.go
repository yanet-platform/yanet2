// Package nat64config holds the ordered translation settings shared by
// clients and the native configuration builder.
package nat64config

import "net/netip"

// Config contains the effective settings for one NAT64 instance.
type Config struct {
	// Prefixes are the 12-byte networks of the /96 prefixes, in the order
	// the mappings name them by.
	Prefixes [][12]byte
	Mappings []Mapping
	IPv4MTU  uint32
	IPv6MTU  uint32
	// DropUnknownPrefix drops an IPv6 packet whose unmapped source lies
	// in no prefix.
	DropUnknownPrefix bool
	// DropUnknownMapping drops a packet whose address no mapping holds.
	DropUnknownMapping bool
}

// Mapping maps an IPv4 address to an IPv6 one, synthesizing the other
// side's addresses in the prefix of its index.
type Mapping struct {
	IPv4        netip.Addr
	IPv6        netip.Addr
	PrefixIndex uint32
}
