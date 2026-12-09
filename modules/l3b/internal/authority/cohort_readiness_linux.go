package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_instance.h"
#include "modules/l3b/dataplane/l3b_publisher_v2_ready.h"

// Claim block 7 for the dataplane participant of this launch.
//
// The roster is a block at its base offset, taken by the dataplane slot through
// the existing claim path; the header keeps the allocation prefix that claim
// writes.
static bool go_publisher_v2_roster_claim(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	uint32_t workers
) {
	return l3b_publisher_v2_roster_claim(
		       view, profile, blocks, slot, epoch, incarnation, workers
	       ) != NULL;
}

static bool go_slot_enrolled(
	const struct l3b_instance_view *view, size_t slot, uint64_t epoch
) {
	if (view == NULL || view->layout == NULL || slot >= view->slot_count ||
	    epoch == 0) {
		return false;
	}
	return __atomic_load_n(
		       &view->slots[slot].incarnation, __ATOMIC_SEQ_CST
	       ) != 0 &&
	       __atomic_load_n(
		       &view->slots[slot].held_epoch, __ATOMIC_SEQ_CST
	       ) == epoch &&
	       l3b_gate_open_epoch(&view->authority->gate) == epoch;
}
// Whether the exact participant's composed workers all entered their loops.
//
// The roster rows are written by the workers themselves, so the check reads the
// composition the dataplane claimed and requires every row of it, for the exact
// epoch and incarnation, with none drained. A row is never inferred from a
// process: the worker that owns it wrote it.
static bool go_slot_ready(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t offset,
	uint64_t extent,
	uint64_t mapping_bytes,
	size_t slot,
	uint64_t epoch
) {
	// The block offset, the block extent and the mapping boundary are three
	// different numbers: the offset is absolute, the extent is the block's own
	// size, and only their sum is compared with the mapping.
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 ||
	    slot >= view->slot_count || extent == 0 ||
	    offset > mapping_bytes || extent > mapping_bytes - offset ||
	    extent < sizeof(struct l3b_publisher_v2_roster_header)) {
		return false;
	}
	const uint64_t held_epoch =
		__atomic_load_n(&view->slots[slot].held_epoch, __ATOMIC_SEQ_CST);
	const uint64_t incarnation =
		__atomic_load_n(&view->slots[slot].incarnation, __ATOMIC_SEQ_CST);
	if (held_epoch != epoch || incarnation == 0 ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch) {
		return false;
	}
	const struct l3b_publisher_v2_roster *roster = (const void *)(
		(const char *)view->layout + offset
	);
	// The block has to be the permanent claim of the dataplane slot for this
	// incarnation, not merely a header that names it.
	if (l3b_instance_profile_attach_pool(view->layout, profile, blocks)
			    .blocks == NULL ||
	    !l3b_publisher_v2_roster_bound(
		    roster, view, profile, blocks, epoch, incarnation
	    )) {
		return false;
	}

	return l3b_publisher_v2_roster_running(
		roster, extent, epoch, incarnation
	);
}

// Whether every composed worker of the exact launch recorded its own drain.
static bool go_slot_stopped(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t offset,
	uint64_t extent,
	uint64_t mapping_bytes,
	size_t slot,
	uint64_t epoch,
	uint64_t assigned_incarnation
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 ||
	    slot >= view->slot_count || assigned_incarnation == 0 ||
	    extent == 0 || offset > mapping_bytes ||
	    extent > mapping_bytes - offset ||
	    extent < sizeof(struct l3b_publisher_v2_roster_header)) {
		return false;
	}
	const struct l3b_publisher_v2_roster *roster = (const void *)(
		(const char *)view->layout + offset
	);
	// The slot value is cleared only partially by Leave and is not an
	// assignment, so the stop is compared with the owner's own assignment and
	// the exact epoch, never with whatever the slot still holds. The block has
	// to be that launch's claim, so a header alone is not a stop.
	if (!l3b_publisher_v2_roster_bound(
		    roster, view, profile, blocks, epoch, assigned_incarnation
	    )) {
		return false;
	}

	return l3b_publisher_v2_roster_drained(
		roster, extent, epoch, assigned_incarnation
	);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"time"
)

// CohortReadinessTimeout bounds how long the supervisor waits for a participant
// to enroll before it refuses to complete the cohort.
const CohortReadinessTimeout = 5 * time.Second

// cohortReadinessPoll is how often the shared slot is read while waiting.
const cohortReadinessPoll = 10 * time.Millisecond

