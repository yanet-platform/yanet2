package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "writer_domain.h"

// Whether this exact participant still holds its enrollment, under the caller's
// lock. The gate is not consulted: a stop may run after the gate closed.
static bool
go_participant_holds(
	const struct l3b_instance_view *view, size_t slot, uint64_t epoch,
	uint64_t incarnation
) {
	if (view == NULL || view->layout == NULL || slot >= view->slot_count ||
	    epoch == 0 || incarnation == 0) {
		return false;
	}
	return __atomic_load_n(
		       &view->slots[slot].incarnation, __ATOMIC_SEQ_CST
	       ) == incarnation &&
	       __atomic_load_n(
		       &view->slots[slot].held_epoch, __ATOMIC_SEQ_CST
	       ) == epoch;
}

// Whether the control plane left a closed writer domain behind.
//
// The slot is not required to still hold the epoch: a normal close releases the
// enrollment after the word is confirmed zero, so the proof is the word itself
// plus the permanent claim of this assignment. An unknown word is not a close.
static bool
go_writer_closed(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 || incarnation == 0 ||
	    profile->blocks != L3B_WRITER_DOMAIN_BLOCKS ||
	    profile->claims_per_participant != L3B_WRITER_DOMAIN_BLOCKS ||
	    !l3b_instance_profile_has_pool(profile) ||
	    // The exact release is a cleared held epoch with the assignment still in
	    // place: "another epoch" would also accept a slot that was never
	    // released by this close.
	    __atomic_load_n(
		    &view->slots[L3B_GUEST_CONTROLPLANE_SLOT].held_epoch,
		    __ATOMIC_SEQ_CST
	    ) != 0 ||
	    __atomic_load_n(
		    &view->slots[L3B_GUEST_CONTROLPLANE_SLOT].incarnation,
		    __ATOMIC_SEQ_CST
	    ) != incarnation) {
		return false;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return false;
	}
	const uint64_t locator = l3b_instance_claim_location(
		profile, L3B_GUEST_CONTROLPLANE_SLOT, L3B_WRITER_DOMAIN_BLOCK
	);
	const struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL ||
	    claim->allocation.identity == 0 ||
	    claim->participant != incarnation) {
		return false;
	}
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view,
		profile,
		blocks,
		L3B_WRITER_DOMAIN_BLOCK,
		L3B_WRITER_ARENA_ROLE,
		L3B_WRITER_ARENA_FORMAT
	);
	const struct l3b_writer_domain_v1 *domain =
		l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return false;
	}
	uint64_t state = 0;
	if (!l3b_writer_domain_state(domain, &state)) {
		return false;
	}

	return state == 0;
}

*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
)

