#pragma once

#include "l3b_instance.h"
#include "l3b_pool.h"

struct l3b_instance_capacity {
	uint64_t participants;
	uint64_t guards;
	uint64_t blocks;
	uint64_t payload_bytes;
	uint64_t claims_per_participant;
};

struct l3b_instance_profile {
	struct l3b_layout_spec layout;
	uint64_t block_table;
	uint64_t claim_table;
	uint64_t claims_per_participant;
	size_t mapping_bytes;
	size_t participants;
	size_t blocks;
};

static inline bool
l3b_profile_advance(uint64_t *end, uint64_t count, uint64_t unit) {
	// Mapping length must fit both size_t and the backing's signed range.
	const uint64_t limit = SIZE_MAX < INT64_MAX ? SIZE_MAX : INT64_MAX;
	if (*end > limit || count == 0 || unit == 0 ||
	    count > (limit - *end) / unit) {
		return false;
	}
	*end += count * unit;
	return true;
}

static inline bool
l3b_profile_advance_claims(
	uint64_t *end, uint64_t participants, uint64_t per_participant
) {
	return per_participant <= UINT64_MAX / sizeof(struct l3b_pool_claim) &&
	       l3b_profile_advance(
		       end,
		       participants,
		       per_participant * sizeof(struct l3b_pool_claim)
	       );
}

/* Derive fixed region geometry without reading the backing. */
static inline bool
l3b_instance_profile_make(
	struct l3b_instance_profile *profile,
	uint64_t instance,
	const uint8_t digest[static L3B_LAYOUT_DIGEST_BYTES],
	struct l3b_instance_capacity capacity
) {
	struct l3b_instance_profile candidate = {0};
	uint64_t end = sizeof(struct l3b_layout_header);
	candidate.layout.authority.offset = end;
	if (instance == 0 ||
	    capacity.payload_bytes < sizeof(struct l3b_allocation_header) ||
	    !l3b_profile_advance(
		    &end, 1, sizeof(struct l3b_instance_authority)
	    ) ||
	    !l3b_profile_advance(
		    &end,
		    capacity.participants,
		    sizeof(struct l3b_enrollment_slot)
	    )) {
		return false;
	}
	candidate.block_table = end;
	if (!l3b_profile_advance(
		    &end, capacity.blocks, sizeof(struct l3b_pool_block)
	    )) {
		return false;
	}
	candidate.claim_table = end;
	candidate.claims_per_participant = capacity.claims_per_participant;
	if (!l3b_profile_advance_claims(
		    &end, capacity.participants, capacity.claims_per_participant
	    )) {
		return false;
	}
	candidate.layout.authority.bytes =
		end - candidate.layout.authority.offset;
	candidate.layout.roster.offset = end;
	if (!l3b_profile_advance(
		    &end, capacity.guards, sizeof(struct l3b_root_guard)
	    )) {
		return false;
	}
	candidate.layout.roster.bytes = end - candidate.layout.roster.offset;
	candidate.layout.pools.offset = end;
	if (!l3b_profile_advance(&end, capacity.payload_bytes, 1)) {
		return false;
	}
	candidate.layout.pools.bytes = capacity.payload_bytes;
	candidate.layout.instance = instance;
	memcpy(candidate.layout.digest, digest, L3B_LAYOUT_DIGEST_BYTES);
	if (!l3b_layout_extents_fit(
		    end,
		    (struct l3b_layout_extent[]){
			    candidate.layout.authority,
			    candidate.layout.roster,
			    candidate.layout.pools,
		    }
	    ) ||
	    candidate.block_table % _Alignof(struct l3b_pool_block) != 0 ||
	    candidate.claim_table % _Alignof(struct l3b_pool_claim) != 0) {
		return false;
	}
	candidate.mapping_bytes = end;
	candidate.participants = capacity.participants;
	candidate.blocks = capacity.blocks;
	*profile = candidate;
	return true;
}

struct l3b_instance_pool_spec {
	const struct l3b_instance_profile *profile;
	const struct l3b_layout_extent *blocks;
};