// WaitEnrolled waits until the slot is enrolled in the exact epoch.
//
// The cohort has to be complete before the writer admits: the control plane opens
// its domain only when the reader already holds its slot, so a cohort that is
// admitted and then found incomplete is never a valid state.
func (m *InstanceOwner) WaitEnrolled(slot int, epoch uint64, timeout time.Duration) error {
	if m.state == nil || m.state.file == nil {
		return errors.New("l3b instance owner is not open")
	}
	if slot < 0 || slot >= len(m.state.incarnations) {
		return fmt.Errorf("l3b slot %d is not part of this instance", slot)
	}
	deadline := time.Now().Add(timeout)
	for {
		if bool(C.go_slot_enrolled(
			&m.state.native.view, C.size_t(slot), C.uint64_t(epoch),
		)) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(
				"l3b slot %d is not enrolled in epoch %d", slot, epoch,
			)
		}
		time.Sleep(cohortReadinessPoll)
	}
}

// ParticipantEnrolled reports whether the slot holds its enrollment in the exact
// epoch, as seen from this participant's own mapping.
func (m *InstanceParticipant) ParticipantEnrolled(slot uint32, epoch uint64) bool {
	state := m.state
	if state == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()

	return bool(C.go_slot_enrolled(
		&state.view, C.size_t(slot), C.uint64_t(epoch),
	))
}

// WaitReady waits until the slot's participant published that its worker path
// started in the exact epoch.
//
// Enrollment alone is not readiness: the word is written by the dataplane after
// a successful start and never on the init/start failure path, so the writer that
// waits for it cannot open the domain for a participant that is only registered.
func (m *InstanceOwner) WaitReady(slot int, epoch uint64, timeout time.Duration) error {
	if m.state == nil || m.state.file == nil {
		return errors.New("l3b instance owner is not open")
	}
	if slot < 0 || slot >= len(m.state.incarnations) {
		return fmt.Errorf("l3b slot %d is not part of this instance", slot)
	}
	var pins runtime.Pinner
	pins.Pin(&m.state.native.view)
	defer pins.Unpin()
	deadline := time.Now().Add(timeout)
	for {
		if bool(C.go_slot_ready(
			&m.state.native.view,
			&m.state.profile.native,
			&m.state.profile.blocks[0],
			C.uint64_t(m.state.readyOffset),
			C.uint64_t(m.state.readyExtent),
			C.uint64_t(m.state.bytes),
			C.size_t(slot),
			C.uint64_t(epoch),
		)) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(
				"l3b slot %d is not ready in epoch %d", slot, epoch,
			)
		}
		time.Sleep(cohortReadinessPoll)
	}
}

// ParticipantReady reports whether the slot published its started worker path in
// the exact epoch, as seen from this participant's own mapping.
func (m *InstanceParticipant) ParticipantReady(slot uint32, epoch uint64) bool {
	state := m.state
	if state == nil || state.profile == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()

	return bool(C.go_slot_ready(
		&state.view,
		&state.profile.native,
		&state.profile.blocks[0],
		C.uint64_t(state.readyOffset),
		C.uint64_t(state.readyExtent),
		C.uint64_t(state.mappingBytes),
		C.size_t(slot),
		C.uint64_t(epoch),
	))
}

// ClaimPublisherV2Roster claims the block-7 roster as the dataplane participant.
//
// It is the same claim the dataplane process performs, so a test that stands in
// for the dataplane prepares the block exactly as the real participant does.
func (m *InstanceParticipant) ClaimPublisherV2Roster(epoch uint64, workers uint32) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.slot == nil || state.profile == nil ||
		state.slotIndex != uint32(PublisherV2DataplaneSlot) ||
		state.incarnation == 0 || workers == 0 {
		return ErrJournalUnbound
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	defer pins.Unpin()
	if !bool(C.go_publisher_v2_roster_claim(
		&state.view,
		&state.profile.native,
		&state.profile.blocks[0],
		C.size_t(state.slotIndex),
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
		C.uint32_t(workers),
	)) {
		return ErrJournalRefused
	}

	return nil
}

// ParticipantStopped reports whether the slot's participant recorded that its
// workers were joined, with the exact incarnation it was launched as.
//
// It is read from the owner's own mapping after the processes exited, so a
// vanished process is not taken for a normal stop: only the word the dataplane
// writes after dataplane_stop counts.
func (m *InstanceOwner) ParticipantStopped(slot int, epoch uint64) bool {
	if m.state == nil || m.state.file == nil || slot < 0 ||
		slot >= len(m.state.incarnations) {
		return false
	}
	assigned := uint64(m.state.incarnations[slot])
	if assigned == 0 {
		return false
	}
	var pins runtime.Pinner
	pins.Pin(&m.state.native.view)
	defer pins.Unpin()

	return bool(C.go_slot_stopped(
		&m.state.native.view,
		&m.state.profile.native,
		&m.state.profile.blocks[0],
		C.uint64_t(m.state.readyOffset),
		C.uint64_t(m.state.readyExtent),
		C.uint64_t(m.state.bytes),
		C.size_t(slot),
		C.uint64_t(epoch),
		C.uint64_t(assigned),
	))
}
