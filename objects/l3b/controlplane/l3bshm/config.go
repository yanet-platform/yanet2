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
	SchedulerFlags, Flags, DSCPFlags  uint32
	SessionTimeouts                   SessionTimeouts
}

// Session is an owned observation whose deadline uses the dataplane clock.
type Session struct {
	SourceAddress netip.Addr
	SourcePort    uint16
	RealAddress   netip.Addr
	ExpiresAt     uint64
}
