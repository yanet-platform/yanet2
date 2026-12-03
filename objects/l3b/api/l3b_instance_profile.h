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
 * The caller supplies profile->blocks extents in out-of-band profile order.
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
