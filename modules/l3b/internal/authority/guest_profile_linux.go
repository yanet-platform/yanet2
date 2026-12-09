package authority

/*
#cgo CFLAGS: -I../../../../
#include "modules/l3b/dataplane/l3b_guest_profile.h"
*/
import "C"

// GuestInstanceEnv carries the instance number over the local launch path.
const GuestInstanceEnv = C.L3B_GUEST_INSTANCE_ENV

// GuestEpoch is the only admission epoch used by the guest bootstrap profile.
const GuestEpoch uint64 = C.L3B_GUEST_EPOCH

const (
	GuestControlplaneSlot = C.L3B_GUEST_CONTROLPLANE_SLOT
	GuestDataplaneSlot    = C.L3B_GUEST_DATAPLANE_SLOT
)

// NewGuestProfile derives the bootstrap layout at each participant.
//
// shortcut: only the empty bootstrap catalogue fits; deployed publication
// needs a profile with space for live inventory and sessions.
func NewGuestProfile(instance uint64) (*InstanceProfile, error) {
	var blocks [C.L3B_GUEST_BLOCKS]uint64
	for index := range blocks {
		blocks[index] = C.L3B_GUEST_BLOCK_BYTES
	}
	return NewInstanceProfile(instance, C.L3B_GUEST_PARTICIPANTS, C.L3B_GUEST_GUARDS, C.L3B_GUEST_CLAIMS_PER_PARTICIPANT, blocks[:])
}
