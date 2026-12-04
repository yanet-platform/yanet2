//go:build linux && (amd64 || arm64)

// Package l3bobjectshm builds l3b services and session tables in shared memory.
package l3bobjectshm

import (
	"net/netip"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// IPFamily selects the address family of a real server tunnel.
type IPFamily uint32

const (
	// IPv4 selects an IPv4 outer tunnel header.
	IPv4 IPFamily = IPFamily(layout.L3bIp4)
	// IPv6 selects an IPv6 outer tunnel header.
	IPv6 IPFamily = IPFamily(layout.L3bIp6)
)

// RealServer describes a single backend reachable through an IP-in-IP tunnel.
type RealServer struct {
	Type               IPFamily
	DestinationAddress netip.Addr
	SourceNet          xnetip.Network
}

// SourceFilterRule describes the source-side match criteria of a service.
type SourceFilterRule struct {
	Net6s      []xnetip.BiContiguous
	Net4s      []xnetip.Contiguous[xnetip.Network4]
	PortRanges filter.PortRanges
}

// VirtualServiceConfig is the control-plane descriptor used to create a
// virtual service.
type VirtualServiceConfig struct {
	SourceFilterRules []SourceFilterRule
	RealServers       []RealServer
	HashMask          uint32
	IndexMask         uint32
	RingCapacity      uint32
	// Scheduling mode bits; counter-driven mode selects one-packet
	// scheduling from the module link's per-worker packet counter.
	SchedulerFlags uint32
	// Service behavior flags; MSS clamping limits SYN packets, and
	// source-address balancing keeps the client's ports out of the session
	// identity.
	Flags uint32
	// Outer-header DSCP marking, (dscp << 2) | mode; zero inherits the
	// inner DSCP.
	DSCPFlags uint32
	// Session lifetime policy in seconds; zero fields select the
	// defaults.
	SessionTimeouts SessionTimeouts
}

// SessionTimeouts is the session lifetime policy of a service. A record's
// deadline follows the packet that touched it last: TCP by its flags, UDP
// its own value, everything else the catch-all.
type SessionTimeouts struct {
	TCP       uint32
	TCPSyn    uint32
	TCPSynAck uint32
	TCPFin    uint32
	UDP       uint32
	Other     uint32
}

// VirtualServiceObjectType is the registered shared-memory object type of a
// virtual service.
const VirtualServiceObjectType = "l3b_virtual_service"

// SessionTableObjectType is the registered shared-memory object type of a
// virtual service's session table.
const SessionTableObjectType = "l3b_session_table"

// FixMSS is the service flag clamping the TCP MSS option of SYN packets.
const FixMSS = uint32(layout.L3bFlagFixMss)

// PureL3 is the service flag keeping the client's ports out of the session
// identity: every flow of one source address shares a single pin.
const PureL3 = uint32(layout.L3bFlagPureL3)

// DSCP marking modes combined with a 6-bit DSCP value into the outer-header marking flags.
const (
	// DSCPMarkNever inherits the inner DSCP into the outer header.
	DSCPMarkNever = uint32(layout.L3bDscpMarkNever)
	// DSCPMark marks the outer header only when the DSCP is zero.
	DSCPMark = uint32(layout.L3bDscpMark)
	// DSCPMarkAlways marks the outer header unconditionally.
	DSCPMarkAlways = uint32(layout.L3bDscpMarkAlways)
)

// DSCPFlagsOf packs a 6-bit DSCP value with a marking mode.
func DSCPFlagsOf(mode uint32, dscp uint8) uint32 {
	return mode | (uint32(dscp) << 2 & 0xFC)
}

// SchedulerCounter is the scheduling mode selecting one-packet scheduling:
// the ring slot derives from the module link's per-worker packet counter
// instead of the packet hash.
const SchedulerCounter = uint32(layout.L3bSchedulerCounter)

// Session is a live client pin and its deadline in dataplane time.
type Session struct {
	// SourceAddress is the client flow's source address.
	SourceAddress netip.Addr
	// SourcePort is the client flow's source port.
	SourcePort uint16
	// RealAddress is the destination address of the pinned real server.
	RealAddress netip.Addr
	// ExpiresAt is the record's absolute deadline in nanoseconds since
	// the epoch.
	ExpiresAt uint64
}
