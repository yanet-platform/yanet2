//go:build linux && (amd64 || arm64)

package l3bshm

import (
	"net/netip"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// IPFamily selects the real server's outer tunnel family.
type IPFamily uint32

const (
	IPv4                     IPFamily = IPFamily(layout.L3bIp4)
	IPv6                     IPFamily = IPFamily(layout.L3bIp6)
	VirtualServiceObjectType          = "l3b_virtual_service"
	SessionTableObjectType            = "l3b_session_table"
)

// RealServer describes one tunnel endpoint, including non-prefix source masks.
type RealServer struct {
	Type               IPFamily
	DestinationAddress netip.Addr
	SourceNet          xnetip.Network
}

// SourceFilterRule admits client networks and destination service ports.
type SourceFilterRule struct {
	Net6s      []xnetip.BiContiguous
	Net4s      []xnetip.Contiguous[xnetip.Network4]
	PortRanges filter.PortRanges
}

// SessionTimeouts holds seconds; each zero field independently selects 60.
type SessionTimeouts struct {
	TCP, TCPSyn, TCPSynAck, TCPFin, UDP, Other uint32
}

// VirtualServiceConfig is copied into an unpublished shared-memory service.
type VirtualServiceConfig struct {
	SourceFilterRules                 []SourceFilterRule
	RealServers                       []RealServer
	HashMask, IndexMask, RingCapacity uint32
	// SchedulerFlags selects the scheduling mode; SchedulerCounter takes
	// the ring slot from the module link's packet counter.
	SchedulerFlags uint32
	// Flags holds the service behavior flags; FixMSS and PureL3.
	Flags uint32
	// DSCPFlags holds the outer-header DSCP marking, (dscp << 2) | mode;
	// zero inherits the inner DSCP.
	DSCPFlags       uint32
	SessionTimeouts SessionTimeouts
}

// FixMSS is the service flag clamping the TCP MSS option of SYN packets.
const FixMSS = uint32(layout.L3bFlagFixMss)

// PureL3 is the service flag keeping the client's ports out of the session
// identity: every flow of one source address shares a single pin.
const PureL3 = uint32(layout.L3bFlagPureL3)

// DSCP marking modes combined with a 6-bit DSCP value into DSCPFlags.
const (
	// DSCPMarkNever inherits the inner DSCP into the outer header.
	DSCPMarkNever = uint32(layout.L3bDscpMarkNever)
	// DSCPMark marks the outer header only when the DSCP is zero.
	DSCPMark = uint32(layout.L3bDscpMark)
	// DSCPMarkAlways marks the outer header unconditionally.
	DSCPMarkAlways = uint32(layout.L3bDscpMarkAlways)
)

// SchedulerCounter is the scheduling mode taking the ring slot from the
// module link's per-worker packet counter instead of the packet hash.
const SchedulerCounter = uint32(layout.L3bSchedulerCounter)

// Session is an owned observation whose deadline uses the dataplane clock.
type Session struct {
	SourceAddress netip.Addr
	SourcePort    uint16
	RealAddress   netip.Addr
	ExpiresAt     uint64
}
