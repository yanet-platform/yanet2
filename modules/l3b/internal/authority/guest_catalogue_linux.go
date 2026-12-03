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

// PublishInitialCatalogue accepts a fresh one- or two-participant instance:
// a second participant has to be proven by the launch roster.
// On failure discard the instance; never retry partial claims or recycle IDs.
func (m *InstanceParticipant) PublishInitialCatalogue(slot uint32, epoch, incarnation uint64) (CatalogueHeader, error) {
	s := m.state
	if s == nil {
		return CatalogueHeader{}, errors.New("missing l3b participant")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.view.layout == nil || s.slot != nil {
		return CatalogueHeader{}, errors.New("l3b participant unavailable")
	}
	var pins runtime.Pinner
	pins.Pin(&s.view)
	pins.Pin(&s.profile.native)
	pins.Pin(&s.profile.blocks[0])
	defer pins.Unpin()
	var ref C.struct_l3b_allocation_ref
	if !C.l3b_publish_single_participant(&s.view, &s.profile.native, &s.profile.blocks[0], C.uint32_t(slot), C.uint64_t(epoch), C.uint64_t(incarnation), &ref) {
		return CatalogueHeader{}, errors.New("initial l3b catalogue publication refused")
	}
	return CatalogueHeader{s, uint64(ref.location), uint64(ref.identity), 0}, nil
}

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
