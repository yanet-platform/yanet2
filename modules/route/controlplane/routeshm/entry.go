//go:build linux && (amd64 || arm64)

package routeshm

import (
	"net"
	"net/netip"
)

// The address family of an entry read back, by its IP version.
const (
	AddressFamilyIPv4 = 4
	AddressFamilyIPv6 = 6
)

// FIBNexthop represents a single ECMP nexthop in the FIB.
type FIBNexthop struct {
	DstMAC net.HardwareAddr
	SrcMAC net.HardwareAddr
	Device string

	// Counter is the per-nexthop dataplane counter name.
	//
	// Empty means no name was read, ordinarily because the nexthop isn't
	// individually counted.
	Counter string
}

// FIBEntry represents a single FIB prefix with its nexthops.
type FIBEntry struct {
	AddressFamily uint8
	PrefixFrom    netip.Addr
	PrefixTo      netip.Addr
	Nexthops      []FIBNexthop
}

// FIBHost is a directly connected address read from a published table.
type FIBHost struct {
	Address netip.Addr
	Nexthop FIBNexthop
}

// FIB holds the ordinary ranges and host overrides of one generation.
type FIB struct {
	Entries []FIBEntry
	Hosts   []FIBHost
}