static inline bool
l3b_instance_profile_has_pool(const struct l3b_instance_profile *profile) {
	const uint64_t first = profile->layout.authority.offset;
	uint64_t end = first;
	if (!l3b_profile_advance(
		    &end, 1, sizeof(struct l3b_instance_authority)
	    ) ||
	    !l3b_profile_advance(
		    &end,
		    profile->participants,
		    sizeof(struct l3b_enrollment_slot)
	    ) ||
	    end != profile->block_table ||
	    end % _Alignof(struct l3b_pool_block) != 0 ||
	    !l3b_profile_advance(
		    &end, profile->blocks, sizeof(struct l3b_pool_block)
	    ) ||
	    end != profile->claim_table ||
	    end % _Alignof(struct l3b_pool_claim) != 0 ||
	    !l3b_profile_advance_claims(
		    &end, profile->participants, profile->claims_per_participant
	    )) {
		return false;
	}
	return end - first == profile->layout.authority.bytes &&
	       l3b_layout_extents_fit(
		       profile->mapping_bytes,
		       (struct l3b_layout_extent[]){
			       profile->layout.authority,
			       profile->layout.roster,
			       profile->layout.pools,
		       }
	       );
}

/* Select a slot's own cell, without granting ownership or reuse rights. */
static inline uint64_t
l3b_instance_claim_location(
	const struct l3b_instance_profile *profile, size_t slot, size_t index
) {
	if (profile == NULL || slot >= profile->participants ||
	    index >= profile->claims_per_participant ||
	    !l3b_instance_profile_has_pool(profile)) {
		return 0;
	}
	return profile->claim_table +
	       (slot * profile->claims_per_participant + index) *
		       sizeof(struct l3b_pool_claim);
}

struct l3b_pool_epoch_rebind {
	const struct l3b_instance_view *view;
	const struct l3b_instance_profile *profile;
	struct l3b_pool_view pool;
	uint64_t closed_epoch;
	uint64_t old_cp_participant;
	uint64_t new_cp_participant;
	const struct l3b_epoch_claim_expectation *expectations;
	size_t expectation_count;
};

struct l3b_pool_roster_release {
	const struct l3b_instance_view *view;
	const struct l3b_instance_profile *profile;
	struct l3b_pool_view pool;
	uint64_t epoch;
	uint64_t old_dp_participant;
	size_t cell;
	struct l3b_allocation_ref allocation;
	uint64_t operation;
};

/*
 * Release the fenced dataplane roster while its epoch remains closed.
 *
 * The operation marker is cleared last, so a retry can authenticate incomplete
 * cleanup but a fully cleared record cannot authenticate again.
 */
