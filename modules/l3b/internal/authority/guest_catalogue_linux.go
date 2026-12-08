package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "guest_catalogue.h"
*/
import "C"

import (
	"errors"
	"runtime"
)

// PublishGuestCatalogue installs and reads back the empty startup catalogue.
//
// The guest owner must discard the whole instance on failure, not retry on the
// same backing. The checked attachment and enrollment stay live throughout the
// guarded readback.
func (m *InstanceParticipant) PublishGuestCatalogue() error {
	state := m.state
	if state == nil {
		return errors.New("l3b guest catalogue participant is not enrolled")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.slot == nil {
		return errors.New("l3b guest catalogue participant is not enrolled")
	}
	profile := state.profile
	if len(profile.blocks) != C.L3B_GUEST_BLOCKS {
		return errors.New("l3b guest catalogue has no attached profile")
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	if !C.l3b_guest_catalogue_publish(
		&state.view, state.slot, &profile.native, &profile.blocks[0], C.uint64_t(state.incarnation),
	) {
		return errors.New("l3b guest catalogue publication refused")
	}
	return nil
}
