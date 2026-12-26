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
	SourceOffset       uint8
	Port               *uint16
	Incarnation        [32]byte
	EligibleUntilMs    uint64
}

// SourceFilterRule admits client networks and destination service ports.
type SourceFilterRule struct {
	Net6s      []xnetip.BiContiguous
	Net4s      []xnetip.Contiguous[xnetip.Network4]
	PortRanges filter.PortRanges
}

// SessionTimeouts holds milliseconds. Resolved durations include explicit zero.
type SessionTimeouts struct {
	TCP, TCPSyn, TCPSynAck, TCPFin, UDP, Other uint32
	Resolved                                   bool
}

// VirtualServiceConfig is copied into an unpublished shared-memory service.
type VirtualServiceConfig struct {
	SourceFilterRules                 []SourceFilterRule
	RealServers                       []RealServer
	HashMask, IndexMask, RingCapacity uint32
	// SchedulerFlags selects the scheduling mode.
	SchedulerFlags uint32
	// Flags controls session lookup and persistence.
	Flags uint32
	// DSCPFlags holds the outer-header DSCP marking, (dscp << 2) | mode;
	// zero inherits the inner DSCP.
	DSCPFlags       uint32
	SessionTimeouts SessionTimeouts
}

// PureL3 excludes both ports from each transport's session key.
const PureL3 = uint32(layout.L3bFlagPureL3)

// UDPOps selects a real independently on each ordinary UDP packet.
const UDPOps = uint32(layout.L3bFlagUdpOps)

// GRE selects a four-byte GRE v0 tunnel instead of IPIP.
const GRE = uint32(layout.L3bFlagGre)

// DSCP marking modes combined with a 6-bit DSCP value into DSCPFlags.
const (
	// DSCPMarkNever inherits the inner DSCP into the outer header.
	DSCPMarkNever = uint32(layout.L3bDscpMarkNever)
	// DSCPMark marks the outer header only when the DSCP is zero.
	DSCPMark = uint32(layout.L3bDscpMark)
	// DSCPMarkAlways marks the outer header unconditionally.
	DSCPMarkAlways = uint32(layout.L3bDscpMarkAlways)
)

// SchedulerCounter selects the worker's WRR cursor for this VS.
const SchedulerCounter = uint32(layout.L3bSchedulerCounter)

// Session is an owned observation whose deadline uses the dataplane clock.
type Session struct {
	Transport       byte
	PortsPresent    bool
	VIPAddress      netip.Addr
	VIPPort         uint16
	RealPortPresent bool
	RealPort        uint16
	RealIncarnation [32]byte
	SourceAddress   netip.Addr
	SourcePort      uint16
	RealAddress     netip.Addr
	ExpiresAt       uint64
}
