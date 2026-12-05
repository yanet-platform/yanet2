#pragma once

#include "l3b_allocation.h"

struct l3b_pool_block {
	struct l3b_layout_extent storage;
	uint64_t claim;
};

struct l3b_pool_claim {
	struct l3b_allocation_ref allocation;
	uint64_t participant;
	uint64_t operation;
};

struct l3b_epoch_claim_expectation {
	size_t cell;
	size_t block;
	struct l3b_allocation_ref allocation;
	uint64_t operation;
	bool terminal;
};

struct l3b_pool_view {
	const struct l3b_layout_header *layout;
	struct l3b_pool_block *blocks;
	size_t count;
	struct l3b_layout_extent claim_cells;
};

_Static_assert(sizeof(struct l3b_pool_block) == 24, "l3b block size");
_Static_assert(
	offsetof(struct l3b_pool_block, claim) == 16, "l3b claim offset"
);
_Static_assert(sizeof(struct l3b_pool_claim) == 32, "l3b claim record size");

/*
 * Bind one table of disjoint blocks to an attached mapping.
 *
 * The independently known table location and block geometry come from the
 * instance profile. Geometry remains immutable for the lifetime of the view.
 */
static inline struct l3b_pool_view
l3b_pool_attach(
	const struct l3b_layout_header *layout,
	uint64_t table,
	const struct l3b_layout_extent *expected,
	size_t count,
	struct l3b_layout_extent claim_cells
) {
	struct l3b_pool_view invalid = {0};
	if (layout == NULL || expected == NULL || count == 0 ||
	    count > SIZE_MAX / sizeof(struct l3b_pool_block)) {
		return invalid;
	}
	struct l3b_pool_block *blocks = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_AUTHORITY,
		table,
		count * sizeof(*blocks),
		_Alignof(struct l3b_pool_block)
	);
	if (blocks == NULL ||
	    claim_cells.offset != table + count * sizeof(*blocks) ||
	    claim_cells.bytes == 0 || claim_cells.bytes > SIZE_MAX ||
	    claim_cells.bytes % sizeof(struct l3b_pool_claim) != 0 ||
	    l3b_layout_resolve(
		    layout,
		    L3B_LAYOUT_AUTHORITY,
		    claim_cells.offset,
		    (size_t)claim_cells.bytes,
		    _Alignof(struct l3b_pool_claim)
	    ) == NULL) {
		return invalid;
	}
	uint64_t end = layout->pools.offset;
	for (size_t idx = 0; idx < count; ++idx) {
		struct l3b_layout_extent block = blocks[idx].storage;
		if (block.offset < end ||
		    block.offset != expected[idx].offset ||
		    block.bytes != expected[idx].bytes ||
		    block.bytes < sizeof(struct l3b_allocation_header) ||
		    block.bytes > layout->pools.bytes ||
		    l3b_layout_resolve(
			    layout,
			    L3B_LAYOUT_POOLS,
			    block.offset,
			    (size_t)block.bytes,
			    _Alignof(struct l3b_allocation_header)
		    ) == NULL) {
			return invalid;
		}
		end = block.offset + block.bytes;
	}
	return (struct l3b_pool_view){layout, blocks, count, claim_cells};
}

/* Attached blocks are ordered by offset; an interior offset is not a block. */
static inline const struct l3b_pool_block *
l3b_pool_find_block(struct l3b_pool_view pool, uint64_t location) {
	if (pool.blocks == NULL || location == 0) {
		return NULL;
	}
	size_t first = 0;
	size_t end = pool.count;
	while (first < end) {
		size_t middle = first + (end - first) / 2;
		const struct l3b_pool_block *block = &pool.blocks[middle];
		if (block->storage.offset == location) {
			return block;
		}
		if (block->storage.offset < location) {
			first = middle + 1;
		} else {
			end = middle;
		}
	}
	return NULL;
}

static inline const struct l3b_pool_claim *
l3b_pool_claim_record(struct l3b_pool_view pool, uint64_t locator) {
	if (pool.blocks == NULL || locator == 0 ||
	    locator < pool.claim_cells.offset) {
		return NULL;
	}
	const uint64_t index_bytes = locator - pool.claim_cells.offset;
	if (index_bytes >= pool.claim_cells.bytes ||
	    index_bytes % sizeof(struct l3b_pool_claim) != 0) {
		return NULL;
	}
	return l3b_layout_resolve(
		pool.layout,
		L3B_LAYOUT_AUTHORITY,
		locator,
		sizeof(struct l3b_pool_claim),
		_Alignof(struct l3b_pool_claim)
	);
}

