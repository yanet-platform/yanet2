#pragma once

#include "l3b_instance_profile.h"

struct l3b_arena_record {
	struct l3b_allocation_header allocation;
	uint32_t format;
	uint32_t bytes;
	uint64_t operation;
	uint64_t state;
};

struct l3b_role_arena {
	struct l3b_allocation_header allocation;
	uint64_t format;
	uint32_t role;
	uint32_t bytes;
	uint64_t append_offset;
	uint64_t retirement_offset;
};

struct l3b_arena_record_expectation {
	size_t role_block;
	size_t claim_cell;
	uint64_t arena_format;
	uint32_t arena_role;
	uint32_t record_format;
	uint32_t record_bytes;
	uint64_t record_operation;
};

_Static_assert(sizeof(struct l3b_arena_record) == 32, "l3b arena record size");
_Static_assert(
	offsetof(struct l3b_arena_record, format) == 8,
	"l3b arena record format offset"
);
_Static_assert(
	offsetof(struct l3b_arena_record, operation) == 16,
	"l3b arena record operation offset"
);
_Static_assert(
	offsetof(struct l3b_arena_record, state) == 24,
	"l3b arena record state offset"
);
_Static_assert(sizeof(struct l3b_role_arena) == 40, "l3b role arena size");
_Static_assert(
	offsetof(struct l3b_role_arena, format) == 8,
	"l3b role arena format offset"
);
_Static_assert(
	offsetof(struct l3b_role_arena, role) == 16,
	"l3b role arena role offset"
);
_Static_assert(
	offsetof(struct l3b_role_arena, bytes) == 20,
	"l3b role arena bytes offset"
);
_Static_assert(
	offsetof(struct l3b_role_arena, append_offset) == 24,
	"l3b role arena append offset"
);
_Static_assert(
	offsetof(struct l3b_role_arena, retirement_offset) == 32,
	"l3b role arena retirement offset"
);

/* A pool block must contain the entire header before any arena field is read.
 */
static inline struct l3b_role_arena *
l3b_role_arena_header(
	const struct l3b_layout_header *layout, struct l3b_layout_extent storage
) {
	if (storage.bytes < sizeof(struct l3b_role_arena) ||
	    storage.bytes > SIZE_MAX) {
		return NULL;
	}
	return l3b_layout_resolve(
		layout,
		L3B_LAYOUT_POOLS,
		storage.offset,
		(size_t)storage.bytes,
		_Alignof(struct l3b_role_arena)
	);
}

static inline const struct l3b_arena_record *
l3b_arena_record_resolve_exact(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	const struct l3b_arena_record_expectation *expected
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || expected == NULL || expected->role_block == 7 ||
	    expected->role_block >= profile->blocks || view->slot_count == 0 ||
	    view->slot_count != profile->participants ||
	    expected->claim_cell >= profile->claims_per_participant ||
	    expected->arena_format == 0 || expected->record_format == 0 ||
	    expected->record_bytes < sizeof(struct l3b_arena_record) ||
	    ref.location == 0 || ref.identity == 0) {
		return NULL;
	}

	struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.layout != view->layout ||
	    pool.count != profile->blocks ||
	    pool.claim_cells.offset != profile->claim_table) {
		return NULL;
	}

	const struct l3b_pool_block *block = &pool.blocks[expected->role_block];
	const uint64_t locator =
		l3b_instance_claim_location(profile, 0, expected->claim_cell);
	const struct l3b_pool_claim *claim =
		l3b_pool_claim_record(pool, locator);
	const uint64_t incarnation =
		__atomic_load_n(&view->slots[0].incarnation, __ATOMIC_SEQ_CST);
	if (locator == 0 || claim == NULL || incarnation == 0 ||
	    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) != locator ||
	    claim->allocation.location != block->storage.offset ||
	    claim->allocation.identity == 0 ||
	    claim->participant != incarnation || claim->operation == 0) {
		return NULL;
	}

	const struct l3b_role_arena *arena =
		l3b_role_arena_header(view->layout, block->storage);
	if (arena == NULL ||
	    __atomic_load_n(&arena->format, __ATOMIC_ACQUIRE) !=
		    expected->arena_format ||
	    arena->allocation.identity != claim->allocation.identity ||
	    arena->role != expected->arena_role ||
	    arena->bytes != block->storage.bytes ||
	    ref.location < block->storage.offset) {
		return NULL;
	}

	const uint64_t record_offset = ref.location - block->storage.offset;
	const uint64_t retired =
		__atomic_load_n(&arena->retirement_offset, __ATOMIC_SEQ_CST);
	const uint64_t appended =
		__atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (ref.location % _Alignof(struct l3b_arena_record) != 0 ||
	    retired < sizeof(*arena) || appended > arena->bytes ||
	    record_offset < retired || record_offset > appended ||
	    expected->record_bytes > appended - record_offset) {
		return NULL;
	}

	const struct l3b_arena_record *record = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		ref.location,
		expected->record_bytes,
		_Alignof(struct l3b_arena_record)
	);
	return record != NULL && record->allocation.identity == ref.identity &&
			       record->format == expected->record_format &&
			       record->bytes == expected->record_bytes &&
			       record->operation == expected->record_operation
		       ? record
		       : NULL;
}

