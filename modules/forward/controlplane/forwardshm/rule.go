// Package forwardshm builds forward module configurations in shared memory
// without cgo: the module header, the per-rule targets and counters, the
// device links, and the shared core classifier with the l2, IPv4 and IPv6
// filters the dataplane matches packets through. It holds the rules the
// configurations are built from.
package forwardshm

import (
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
)

// ForwardMode defines the forwarding direction.
type ForwardMode int

const (
	ModeNone ForwardMode = 0
	ModeIn   ForwardMode = 1
	ModeOut  ForwardMode = 2
)

// ForwardRule describes a single forwarding rule in Go types.
type ForwardRule struct {
	// Target is the forwarding target device name.
	Target string
	// Mode selects how matched packets are handled.
	Mode ForwardMode
	// Counter is the counter name for traffic accounting.
	Counter string
	// Devices is the device match set.
	Devices filter.Devices
	// VlanRanges is the VLAN range match set.
	VlanRanges filter.VlanRanges
	// Src4s is the contiguous IPv4 source match set.
	Src4s []xnetip.Contiguous[xnetip.Network4]
	// Dst4s is the contiguous IPv4 destination match set.
	Dst4s []xnetip.Contiguous[xnetip.Network4]
	// Src6s is the bi-contiguous IPv6 source match set.
	Src6s []xnetip.BiContiguous
	// Dst6s is the bi-contiguous IPv6 destination match set.
	Dst6s []xnetip.BiContiguous
}