static inline bool
l3b_pool_release_epoch_roster(const struct l3b_pool_roster_release *release) {
	if (release == NULL || release->view == NULL ||
	    release->view->layout == NULL || release->profile == NULL ||
	    release->old_dp_participant == 0 ||
	    release->allocation.location == 0 ||
	    release->allocation.identity == 0 || release->operation == 0) {
		return false;
	}
	const struct l3b_instance_view *view = release->view;
	const struct l3b_instance_profile *profile = release->profile;
	const struct l3b_pool_view pool = release->pool;
	if (view->authority == NULL || view->slots == NULL ||
	    view->slot_count <= 1 || !l3b_instance_profile_has_pool(profile) ||
	    pool.layout != view->layout || pool.blocks == NULL ||
	    pool.blocks != l3b_layout_resolve(
				   view->layout,
				   L3B_LAYOUT_AUTHORITY,
				   profile->block_table,
				   profile->blocks * sizeof(*pool.blocks),
				   _Alignof(struct l3b_pool_block)
			   ) ||
	    view->slot_count != profile->participants ||
	    pool.count != profile->blocks || pool.count <= 7 ||
	    pool.claim_cells.offset != profile->claim_table ||
	    pool.claim_cells.bytes != profile->layout.authority.offset +
					      profile->layout.authority.bytes -
					      profile->claim_table ||
	    view->layout->instance != profile->layout.instance ||
	    view->layout->mapping_bytes != profile->mapping_bytes ||
	    memcmp(view->layout->digest,
		   profile->layout.digest,
		   L3B_LAYOUT_DIGEST_BYTES) != 0 ||
	    view->layout->authority.offset !=
		    profile->layout.authority.offset ||
	    view->layout->authority.bytes != profile->layout.authority.bytes ||
	    view->layout->roster.offset != profile->layout.roster.offset ||
	    view->layout->roster.bytes != profile->layout.roster.bytes ||
	    view->layout->pools.offset != profile->layout.pools.offset ||
	    view->layout->pools.bytes != profile->layout.pools.bytes ||
	    release->epoch == 0 ||
	    (release->epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) !=
		    L3B_LAYOUT_CLOSED ||
	    __atomic_load_n(&view->authority->gate.state, __ATOMIC_SEQ_CST) !=
		    (release->epoch | L3B_GATE_CLOSED_BIT) ||
	    __atomic_load_n(&view->slots[1].incarnation, __ATOMIC_SEQ_CST) !=
		    release->old_dp_participant ||
	    release->cell >= profile->claims_per_participant) {
		return false;
	}
	for (size_t index = 0; index < view->slot_count; ++index) {
		if (__atomic_load_n(
			    &view->slots[index].held_epoch, __ATOMIC_SEQ_CST
		    ) != 0) {
			return false;
		}
	}
	const uint64_t locator =
		l3b_instance_claim_location(profile, 1, release->cell);
	struct l3b_pool_block *block = &pool.blocks[7];
	struct l3b_pool_claim *record =
		(void *)l3b_pool_claim_record(pool, locator);
	const uint64_t installed =
		__atomic_load_n(&block->claim, __ATOMIC_SEQ_CST);
	const uint64_t record_location =
		record == NULL
			? 0
			: __atomic_load_n(
				  &record->allocation.location, __ATOMIC_SEQ_CST
			  );
	const uint64_t record_identity =
		record == NULL
			? 0
			: __atomic_load_n(
				  &record->allocation.identity, __ATOMIC_SEQ_CST
			  );
	const uint64_t record_participant =
		record == NULL ? 0
			       : __atomic_load_n(
					 &record->participant, __ATOMIC_SEQ_CST
				 );
	const uint64_t record_operation =
		record == NULL
			? 0
			: __atomic_load_n(&record->operation, __ATOMIC_SEQ_CST);
	if (locator == 0 || (installed != locator && installed != 0) ||
	    record == NULL ||
	    block->storage.offset != release->allocation.location ||
	    block->storage.bytes < sizeof(struct l3b_allocation_header) ||
	    block->storage.bytes > view->layout->pools.bytes) {
		return false;
	}
	const struct l3b_allocation_header *payload = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		block->storage.offset,
		(size_t)block->storage.bytes,
		_Alignof(struct l3b_allocation_header)
	);
	size_t guard_count = 0;
	const struct l3b_root_guard *guards =
		l3b_layout_guards(view->layout, &guard_count);
	if (payload == NULL ||
	    __atomic_load_n(&payload->identity, __ATOMIC_SEQ_CST) !=
		    release->allocation.identity ||
	    !l3b_root_guards_clear(
		    guards, guard_count, release->allocation.location
	    )) {
		return false;
	}
	if (installed == locator) {
		if (record_location != release->allocation.location ||
		    record_identity != release->allocation.identity ||
		    record_participant != release->old_dp_participant ||
		    record_operation != release->operation) {
			return false;
		}
	} else if ((record_location != release->allocation.location &&
		    record_location != 0) ||
		   (record_identity != release->allocation.identity &&
		    record_identity != 0) ||
		   (record_participant != release->old_dp_participant &&
		    record_participant != 0) ||
		   record_operation != release->operation) {
		return false;
	}
	uint64_t expected_claim = installed;
	if (!__atomic_compare_exchange_n(
		    &block->claim,
		    &expected_claim,
		    0,
		    false,
		    __ATOMIC_SEQ_CST,
		    __ATOMIC_SEQ_CST
	    )) {
		return false;
	}
	__atomic_store_n(&record->allocation.location, 0, __ATOMIC_SEQ_CST);
	__atomic_store_n(&record->allocation.identity, 0, __ATOMIC_SEQ_CST);
	__atomic_store_n(&record->participant, 0, __ATOMIC_SEQ_CST);
	uint64_t expected_operation = release->operation;
	return __atomic_compare_exchange_n(
		&record->operation,
		&expected_operation,
		0,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/*
 * Transfer settled control-plane claims while the old epoch remains closed.
 *
 * The retaining owner has independently proved that the old participant
 * cannot resume. A failed preflight leaves every claim under its old owner.
 */
static inline bool
l3b_pool_rebind_epoch_claims(const struct l3b_pool_epoch_rebind *rebind) {
	if (rebind == NULL || rebind->view == NULL ||
	    rebind->view->layout == NULL || rebind->profile == NULL ||
	    rebind->expectations == NULL || rebind->expectation_count == 0 ||
	    rebind->old_cp_participant == 0 ||
	    rebind->new_cp_participant == 0 ||
	    rebind->old_cp_participant == rebind->new_cp_participant) {
		return false;
	}
	const struct l3b_instance_view *view = rebind->view;
	const struct l3b_instance_profile *profile = rebind->profile;
	const struct l3b_pool_view pool = rebind->pool;
	const struct l3b_epoch_claim_expectation *expectations =
		rebind->expectations;
	const size_t count = rebind->expectation_count;
	if (view->authority == NULL || view->slots == NULL ||
	    !l3b_instance_profile_has_pool(profile) ||
	    count > profile->claims_per_participant ||
	    pool.layout != view->layout || pool.blocks == NULL ||
	    pool.blocks != l3b_layout_resolve(
				   view->layout,
				   L3B_LAYOUT_AUTHORITY,
				   profile->block_table,
				   profile->blocks * sizeof(*pool.blocks),
				   _Alignof(struct l3b_pool_block)
			   ) ||
	    view->slot_count != profile->participants ||
	    pool.count != profile->blocks ||
	    pool.claim_cells.offset != profile->claim_table ||
	    pool.claim_cells.bytes != profile->layout.authority.offset +
					      profile->layout.authority.bytes -
					      profile->claim_table ||
	    view->layout->instance != profile->layout.instance ||
	    view->layout->mapping_bytes != profile->mapping_bytes ||
	    memcmp(view->layout->digest,
		   profile->layout.digest,
		   L3B_LAYOUT_DIGEST_BYTES) != 0 ||
	    view->layout->authority.offset !=
		    profile->layout.authority.offset ||
	    view->layout->authority.bytes != profile->layout.authority.bytes ||
	    view->layout->roster.offset != profile->layout.roster.offset ||
	    view->layout->roster.bytes != profile->layout.roster.bytes ||
	    view->layout->pools.offset != profile->layout.pools.offset ||
	    view->layout->pools.bytes != profile->layout.pools.bytes ||
	    rebind->closed_epoch == 0 ||
	    (rebind->closed_epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) !=
		    L3B_LAYOUT_CLOSED ||
	    __atomic_load_n(&view->authority->gate.state, __ATOMIC_SEQ_CST) !=
		    (rebind->closed_epoch | L3B_GATE_CLOSED_BIT) ||
	    __atomic_load_n(&view->slots[0].incarnation, __ATOMIC_SEQ_CST) !=
		    rebind->new_cp_participant) {
		return false;
	}
	for (size_t index = 0; index < view->slot_count; ++index) {
		if (__atomic_load_n(
			    &view->slots[index].held_epoch, __ATOMIC_SEQ_CST
		    ) != 0) {
			return false;
		}
	}
	size_t guard_count = 0;
	const struct l3b_root_guard *guards =
		l3b_layout_guards(view->layout, &guard_count);
	for (size_t index = 0; index < count; ++index) {
		const struct l3b_epoch_claim_expectation *expected =
			&expectations[index];
		if (expected->cell >= profile->claims_per_participant ||
		    expected->block >= pool.count || expected->block == 7 ||
		    expected->allocation.location == 0 ||
		    expected->allocation.identity == 0 ||
		    expected->operation == 0 || !expected->terminal) {
			return false;
		}
		for (size_t prior = 0; prior < index; ++prior) {
			if (expectations[prior].cell == expected->cell ||
			    expectations[prior].block == expected->block) {
				return false;
			}
		}
		const uint64_t locator =
			l3b_instance_claim_location(profile, 0, expected->cell);
		const struct l3b_pool_block *block =
			&pool.blocks[expected->block];
		const struct l3b_pool_claim *record =
			l3b_pool_claim_record(pool, locator);
		const struct l3b_allocation_header *payload =
			l3b_pool_claim_payload(
				pool, block, locator, expected->allocation
			);
		if (locator == 0 ||
		    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) !=
			    locator ||
		    record == NULL ||
		    record->allocation.location !=
			    expected->allocation.location ||
		    record->allocation.identity !=
			    expected->allocation.identity ||
		    record->participant != rebind->old_cp_participant ||
		    record->operation != expected->operation ||
		    payload == NULL ||
		    __atomic_load_n(&payload->identity, __ATOMIC_SEQ_CST) !=
			    expected->allocation.identity ||
		    !l3b_root_guards_clear(
			    guards, guard_count, expected->allocation.location
		    )) {
			return false;
		}
	}
	size_t occupied = 0;
	for (size_t cell = 0; cell < profile->claims_per_participant; ++cell) {
		const uint64_t locator =
			l3b_instance_claim_location(profile, 0, cell);
		const struct l3b_pool_claim *record =
			l3b_pool_claim_record(pool, locator);
		if (locator == 0 || record == NULL) {
			return false;
		}
		const uint64_t location = __atomic_load_n(
			&record->allocation.location, __ATOMIC_SEQ_CST
		);
		const uint64_t identity = __atomic_load_n(
			&record->allocation.identity, __ATOMIC_SEQ_CST
		);
		const uint64_t participant =
			__atomic_load_n(&record->participant, __ATOMIC_SEQ_CST);
		const uint64_t operation =
			__atomic_load_n(&record->operation, __ATOMIC_SEQ_CST);
		if (location == 0 && identity == 0 && participant == 0 &&
		    operation == 0) {
			continue;
		}
		if (location == 0 || identity == 0 ||
		    participant != rebind->old_cp_participant ||
		    operation == 0) {
			return false;
		}
		size_t matches = 0;
		for (size_t index = 0; index < count; ++index) {
			const struct l3b_epoch_claim_expectation *expected =
				&expectations[index];
			matches += expected->cell == cell &&
				   expected->allocation.location == location &&
				   expected->allocation.identity == identity &&
				   expected->operation == operation;
		}
		if (matches != 1) {
			return false;
		}
		++occupied;
	}
	if (occupied != count) {
		return false;
	}
	for (size_t index = 0; index < count; ++index) {
		const uint64_t locator = l3b_instance_claim_location(
			profile, 0, expectations[index].cell
		);
		struct l3b_pool_claim *record =
			(void *)l3b_pool_claim_record(pool, locator);
		__atomic_store_n(
			&record->participant,
			rebind->new_cp_participant,
			__ATOMIC_SEQ_CST
		);
	}
	return true;
}

