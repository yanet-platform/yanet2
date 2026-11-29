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

// ForwardRule matches a packet by its device and VLAN sets, an empty one
// matching any, and by both network sides of the packet's family; a rule
// without networks matches by device and VLAN alone.
type ForwardRule struct {
	// Target names the device the in and out modes send a packet to.
	Target string
	Mode   ForwardMode
	// Counter names the counter of the packets the rule matches.
	Counter    string
	Devices    filter.Devices
	VlanRanges filter.VlanRanges
	Src4s      []xnetip.Contiguous[xnetip.Network4]
	Dst4s      []xnetip.Contiguous[xnetip.Network4]
	Src6s      []xnetip.BiContiguous
	Dst6s      []xnetip.BiContiguous
}
