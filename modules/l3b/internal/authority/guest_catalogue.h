#pragma once

#include "modules/l3b/dataplane/l3b_catalogue.h"
#include "modules/l3b/dataplane/l3b_guest_profile.h"
#include "modules/l3b/dataplane/l3b_instance_profile.h"
#include "modules/l3b/dataplane/l3b_launch_roster.h"

/* Publish only once in a fresh, discard-on-failure bootstrap instance. */
static inline bool
l3b_initial_catalogue_publish(
	const struct l3b_instance_view *view,
	struct l3b_enrollment_slot *held,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t incarnation,
	uint64_t epoch,
	struct l3b_allocation_ref *published
) {
	const size_t slot = L3B_GUEST_CONTROLPLANE_SLOT;
	if (view->layout == NULL || slot >= view->slot_count ||
	    held != &view->slots[slot] || incarnation == 0 ||
	    __atomic_load_n(&held->incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&held->held_epoch, __ATOMIC_SEQ_CST) != epoch ||
	    epoch == 0 ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    __atomic_load_n(
		    &view->authority->catalogue.location, __ATOMIC_SEQ_CST
	    ) != 0 ||
	    !l3b_instance_profile_has_pool(profile) ||
	    blocks[0].bytes < sizeof(struct l3b_catalogue) ||
	    l3b_layout_attach(
		    view->layout, profile->mapping_bytes, &profile->layout
	    ) == NULL) {
		return false;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	const struct l3b_layout_extent block = blocks[0];
	const uint64_t cell = l3b_instance_claim_location(profile, slot, 0);
	const struct l3b_pool_claim *unused = l3b_pool_claim_record(pool, cell);
	struct l3b_root_guard *guard = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_ROSTER,
		profile->layout.roster.offset +
			L3B_GUEST_CONTROLPLANE_GUARD * sizeof(*guard),
		sizeof(*guard),
		_Alignof(struct l3b_root_guard)
	);
	if (unused == NULL || guard == NULL ||
	    unused->allocation.location != 0 ||
	    unused->allocation.identity != 0 || unused->participant != 0 ||
	    unused->operation != 0 ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) != 0 ||
	    __atomic_load_n(&pool.blocks[0].claim, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 2
	);
	if (identity == 0) {
		return false;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.slot = slot,
		.epoch = epoch,
		.incarnation = incarnation,
		.operation = identity + 1,
		.allocation = {block.offset, identity},
	};
	struct l3b_pool_claim *claim = (void *)unused;
	*claim = (struct l3b_pool_claim
	){attempt.allocation, incarnation, attempt.operation};
	struct l3b_catalogue *catalogue =
		(void *)l3b_instance_claim_block(view, profile, pool, &attempt);
	if (catalogue == NULL) {
		return false;
	}
	catalogue->descriptor.predecessor = (struct l3b_allocation_ref){0};
	catalogue->descriptor.operation = attempt.operation;
	catalogue->tag = L3B_CATALOGUE_TAG;
	catalogue->count = 0;
	if (!l3b_root_publish(&view->authority->catalogue, 0, block.offset)) {
		return false;
	}
	const struct l3b_catalogue_read read = l3b_catalogue_acquire_once(
		pool, &view->authority->catalogue, guard
	);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	const struct l3b_catalogue *readback = read.catalogue;
	const bool empty =
		read.ref.location == block.offset &&
		read.ref.identity == identity && readback->count == 0 &&
		readback->descriptor.operation == attempt.operation &&
		readback->descriptor.predecessor.location == 0 &&
		readback->descriptor.predecessor.identity == 0;
	l3b_root_guard_release(guard);
	if (empty && published != NULL) {
		*published = read.ref;
	}
	return empty;
}

static inline bool
l3b_guest_catalogue_publish(
	const struct l3b_instance_view *view,
	struct l3b_enrollment_slot *held,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t incarnation
) {
	return l3b_initial_catalogue_publish(
		view, held, profile, blocks, incarnation, L3B_GUEST_EPOCH, NULL
	);
}

static inline bool
l3b_publish_single_participant(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint32_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	struct l3b_allocation_ref *published
) {
	if ((view->slot_count != 1 && view->slot_count != 2) || slot != 0) {
		return false;
	}
	struct l3b_enrollment_slot *held =
		l3b_instance_enter(view, slot, epoch, incarnation);
	if (held == NULL) {
		return false;
	}
	struct l3b_roster_ref roster;
	bool ok = (view->slot_count == 1 ||
		   l3b_read_launch_roster(view, profile, blocks, &roster)) &&
		  l3b_initial_catalogue_publish(
			  view,
			  held,
			  profile,
			  blocks,
			  incarnation,
			  epoch,
			  published
		  );
	l3b_enrollment_leave(held);
	return ok;
}