/*
 * Burn and publish a fresh identity for every participant while closed.
 *
 * The retaining owner has independently fenced the complete old process
 * roster. This changes neither admission nor the layout phase.
 */
static inline bool
l3b_instance_rotate_participants(
	struct l3b_instance_owner *owner,
	uint64_t epoch,
	const uint64_t *old_incarnations,
	uint64_t *new_incarnations,
	size_t count
) {
	if (owner == NULL || old_incarnations == NULL ||
	    new_incarnations == NULL || count == 0) {
		return false;
	}
	struct l3b_instance_view *view = &owner->view;
	if (view->layout == NULL || view->authority == NULL ||
	    view->slots == NULL || count != view->slot_count || epoch == 0 ||
	    (epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) !=
		    L3B_LAYOUT_CLOSED ||
	    __atomic_load_n(&view->authority->gate.state, __ATOMIC_SEQ_CST) !=
		    (epoch | L3B_GATE_CLOSED_BIT)) {
		return false;
	}
	const uint64_t high_water = __atomic_load_n(
		&view->authority->identity_high_water, __ATOMIC_SEQ_CST
	);
	for (size_t index = 0; index < count; ++index) {
		if (old_incarnations[index] == 0 ||
		    old_incarnations[index] > high_water ||
		    __atomic_load_n(
			    &view->slots[index].held_epoch, __ATOMIC_SEQ_CST
		    ) != 0 ||
		    __atomic_load_n(
			    &view->slots[index].incarnation, __ATOMIC_SEQ_CST
		    ) != old_incarnations[index]) {
			return false;
		}
		for (size_t prior = 0; prior < index; ++prior) {
			if (old_incarnations[prior] ==
			    old_incarnations[index]) {
				return false;
			}
		}
	}
	const uint64_t first = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, count
	);
	if (first == 0) {
		return false;
	}
	for (size_t index = 0; index < count; ++index) {
		__atomic_store_n(
			&view->slots[index].incarnation,
			first + index,
			__ATOMIC_SEQ_CST
		);
	}
	for (size_t index = 0; index < count; ++index) {
		new_incarnations[index] = first + index;
	}
	return true;
}

