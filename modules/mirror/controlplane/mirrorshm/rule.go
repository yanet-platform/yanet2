// Package mirrorshm builds mirror module configurations in shared memory
// without cgo: the module header, the per-rule targets and counters, the
// device links, and the l2, IPv4 and IPv6 classifiers the dataplane matches
// packets through. It holds the rules the configurations are built from.
package mirrorshm

import (
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
)

// MirrorMode defines the mirroring direction.
type MirrorMode int

const (
	ModeNone MirrorMode = 0
	ModeIn   MirrorMode = 1
	ModeOut  MirrorMode = 2
)

// MirrorRule matches a packet by its device and VLAN sets, an empty one
// matching any, and by both network sides of the packet's family; a rule
// without networks matches by device and VLAN alone.
type MirrorRule struct {
	// Target names the device the in and out modes send a copy to.
	Target string
	Mode   MirrorMode
	// Counter names the counter of the packets the rule matches.
	Counter    string
	Devices    filter.Devices
	VlanRanges filter.VlanRanges
	Src4s      []xnetip.Contiguous[xnetip.Network4]
	Dst4s      []xnetip.Contiguous[xnetip.Network4]
	Src6s      []xnetip.BiContiguous
	Dst6s      []xnetip.BiContiguous
}