/* Resolve one exact sealed record from its permanently claimed role arena. */
static inline const struct l3b_arena_record *
l3b_arena_record_resolve_guarded(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_root_guard *guard,
	struct l3b_allocation_ref ref,
	const struct l3b_arena_record_expectation *expected
) {
	if (view == NULL || view->layout == NULL ||
	    !l3b_layout_has_guard(view->layout, guard) ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) !=
		    ref.location) {
		return NULL;
	}
	return l3b_arena_record_resolve_exact(
		view, profile, blocks, ref, expected
	);
}

/* Record offsets meet the alignment of the 64-bit allocation identity. */
#define L3B_ROLE_ARENA_ALIGNMENT 8u

/* Resolve the permanently claimed role arena of one block.
 *
 * The arena is written only by the process that holds the slot-0 claim of its
 * block. The claim and the sealed header must name the same allocation. */
static inline struct l3b_role_arena *
l3b_role_arena_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t role_block,
	uint32_t role,
	uint64_t format
) {
	/* Block 7 is the dataplane-owned launch roster, never a role arena. */
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || view->authority == NULL || role_block == 7 ||
	    role_block >= profile->blocks ||
	    profile->blocks > SIZE_MAX / sizeof(struct l3b_pool_block) ||
	    format == 0) {
		return NULL;
	}
	struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.layout != view->layout ||
	    pool.count != profile->blocks ||
	    pool.claim_cells.offset != profile->claim_table) {
		return NULL;
	}
	struct l3b_pool_block *block = &pool.blocks[role_block];
	const uint64_t locator =
		l3b_instance_claim_location(profile, 0, role_block);
	const struct l3b_pool_claim *claim =
		l3b_pool_claim_record(pool, locator);
	const uint64_t incarnation =
		__atomic_load_n(&view->slots[0].incarnation, __ATOMIC_SEQ_CST);
	if (locator == 0 || claim == NULL || incarnation == 0 ||
	    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) != locator ||
	    claim->allocation.location != block->storage.offset ||
	    claim->allocation.identity == 0 ||
	    claim->participant != incarnation) {
		return NULL;
	}
	struct l3b_role_arena *arena =
		l3b_role_arena_header(view->layout, block->storage);
	if (arena == NULL ||
	    __atomic_load_n(&arena->format, __ATOMIC_ACQUIRE) != format ||
	    arena->allocation.identity != claim->allocation.identity ||
	    arena->role != role || arena->bytes != block->storage.bytes) {
		return NULL;
	}
	const uint64_t retired =
		__atomic_load_n(&arena->retirement_offset, __ATOMIC_SEQ_CST);
	const uint64_t appended =
		__atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (retired < sizeof(*arena) || retired > appended ||
	    appended > arena->bytes) {
		return NULL;
	}

	return arena;
}