static inline struct l3b_pool_view
l3b_instance_profile_attach_pool(
	const struct l3b_layout_header *layout,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	/* The caller already checked the complete profile before mapping. */
	const uint64_t end = profile->layout.authority.offset +
			     profile->layout.authority.bytes;
	return l3b_pool_attach(
		layout,
		profile->block_table,
		blocks,
		profile->blocks,
		(struct l3b_layout_extent){profile->claim_table,
					   end - profile->claim_table}
	);
}

struct l3b_instance_claim_attempt {
	size_t slot;
	size_t cell;
	size_t block;
	uint64_t epoch;
	uint64_t incarnation;
	uint64_t operation;
	struct l3b_allocation_ref allocation;
};

/*
 * Reserve only from the enrolled launch's own sealed claim cell.
 *
 * The view and pool come from the same checked profile. The caller owns the
 * slot and keeps the sealed cell immutable through every surviving reference.
 * This does not acquire rights to initialize or recycle a cell.
 */
static inline struct l3b_allocation_header *
l3b_instance_claim_block(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	struct l3b_pool_view pool,
	const struct l3b_instance_claim_attempt *attempt
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    attempt == NULL || pool.layout != view->layout ||
	    view->slot_count != profile->participants ||
	    pool.count != profile->blocks ||
	    pool.claim_cells.offset != profile->claim_table ||
	    attempt->slot >= view->slot_count || attempt->epoch == 0 ||
	    attempt->incarnation == 0 || attempt->operation == 0) {
		return NULL;
	}
	const struct l3b_enrollment_slot *slot = &view->slots[attempt->slot];
	if (__atomic_load_n(&slot->incarnation, __ATOMIC_SEQ_CST) !=
		    attempt->incarnation ||
	    __atomic_load_n(&slot->held_epoch, __ATOMIC_SEQ_CST) !=
		    attempt->epoch ||
	    l3b_gate_open_epoch(&view->authority->gate) != attempt->epoch) {
		return NULL;
	}
	const uint64_t locator = l3b_instance_claim_location(
		profile, attempt->slot, attempt->cell
	);
	if (locator == 0 ||
	    pool.claim_cells.bytes != profile->layout.authority.offset +
					      profile->layout.authority.bytes -
					      profile->claim_table) {
		return NULL;
	}
	const struct l3b_pool_claim *record =
		l3b_pool_claim_record(pool, locator);
	if (record == NULL || record->participant != attempt->incarnation ||
	    record->operation != attempt->operation) {
		return NULL;
	}
	return l3b_pool_claim_block(
		pool, attempt->block, locator, attempt->allocation
	);
}

