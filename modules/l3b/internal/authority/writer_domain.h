#pragma once

#include "modules/l3b/dataplane/l3b_guest_profile.h"
#include "modules/l3b/dataplane/l3b_instance.h"
#include "modules/l3b/dataplane/l3b_instance_profile.h"
#include "modules/l3b/dataplane/l3b_writer.h"

/* Block index and block count the v2 profile reserves. */
#define L3B_WRITER_DOMAIN_BLOCK 12
#define L3B_WRITER_DOMAIN_BLOCKS 14

/*
 * Bind block 12 to the enrolment and the assignment of the control plane.
 *
 * The claim comes first, through the ordinary claim path: it proves the
 * caller's slot, epoch, incarnation and gate, takes the block-12 claim from
 * free and writes the reserved identity into the payload. Only then is the
 * arena sealed, accepting exactly that identity, and the writer domain created.
 * Writing the arena before the claim succeeded would be a write without the
 * right to it.
 *
 * Two identities are reserved because the claim also records an operation one
 * past the allocation identity; issuing one and using two would hand the second
 * number to nobody.
 *
 * The participant is fixed to the control-plane slot and the profile to the v2
 * block count: another participant of the same epoch is not the writer, and a
 * profile of other geometry cannot name this domain.
 *
 * A failure is final for this backing. Once the claim or the identity has been
 * spent, the instance is discarded rather than bound again: a partially marked
 * block 12 is not a fresh start, and nothing here promises a retry on the same
 * mapping.
 */