/* Initialize a claimed role arena for the first time.
 *
 * Only a blank arena is initialized: the caller proved the claim, and the blank
 * check makes a second initialization of a live arena a refusal instead of a
 * silent reset of its append order. */
static inline bool
l3b_role_arena_init(
	struct l3b_role_arena *arena,
	const struct l3b_pool_claim *claim,
	uint32_t role,
	uint64_t format,
	uint64_t bytes
) {
	if (arena == NULL || claim == NULL || format == 0 ||
	    claim->allocation.identity == 0 ||
	    claim->allocation.location == 0 ||
	    bytes < sizeof(struct l3b_role_arena) || bytes > UINT32_MAX ||
	    __atomic_load_n(&arena->allocation.identity, __ATOMIC_SEQ_CST) !=
		    0 ||
	    __atomic_load_n(&arena->format, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	arena->allocation.identity = claim->allocation.identity;
	arena->role = role;
	arena->bytes = (uint32_t)bytes;
	arena->append_offset = sizeof(struct l3b_role_arena);
	arena->retirement_offset = sizeof(struct l3b_role_arena);
	__atomic_store_n(&arena->format, format, __ATOMIC_RELEASE);

	return true;
}

/* Seal a role arena whose identity a claim has already written.
 *
 * The existing identity must match the claim. Publish the format last so
 * readers can acquire a complete header. */
static inline bool
l3b_role_arena_seal(
	struct l3b_role_arena *arena,
	const struct l3b_pool_claim *claim,
	uint32_t role,
	uint64_t format,
	uint64_t bytes
) {
	if (arena == NULL || claim == NULL || format == 0 ||
	    claim->allocation.identity == 0 ||
	    claim->allocation.location == 0 ||
	    bytes < sizeof(struct l3b_role_arena) || bytes > UINT32_MAX ||
	    __atomic_load_n(&arena->allocation.identity, __ATOMIC_SEQ_CST) !=
		    claim->allocation.identity ||
	    __atomic_load_n(&arena->format, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	arena->role = role;
	arena->bytes = (uint32_t)bytes;
	arena->append_offset = sizeof(struct l3b_role_arena);
	arena->retirement_offset = sizeof(struct l3b_role_arena);
	__atomic_store_n(&arena->format, format, __ATOMIC_RELEASE);

	return true;
}

/* Reserve space for an aligned record, or return 0 when it does not fit.
 *
 * Reserving space neither initializes nor publishes the record. The sole
 * writer does not reuse an offset in the same epoch. */
static inline uint64_t
l3b_role_arena_append(struct l3b_role_arena *arena, uint64_t record_bytes) {
	const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
	if (arena == NULL || record_bytes == 0 ||
	    record_bytes % alignment != 0) {
		return 0;
	}
	const uint64_t current =
		__atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (current < sizeof(struct l3b_role_arena) || current > arena->bytes ||
	    current > UINT64_MAX - (alignment - 1)) {
		return 0;
	}
	const uint64_t offset =
		(current + alignment - 1) / alignment * alignment;
	if (offset > arena->bytes || record_bytes > arena->bytes - offset) {
		return 0;
	}
	__atomic_store_n(
		&arena->append_offset, offset + record_bytes, __ATOMIC_SEQ_CST
	);

	return offset;
}

/* Retire the entire appended batch after its readers have left.
 *
 * Retirement moves only forward and ends at the published append frontier.
 * shortcut: retirement is per batch; upgrade when callers need to retire
 * individual records. */
static inline bool
l3b_role_arena_retire(struct l3b_role_arena *arena, uint64_t end) {
	if (arena == NULL || end % L3B_ROLE_ARENA_ALIGNMENT != 0 ||
	    end < sizeof(struct l3b_role_arena)) {
		return false;
	}
	uint64_t expected =
		__atomic_load_n(&arena->retirement_offset, __ATOMIC_SEQ_CST);
	if (end < expected ||
	    end != __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST)) {
		return false;
	}

	return __atomic_compare_exchange_n(
		&arena->retirement_offset,
		&expected,
		end,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}