/*
 * Locate the payload for a sealed claim before changing block ownership.
 *
 * Block metadata comes from the checked pool table. The operation owns or
 * pins the claim cell in the same mapping and keeps it immutable. Neither
 * its locator nor its allocation identity may be recycled while reachable.
 */
static inline struct l3b_allocation_header *
l3b_pool_claim_payload(
	struct l3b_pool_view pool,
	const struct l3b_pool_block *block,
	uint64_t locator,
	struct l3b_allocation_ref expected
) {
	const struct l3b_layout_header *layout = pool.layout;
	if (layout == NULL || block == NULL || expected.location == 0 ||
	    expected.identity == 0 ||
	    expected.location != block->storage.offset ||
	    block->storage.bytes < sizeof(struct l3b_allocation_header) ||
	    block->storage.bytes > layout->pools.bytes) {
		return NULL;
	}
	const struct l3b_pool_claim *record =
		l3b_pool_claim_record(pool, locator);
	if (record == NULL ||
	    record->allocation.location != expected.location ||
	    record->allocation.identity != expected.identity ||
	    record->participant == 0 || record->operation == 0) {
		return NULL;
	}
	return l3b_layout_resolve(
		layout,
		L3B_LAYOUT_POOLS,
		expected.location,
		(size_t)block->storage.bytes,
		_Alignof(struct l3b_allocation_header)
	);
}

/*
 * Grant the claiming operation exclusive write access to a free block.
 *
 * The caller proves slot ownership before this pool primitive. Install the
 * sealed record before writing any payload, then seal the payload before
 * publishing a root that permits readers to acquire it.
 */
static inline struct l3b_allocation_header *
l3b_pool_claim_block(
	struct l3b_pool_view pool,
	size_t index,
	uint64_t locator,
	struct l3b_allocation_ref expected
) {
	if (pool.blocks == NULL || index >= pool.count) {
		return NULL;
	}
	struct l3b_pool_block *block = &pool.blocks[index];
	struct l3b_allocation_header *payload =
		l3b_pool_claim_payload(pool, block, locator, expected);
	uint64_t free_token = 0;
	if (payload == NULL || !__atomic_compare_exchange_n(
				       &block->claim,
				       &free_token,
				       locator,
				       false,
				       __ATOMIC_SEQ_CST,
				       __ATOMIC_SEQ_CST
			       )) {
		return NULL;
	}
	payload->identity = expected.identity;
	return payload;
}

/*
 * Release an exact claim only after detachment and exclusive settlement.
 *
 * The caller holds exclusive settlement rights, has detached every acquire
 * route and ended structural and dependency rights. It keeps those conditions
 * true through the switch to free. Skip payload identity only if there is
 * proof the reservation was never published and its writer cannot resume:
 * the claim may have been installed before the first payload store.
 */
static inline bool
l3b_pool_release_detached(
	struct l3b_pool_view pool,
	size_t index,
	uint64_t locator,
	struct l3b_allocation_ref expected,
	bool initialized
) {
	if (pool.blocks == NULL || index >= pool.count) {
		return false;
	}
	struct l3b_pool_block *block = &pool.blocks[index];
	size_t guard_count = 0;
	const struct l3b_root_guard *guards =
		l3b_layout_guards(pool.layout, &guard_count);
	if (locator == 0 ||
	    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) != locator ||
	    !l3b_root_guards_clear(guards, guard_count, expected.location)) {
		return false;
	}
	const struct l3b_allocation_header *payload =
		l3b_pool_claim_payload(pool, block, locator, expected);
	return payload != NULL &&
	       (!initialized || payload->identity == expected.identity) &&
	       __atomic_compare_exchange_n(
		       &block->claim,
		       &locator,
		       0,
		       false,
		       __ATOMIC_SEQ_CST,
		       __ATOMIC_SEQ_CST
	       );
}

/* A formerly published allocation must still match its payload identity. */
static inline bool
l3b_pool_release_retired(
	struct l3b_pool_view pool,
	size_t index,
	uint64_t locator,
	struct l3b_allocation_ref expected
) {
	return l3b_pool_release_detached(pool, index, locator, expected, true);
}
