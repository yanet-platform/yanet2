package neigh

import (
	"github.com/vishvananda/netlink"
)

// NeighbourState is a type wrapper for Neighbor Cache Entry State.
//
// Used to provide state's string representation.
type NeighbourState int

// NeighbourStatePermanent represents a permanent (static) neighbour.
const NeighbourStatePermanent = NeighbourState(netlink.NUD_PERMANENT)

// UsableForHost reports whether a neighbour can forward direct traffic.
// A failed or incomplete neighbour can still carry a stale MAC address.
func (m NeighbourState) UsableForHost() bool {
	switch m {
	case netlink.NUD_REACHABLE, netlink.NUD_STALE, netlink.NUD_DELAY, netlink.NUD_PROBE, netlink.NUD_PERMANENT:
		return true
	default:
		return false
	}
}

// String returns string representation of this state.
func (m NeighbourState) String() string {
	switch m {
	case netlink.NUD_NONE:
		return "NONE"
	case netlink.NUD_INCOMPLETE:
		return "INCOMPLETE"
	case netlink.NUD_REACHABLE:
		return "REACHABLE"
	case netlink.NUD_STALE:
		return "STALE"
	case netlink.NUD_DELAY:
		return "DELAY"
	case netlink.NUD_PROBE:
		return "PROBE"
	case netlink.NUD_FAILED:
		return "FAILED"
	case netlink.NUD_NOARP:
		return "NOARP"
	case netlink.NUD_PERMANENT:
		return "PERMANENT"
	default:
		return "UNKNOWN"
	}
}