static inline bool
l3b_instance_initialize_pool(
	const struct l3b_instance_view *view, void *context
) {
	const struct l3b_instance_pool_spec *expected = context;
	const struct l3b_instance_profile *profile = expected->profile;
	struct l3b_pool_block *blocks = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_AUTHORITY,
		profile->block_table,
		profile->blocks * sizeof(*blocks),
		_Alignof(struct l3b_pool_block)
	);
	if (blocks == NULL) {
		return false;
	}
	for (size_t idx = 0; idx < profile->blocks; ++idx) {
		blocks[idx].storage = expected->blocks[idx];
	}
	return l3b_instance_profile_attach_pool(
		       view->layout, profile, expected->blocks
	       )
		       .blocks != NULL;
}

/*
 * Initialize fixed block metadata before any participant can attach.
 *
 * The caller supplies one extent per block, in the agreed profile order.
 */
static inline struct l3b_instance_owner
l3b_instance_create_profiled(
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	if (profile == NULL || blocks == NULL ||
	    !l3b_instance_profile_has_pool(profile)) {
		return (struct l3b_instance_owner){.fd = -1};
	}
	struct l3b_instance_pool_spec expected = {profile, blocks};
	return l3b_instance_create(
		profile->mapping_bytes,
		&profile->layout,
		profile->participants,
		l3b_instance_initialize_pool,
		&expected
	);
}

/* Match the entire profile before reading instance authority. */
static inline struct l3b_instance_view
l3b_instance_attach_profiled(
	int fd,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	if (profile == NULL || blocks == NULL ||
	    !l3b_instance_profile_has_pool(profile)) {
		return (struct l3b_instance_view){0};
	}
	const struct l3b_layout_header *layout = l3b_backing_attach(
		fd, profile->mapping_bytes, &profile->layout
	);
	if (layout == NULL) {
		return (struct l3b_instance_view){0};
	}
	struct l3b_instance_view view = {0};
	if (l3b_instance_profile_attach_pool(layout, profile, blocks).blocks !=
	    NULL) {
		view = l3b_instance_open_view(layout, profile->participants);
	}
	if (view.layout == NULL) {
		munmap((void *)layout, profile->mapping_bytes);
	}
	return view;
}
