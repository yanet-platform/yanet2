package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <string.h>
#include "objects/l3b/api/l3b_instance_profile.h"
#include "objects/l3b/api/l3b_writer.h"

enum { publisher_slot = 0, writer_block = 12 };

static struct l3b_writer_domain_v1 *init_publisher_writer(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block12_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view->layout == NULL || view->authority == NULL ||
	    profile->blocks != 14 || profile->claims_per_participant != 14 ||
	    view->slot_count == 0 || !epoch || !incarnation ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    __atomic_load_n(&view->slots[publisher_slot].held_epoch, __ATOMIC_SEQ_CST) != epoch ||
	    __atomic_load_n(&view->slots[publisher_slot].incarnation, __ATOMIC_SEQ_CST) != incarnation ||
	    __atomic_load_n(&view->authority->catalogue.location, __ATOMIC_SEQ_CST) != 0) {
		return NULL;
	}
	const struct l3b_catalogue_mutation empty_mutation = {0};
	if (memcmp(&view->authority->mutation, &empty_mutation, sizeof(empty_mutation)) != 0) {
		return NULL;
	}
	const uint64_t bytes = l3b_writer_arena_bytes(capacity);
	if (!bytes || bytes > blocks[writer_block].bytes || blocks[writer_block].bytes > UINT32_MAX) {
		return NULL;
	}
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	const uint64_t cell = l3b_instance_claim_location(profile, publisher_slot, writer_block);
	const struct l3b_pool_claim *record = l3b_pool_claim_record(pool, cell);
	if (record == NULL || record->allocation.location != 0 ||
	    record->allocation.identity != 0 || record->participant != 0 || record->operation != 0 ||
	    __atomic_load_n(&pool.blocks[writer_block].claim, __ATOMIC_SEQ_CST) != 0) {
		return NULL;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 2);
	if (identity == 0) {
		return NULL;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.slot = publisher_slot,
		.cell = writer_block,
		.block = writer_block,
		.epoch = epoch,
		.incarnation = incarnation,
		.operation = identity + 1,
		.allocation = {blocks[writer_block].offset, identity},
	};
	struct l3b_pool_claim *claim = (void *)record;
	*claim = (struct l3b_pool_claim){attempt.allocation, incarnation, attempt.operation};
	struct l3b_role_arena *arena = (void *)l3b_instance_claim_block(view, profile, pool, &attempt);
	if (!l3b_role_arena_init(arena, claim, L3B_WRITER_ARENA_ROLE,
				 L3B_WRITER_ARENA_FORMAT, blocks[writer_block].bytes) ||
	    !l3b_writer_domain_init(arena, epoch, incarnation, capacity)) {
		return NULL;
	}
	return l3b_writer_domain(arena);
}

static bool publisher_writer_current(
	const struct l3b_instance_view *view, const struct l3b_writer_domain_v1 *domain
) {
	return domain != NULL && l3b_gate_open_epoch(&view->authority->gate) == domain->epoch &&
	       __atomic_load_n(&view->slots[publisher_slot].incarnation, __ATOMIC_SEQ_CST) == domain->owner_incarnation;
}
*/
import "C"

import (
	"errors"
	"runtime"
)

const PublisherControlPlaneSlot = C.publisher_slot

// InitPublisherWriter claims block 12 for the assigned control plane.
//
// This is startup on a fresh backing only. Discard that backing on failure;
// a partially initialized arena is never reopened or overwritten.
func (m *InstanceParticipant) InitPublisherWriter(epoch, incarnation uint64, capacity Block12Capacity) error {
	state := m.state
	if state == nil {
		return errors.New("publisher_v2 has no backing")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.view.layout == nil || state.writer != nil || state.slot == nil || state.incarnation != incarnation {
		return errors.New("publisher_v2 requires a fresh control-plane enrollment")
	}
	profile := state.profile
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	native := nativeBlock12Capacity(capacity)
	state.writer = C.init_publisher_writer(
		&state.view, &profile.native, &profile.blocks[0], &native,
		C.uint64_t(epoch), C.uint64_t(incarnation),
	)
	if state.writer == nil {
		return errors.New("publisher_v2 could not initialize the assigned writer domain")
	}
	return nil
}

// AdmitPublisherWriter admits the assigned writer on its live mapping.
func (m *InstanceParticipant) AdmitPublisherWriter() bool {
	state := m.state
	if state == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.writer == nil || state.slot == nil {
		return false
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	defer pins.Unpin()
	return bool(C.publisher_writer_current(&state.view, state.writer)) && bool(C.l3b_writer_admit(state.writer))
}

// PublisherWriterAdmitted reports the mapped writer state.
func (m *InstanceParticipant) PublisherWriterAdmitted() bool {
	state := m.state
	if state == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.slot == nil || state.writer == nil {
		return false
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	defer pins.Unpin()
	return bool(C.publisher_writer_current(&state.view, state.writer)) && bool(C.l3b_writer_admitted(state.writer))
}

// ClosePublisherWriter closes ordinary admission from the writer process.
func (m *InstanceParticipant) ClosePublisherWriter() bool {
	state := m.state
	if state == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	return bool(C.l3b_writer_close_admission(state.writer))
}