static inline bool
l3b_writer_domain_bind(
	const struct l3b_instance_view *view,
	struct l3b_enrollment_slot *held,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	const struct l3b_block12_capacity *capacity
) {
	if (view == NULL || view->layout == NULL || held == NULL ||
	    profile == NULL || blocks == NULL || capacity == NULL ||
	    epoch == 0 || incarnation == 0 ||
	    slot != L3B_GUEST_CONTROLPLANE_SLOT || slot >= view->slot_count ||
	    held != &view->slots[slot] ||
	    // The assignment is checked before anything is reserved or written:
	    // a foreign epoch or another participant must not spend an identity
	    // or mark its claim cell on the way to a refused claim.
	    __atomic_load_n(&held->incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&held->held_epoch, __ATOMIC_SEQ_CST) != epoch ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    profile->blocks != L3B_WRITER_DOMAIN_BLOCKS ||
	    profile->claims_per_participant != L3B_WRITER_DOMAIN_BLOCKS ||
	    !l3b_instance_profile_has_pool(profile)) {
		return false;
	}
	struct l3b_writer_layout layout;
	if (!l3b_writer_layout(capacity, &layout)) {
		return false;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return false;
	}
	const struct l3b_pool_block *extent =
		&pool.blocks[L3B_WRITER_DOMAIN_BLOCK];
	// The arena records its length in 32 bits, so a wider reserve is
	// refused instead of being stored short. The reserve may exceed the
	// canonical total; only the layout has to fit inside it.
	if (extent->storage.bytes > UINT32_MAX ||
	    layout.total_bytes > extent->storage.bytes ||
	    __atomic_load_n(&extent->claim, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	const uint64_t locator = l3b_instance_claim_location(
		profile, slot, L3B_WRITER_DOMAIN_BLOCK
	);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL || claim->allocation.location != 0 ||
	    claim->allocation.identity != 0 || claim->participant != 0 ||
	    claim->operation != 0) {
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
		.cell = L3B_WRITER_DOMAIN_BLOCK,
		.block = L3B_WRITER_DOMAIN_BLOCK,
		.epoch = epoch,
		.incarnation = incarnation,
		.operation = identity + 1,
		.allocation = {extent->storage.offset, identity},
	};
	*claim = (struct l3b_pool_claim
	){attempt.allocation, incarnation, attempt.operation};
	struct l3b_role_arena *arena =
		(void *)l3b_instance_claim_block(view, profile, pool, &attempt);
	if (arena == NULL || !l3b_role_arena_seal(
				     arena,
				     claim,
				     L3B_WRITER_ARENA_ROLE,
				     L3B_WRITER_ARENA_FORMAT,
				     extent->storage.bytes
			     )) {
		return false;
	}

	return l3b_writer_domain_init(arena, epoch, incarnation, capacity);
}

/*
 * Resolve the writer domain this control-plane assignment owns in this epoch.
 *
 * The holder is taken as a parameter on purpose: a resolver that accepted only
 * the epoch would let any participant of that epoch read or close a word
 * another participant owns. The permanent claim, the enrolment incarnation, the
 * arena length and the domain's own owner are all compared, and a mismatch
 * answers NULL rather than the nearest domain.
 */
static inline struct l3b_writer_domain_v1 *
l3b_writer_domain_view(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 || incarnation == 0 ||
	    slot != L3B_GUEST_CONTROLPLANE_SLOT || slot >= view->slot_count ||
	    profile->blocks != L3B_WRITER_DOMAIN_BLOCKS ||
	    profile->claims_per_participant != L3B_WRITER_DOMAIN_BLOCKS ||
	    !l3b_instance_profile_has_pool(profile)) {
		return NULL;
	}
	const struct l3b_enrollment_slot *held = &view->slots[slot];
	if (__atomic_load_n(&held->incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&held->held_epoch, __ATOMIC_SEQ_CST) != epoch) {
		return NULL;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return NULL;
	}
	const struct l3b_pool_block *extent =
		&pool.blocks[L3B_WRITER_DOMAIN_BLOCK];
	const uint64_t locator = l3b_instance_claim_location(
		profile, slot, L3B_WRITER_DOMAIN_BLOCK
	);
	// The claim word has to name this expected cell: a non-zero claim may
	// belong to another participant's cell, and reading that record would
	// attribute someone else's allocation to this domain.
	if (locator == 0 || extent->storage.bytes > UINT32_MAX ||
	    __atomic_load_n(&extent->claim, __ATOMIC_SEQ_CST) != locator) {
		return NULL;
	}
	struct l3b_role_arena *arena = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		extent->storage.offset,
		(size_t)extent->storage.bytes,
		L3B_ROLE_ARENA_ALIGNMENT
	);
	if (arena == NULL || arena->format != L3B_WRITER_ARENA_FORMAT ||
	    arena->role != L3B_WRITER_ARENA_ROLE ||
	    arena->allocation.identity == 0 ||
	    arena->bytes != extent->storage.bytes) {
		return NULL;
	}
	const struct l3b_pool_claim *claim =
		l3b_pool_claim_record(pool, locator);
	if (claim == NULL || claim->participant != incarnation ||
	    claim->operation == 0 ||
	    claim->allocation.location != extent->storage.offset ||
	    claim->allocation.identity != arena->allocation.identity) {
		return NULL;
	}
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return NULL;
	}

	return domain;
}

/* Read the admission word atomically; false when there is nothing to read. */
static inline bool
l3b_writer_domain_state(
	const struct l3b_writer_domain_v1 *domain, uint64_t *state
) {
	if (domain == NULL || state == NULL) {
		return false;
	}
	*state = __atomic_load_n(&domain->record.state, __ATOMIC_SEQ_CST);

	return true;
}

/* Report whether the shared gate is open at the exact epoch.
 *
 * A held enrolment survives a closed gate, and a drained slot is cleared only
 * after the gate was already closed, so opening admission has to read the gate
 * itself. Closing admission does not use this: a normal stop closes the gate
 * after the writer has already closed its own admission, and the writer must
 * still be able to finish that step. */
static inline bool
l3b_writer_domain_gate_open(
	const struct l3b_instance_view *view, uint64_t epoch
) {
	return view != NULL && view->layout != NULL && epoch != 0 &&
	       l3b_gate_open_epoch(&view->authority->gate) == epoch;
}
