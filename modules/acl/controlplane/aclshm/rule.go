// Package aclshm builds ACL module configurations in shared memory without
// cgo: the module header, the per-rule targets and counters, the device
// and fwstate map links, and the classifiers and filters of the l2, IPv4
// and IPv6 paths the dataplane matches packets through. It holds the rules
// the configurations are built from.
package aclshm

import (
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
)

// The action kinds of a rule.
const (
	ActionAllow = iota
	ActionDeny
	ActionCount
	ActionCheckState
	ActionCreateState
	ActionLog
)

// ACLAction is a single action applied to a matched packet.
type ACLAction struct {
	Kind uint32
}

// TransportProtocol identifies the header condition an L4 alternative tests.
type TransportProtocol uint8

const (
	TransportUnspecified TransportProtocol = iota
	TransportTCP
	TransportUDP
	TransportICMPv4
	TransportICMPv6
)

// TCPFlags contains the required values and the bits participating in a match.
type TCPFlags struct {
	Value uint8
	Mask  uint8
}

// Transport is one typed L4 alternative.
//
// A nil ICMPTypes slice accepts every type, while a non-nil empty slice accepts
// no type. TCP flags use Mask to distinguish an omitted flag from false.
type Transport struct {
	Protocol  TransportProtocol
	TCPFlags  TCPFlags
	ICMPTypes []uint32
}

// ACLRule describes a single ACL rule composed of match criteria and actions.
type ACLRule struct {
	// Actions is the ordered action list, the last one terminal.
	Actions []ACLAction
	// Counter is the counter name for traffic accounting.
	Counter string
	// Devices is the device match set.
	Devices filter.Devices
	// Src4s is the contiguous IPv4 source match set.
	Src4s []xnetip.Contiguous[xnetip.Network4]
	// Dst4s is the contiguous IPv4 destination match set.
	Dst4s []xnetip.Contiguous[xnetip.Network4]
	// Src6s is the bi-contiguous IPv6 source match set.
	Src6s []xnetip.BiContiguous
	// Dst6s is the bi-contiguous IPv6 destination match set.
	Dst6s []xnetip.BiContiguous
	// Transports holds the typed L4 alternatives.
	Transports []Transport
	Kind       RuleKind
	// ProtoRanges is the L3 set of IP protocol numbers (0..255).
	ProtoRanges filter.ProtoRanges
	// SrcPortRanges is the source port range match set.
	SrcPortRanges filter.PortRanges
	// DstPortRanges is the destination port range match set.
	DstPortRanges filter.PortRanges
	// Fragment is the fragmentation attribute to match.
	Fragment filter.Fragment
}

// ConfigInfo holds metadata about a compiled ACL configuration.
type ConfigInfo struct {
	CompilationTimeNs      uint64
	FilterRuleCountL2      uint64
	FilterRuleCountIp4     uint64
	FilterRuleCountIp4Tcp  uint64
	FilterRuleCountIp4Udp  uint64
	FilterRuleCountIp4Icmp uint64
	FilterRuleCountIp6     uint64
	FilterRuleCountIp6Tcp  uint64
	FilterRuleCountIp6Udp  uint64
	FilterRuleCountIp6Icmp uint64
}