// BindWriterDomain binds block 12 to this participant's own assignment.
//
// The participant must be enrolled in the exact epoch and must be the control
// plane: the claim is taken through the ordinary claim path for its own slot, two
// identities are reserved because the claim also records an operation one past the
// allocation, and only then is the arena sealed with exactly that identity. The
// bind is one-shot - the block-12 claim is compare-and-exchanged from free - so a
// second call, another epoch or another participant is refused rather than
// re-initializing a domain someone owns.
//
// A refused call before the claim writes nothing; a failure after the claim or the
// identity has been spent discards the instance, because the same fresh backing is
// not a fresh start any more and is never bound again.
//
// The capacity is the provisioning decision, and the layout it produces has to fit
// the block-12 extent; the extent itself comes from the attached profile, not from
// the caller.
func (m *InstanceParticipant) BindWriterDomain(epoch uint64, capacity Block12Capacity) error {
	state := m.state
	if state == nil {
		return errors.New("l3b writer domain binding is missing its participant")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.view.layout == nil || state.slot == nil || state.profile == nil {
		return errors.New("l3b writer domain binding requires an enrolled participant")
	}
	profile := state.profile
	if len(profile.blocks) <= PublisherV2WriterBlock {
		return errors.New("l3b profile does not carry the writer block")
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	native := C.struct_l3b_block12_capacity{
		permit_capacity:    C.uint64_t(capacity.Permits),
		mutation_slots:     C.uint64_t(capacity.MutationSlots),
		target_heads:       C.uint64_t(capacity.TargetHeads),
		health_assignments: C.uint64_t(capacity.HealthAssignments),
		health_streams:     C.uint64_t(capacity.HealthStreams),
		health_checkers:    C.uint64_t(capacity.HealthCheckers),
		health_outcomes:    C.uint64_t(capacity.HealthOutcomes),
		health_obligations: C.uint64_t(capacity.HealthObligations),
	}
	if !C.l3b_writer_domain_bind(
		&state.view,
		state.slot,
		&profile.native,
		&profile.blocks[0],
		C.size_t(state.slotIndex),
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
		&native,
	) {
		return errors.New("l3b writer domain binding refused the enrolment, the assignment or the extent")
	}

	return nil
}

// withWriterDomain runs one operation against this participant's own domain while
// the participant lock is held.
//
// The lock covers the whole operation, not only the resolution: a C pointer into a
// mapping that Close may unmap is not safe to use after unlocking. The mapping
// itself is released by Close under the same lock.
//
// requireOpenGate is set for opening admission only. A close has to stay possible
// during a normal stop, and there the writer closes its own admission before the
// gate is closed.
func (m *InstanceParticipant) withWriterDomain(
	epoch uint64, requireOpenGate bool,
	operation func(*C.struct_l3b_writer_domain_v1) error,
) error {
	state := m.state
	if state == nil {
		return errors.New("l3b writer domain is missing its participant")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	domain, err := state.writerDomainLocked(epoch, requireOpenGate)
	if err != nil {
		return err
	}

	return operation(domain)
}

// writerDomainLocked resolves the domain of this epoch under the held lock.
//
// The returned pointer stays valid only while the caller keeps the lock: Close
// unmaps the instance under the same mutex.
func (m *instanceParticipantState) writerDomainLocked(
	epoch uint64, requireOpenGate bool,
) (*C.struct_l3b_writer_domain_v1, error) {
	if m.view.layout == nil || m.profile == nil {
		return nil, errors.New("l3b writer domain requires an attached participant")
	}
	if len(m.profile.blocks) <= PublisherV2WriterBlock {
		return nil, errors.New("l3b profile does not carry the writer block")
	}
	var pins runtime.Pinner
	pins.Pin(&m.view)
	pins.Pin(&m.profile.native)
	pins.Pin(&m.profile.blocks[0])
	defer pins.Unpin()
	// A held enrolment survives a closed gate; opening must read the gate.
	if requireOpenGate && !bool(C.l3b_writer_domain_gate_open(&m.view, C.uint64_t(epoch))) {
		return nil, errors.New("l3b writer domain epoch is not open")
	}
	domain := C.l3b_writer_domain_view(
		&m.view,
		&m.profile.native,
		&m.profile.blocks[0],
		C.size_t(m.slotIndex),
		C.uint64_t(epoch),
		C.uint64_t(m.incarnation),
	)
	if domain == nil {
		return nil, errors.New("l3b writer domain is not bound for this epoch and participant")
	}

	return domain, nil
}

func writerDomainState(domain *C.struct_l3b_writer_domain_v1) (uint64, error) {
	var word C.uint64_t
	if !C.l3b_writer_domain_state(domain, &word) {
		return 0, errors.New("l3b writer domain state is unreadable")
	}

	return uint64(word), nil
}

// AdmitWriter opens the bound writer domain of this epoch.
//
// The current word is read under the lock before anything is written: zero opens,
// one is already admitting, and any other value is an unknown state that is
// reported instead of being overwritten.
func (m *InstanceParticipant) AdmitWriter(epoch uint64) error {
	return m.withWriterDomain(epoch, true, func(domain *C.struct_l3b_writer_domain_v1) error {
		state, err := writerDomainState(domain)
		if err != nil {
			return err
		}
		switch state {
		case 0:
		case 1:
			return errors.New("l3b writer domain is already admitting")
		default:
			return fmt.Errorf("l3b writer domain holds an unknown admission word %d", state)
		}
		if !C.l3b_writer_admit(domain) {
			return errors.New("l3b writer domain admission changed under the writer")
		}

		return nil
	})
}

// CloseWriterAdmission closes the bound writer domain of this epoch.
//
// The writer closes its own domain: one closes, zero is already closed, and any
// other word is reported instead of being overwritten.
func (m *InstanceParticipant) CloseWriterAdmission(epoch uint64) error {
	return m.withWriterDomain(epoch, false, func(domain *C.struct_l3b_writer_domain_v1) error {
		state, err := writerDomainState(domain)
		if err != nil {
			return err
		}
		switch state {
		case 1:
		case 0:
			return errors.New("l3b writer domain is already closed")
		default:
			return fmt.Errorf("l3b writer domain holds an unknown admission word %d", state)
		}
		if !C.l3b_writer_close_admission(domain) {
			return errors.New("l3b writer domain admission changed under the writer")
		}

		return nil
	})
}

// WriterAdmitted reports whether the bound domain of this epoch admits writes.
//
// Only the exact open word means admitted. An unknown word is an error, not a
// false: a caller that treats "not one" as closed would report an unprovable
// state as a clean shutdown.
func (m *InstanceParticipant) WriterAdmitted(epoch uint64) (bool, error) {
	var admitted bool
	err := m.withWriterDomain(epoch, false, func(domain *C.struct_l3b_writer_domain_v1) error {
		state, err := writerDomainState(domain)
		if err != nil {
			return err
		}
		switch state {
		case 0:
			admitted = false
		case 1:
			admitted = true
		default:
			return fmt.Errorf("l3b writer domain holds an unknown admission word %d", state)
		}

		return nil
	})

	return admitted, err
}

// WriterDomainState reports the raw admission word of this epoch's domain.
//
// Zero is closed, one is admitting, and anything else is a state nobody wrote on
// purpose; the caller decides what to do with it rather than this helper guessing.
func (m *InstanceParticipant) WriterDomainState(epoch uint64) (uint64, error) {
	var state uint64
	err := m.withWriterDomain(epoch, false, func(domain *C.struct_l3b_writer_domain_v1) error {
		word, err := writerDomainState(domain)
		if err != nil {
			return err
		}
		state = word

		return nil
	})

	return state, err
}

// WriterAdmissionClosed reports whether the control plane of this epoch left a
// closed writer domain behind.
//
// It is read from the owner's own mapping after the process exited: the domain
// still names this epoch and this assignment, its admission word is exactly zero,
// and the control-plane slot no longer holds the epoch. That is evidence in shared
// memory, not an inference from the exit status, and an unknown word is not a
// close.
func (m *InstanceOwner) WriterAdmissionClosed(profile *InstanceProfile, epoch uint64) bool {
	if m.state == nil || m.state.file == nil || profile == nil ||
		epoch == 0 || len(m.state.incarnations) <= PublisherV2ControlplaneSlot {
		return false
	}
	assigned := uint64(m.state.incarnations[PublisherV2ControlplaneSlot])
	if assigned == 0 || len(profile.blocks) == 0 {
		return false
	}
	var pins runtime.Pinner
	pins.Pin(&m.state.native.view)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()

	return bool(C.go_writer_closed(
		&m.state.native.view,
		&profile.native,
		&profile.blocks[0],
		C.uint64_t(epoch),
		C.uint64_t(assigned),
	))
}

// CloseWriterAdmissionAndLeave closes this participant's own domain, proves the
// journal drop and leaves the enrollment under one lock.
//
// The order is the shutdown contract and it is atomic with respect to this
// participant: the word is read exactly, one is closed and confirmed zero, zero
// is already closed, and any other value is an unknown state that is reported
// without being overwritten and without releasing the slot. Only a confirmed zero
// lets the drop be checked, and only a proved drop releases the enrollment, so
// nothing can reopen admission between the check and the leave: all of it happens
// under the same participant lock and the per-slot checks still see the slot and
// the incarnation the journal was bound to.
//
// A journal that is not dropped is an error and keeps the slot, because the stop
// is then not an orderly one.
//
// This function is the write barrier of Design 3.5 in this slice: every journal
// append, adoption, acceptance and snapshot seal takes this same participant
// mutex and re-checks the admission word inside it, so once the confirmed zero is
// held under the mutex no request can be in flight or start. The background
// publication path is not wired in this slice, so there is no other holder to
// wait for; when it is, it has to take this mutex as well.
//
// WriterAdmissionClose is what the close observed before it released the slot.
//
// Word is the exact admission word after the close was confirmed: zero for both a
// fresh close and an already closed domain. EnrollmentHeld records that the slot
// still held this participant at that instant, so a caller can prove the zero was
// set before the leave rather than after it.
type WriterAdmissionClose struct {
	Word           uint64
	EnrollmentHeld bool
}

func (m *InstanceParticipant) CloseWriterAdmissionAndLeave(epoch uint64) (WriterAdmissionClose, error) {
	state := m.state
	if state == nil {
		return WriterAdmissionClose{}, errors.New("l3b writer domain is missing its participant")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	domain, err := state.writerDomainLocked(epoch, false)
	if err != nil {
		return WriterAdmissionClose{}, err
	}
	word, err := writerDomainState(domain)
	if err != nil {
		return WriterAdmissionClose{}, err
	}
	switch word {
	case 0:
	case 1:
		if !C.l3b_writer_close_admission(domain) {
			return WriterAdmissionClose{}, errors.New("l3b writer domain admission changed under the writer")
		}
		confirmed, err := writerDomainState(domain)
		if err != nil {
			return WriterAdmissionClose{}, err
		}
		if confirmed != 0 {
			return WriterAdmissionClose{Word: confirmed}, fmt.Errorf("l3b writer domain did not close: word %d", confirmed)
		}
		word = confirmed
	default:
		return WriterAdmissionClose{Word: word}, fmt.Errorf("l3b writer domain holds an unknown admission word %d", word)
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	held := bool(C.go_participant_holds(
		&state.view,
		C.size_t(state.slotIndex),
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
	))
	pins.Unpin()
	if !held {
		return WriterAdmissionClose{Word: word}, errors.New(
			"l3b writer domain closed without the slot held",
		)
	}
	// The stopped writer seals the normal drop of every operation it still
	// owns, and the read-back proves it, while the slot and the incarnation
	// are still those the journal was bound to.
	if err := m.dropAcceptedLocked(epoch); err != nil {
		return WriterAdmissionClose{Word: word, EnrollmentHeld: held}, err
	}
	state.leaveLocked()

	return WriterAdmissionClose{Word: word, EnrollmentHeld: held}, nil
}
