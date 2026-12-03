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
	    claim->participant != incarnation || claim->operation == 0 ||
	    block->storage.bytes > SIZE_MAX) {
		return NULL;
	}

	const struct l3b_role_arena *arena = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		block->storage.offset,
		(size_t)block->storage.bytes,
		_Alignof(struct l3b_role_arena)
	);
	if (arena == NULL ||
	    arena->allocation.identity != claim->allocation.identity ||
	    arena->format != expected->arena_format ||
	    arena->role != expected->arena_role ||
	    arena->bytes != block->storage.bytes ||
	    arena->bytes < sizeof(struct l3b_role_arena) ||
	    arena->retirement_offset < sizeof(struct l3b_role_arena) ||
	    arena->retirement_offset > arena->append_offset ||
	    arena->append_offset > arena->bytes ||
	    ref.location < block->storage.offset) {
		return NULL;
	}

	const uint64_t record_offset = ref.location - block->storage.offset;
	if (ref.location % _Alignof(struct l3b_arena_record) != 0 ||
	    record_offset < arena->retirement_offset ||
	    record_offset > arena->append_offset ||
	    expected->record_bytes > arena->append_offset - record_offset ||
	    expected->record_bytes > arena->bytes - record_offset) {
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

/* Every appended record starts on an eight-byte boundary: arena references are
 * two-word aligned and the record head is a 64-bit allocation identity. */
#define L3B_ROLE_ARENA_ALIGNMENT 8u

/* Resolve the permanently claimed role arena of one block.
 *
 * The arena is written only by the process that holds the slot-0 claim of its
 * block: the claim identity and the arena's own allocation identity must agree,
 * so a reopened or reassigned block is refused rather than appended into. */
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
	    claim->participant != incarnation ||
	    block->storage.bytes > SIZE_MAX ||
	    block->storage.bytes < sizeof(struct l3b_role_arena)) {
		return NULL;
	}
	struct l3b_role_arena *arena = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		block->storage.offset,
		(size_t)block->storage.bytes,
		_Alignof(struct l3b_role_arena)
	);
	if (arena == NULL ||
	    arena->allocation.identity != claim->allocation.identity ||
	    arena->format != format || arena->role != role ||
	    arena->bytes != block->storage.bytes ||
	    arena->bytes < sizeof(struct l3b_role_arena) ||
	    arena->retirement_offset < sizeof(struct l3b_role_arena) ||
	    arena->retirement_offset > arena->append_offset ||
	    arena->append_offset > arena->bytes) {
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
	    bytes < sizeof(struct l3b_role_arena) || bytes > SIZE_MAX ||
	    __atomic_load_n(&arena->allocation.identity, __ATOMIC_SEQ_CST) !=
		    0 ||
	    __atomic_load_n(&arena->format, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	arena->allocation.identity = claim->allocation.identity;
	arena->role = role;
	arena->bytes = (uint64_t)bytes;
	arena->append_offset = sizeof(struct l3b_role_arena);
	arena->retirement_offset = sizeof(struct l3b_role_arena);
	/* The format is the seal: it is visible only after every field above.
	 */
	__atomic_store_n(&arena->format, format, __ATOMIC_SEQ_CST);

	return true;
}

/* Seal a role arena whose identity a claim has already written.
 *
 * l3b_pool_claim_block stores the reserved identity in the payload, and the
 * payload is the arena's first word, so the arena is already claimed when this
 * runs. The seal therefore accepts exactly that identity instead of demanding a
 * blank one, and refuses any other: a different word means the arena belongs to
 * another claim. The format is still the seal and the last write.
 *
 * The recorded length is a 32-bit field, so a longer extent is refused here
 * instead of being stored short. */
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
	__atomic_store_n(&arena->format, format, __ATOMIC_SEQ_CST);

	return true;
}

/* Append one aligned record and return its byte offset, or 0 when it does not
 * fit.
 *
 * The writer domain is single-writer, so the cursor is read, checked and stored
 * under that invariant; there is no compare/exchange loop pretending to be
 * lock-free. Every step is checked arithmetic, and an offset is never returned
 * twice inside an open epoch. */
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

/* Advance the retirement frontier to `end`.
 *
 * Records below the frontier hold nothing a reader may still follow. The
 * frontier only moves forward and must land exactly on the append cursor, so a
 * retirement can neither claim space that was never appended, reopen retired
 * space, nor cut a record in half.
 *
 * shortcut: retirement is per append batch, not per record, because the arena
 * carries no record table; upgrade when a caller needs to retire one record
 * while appending another. */
static inline bool
l3b_role_arena_retire(struct l3b_role_arena *arena, uint64_t end) {
	if (arena == NULL || end % L3B_ROLE_ARENA_ALIGNMENT != 0 ||
	    end < sizeof(struct l3b_role_arena)) {
		return false;
	}
	uint64_t expected =
		__atomic_load_n(&arena->retirement_offset, __ATOMIC_SEQ_CST);
	if (end < expected || end != arena->append_offset) {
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
