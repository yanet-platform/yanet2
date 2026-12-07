#pragma once

#include "l3b_layout.h"
#include "l3b_root.h"

struct l3b_allocation_ref {
	uint64_t location;
	uint64_t identity;
};

// The identity is immutable from publication through the last release.
struct l3b_allocation_header {
	uint64_t identity;
};

/* Resolve the fixed, contiguous guard roster in the attached mapping. */
static inline const struct l3b_root_guard *
l3b_layout_guards(const struct l3b_layout_header *layout, size_t *count) {
	if (layout == NULL ||
	    layout->roster.bytes % sizeof(struct l3b_root_guard) != 0) {
		return NULL;
	}
	const size_t bytes = (size_t)layout->roster.bytes;
	const struct l3b_root_guard *guards = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_ROSTER,
		layout->roster.offset,
		bytes,
		_Alignof(struct l3b_root_guard)
	);
	if (guards != NULL) {
		*count = bytes / sizeof(*guards);
	}
	return guards;
}

static inline bool
l3b_layout_has_guard(
	const struct l3b_layout_header *layout,
	const struct l3b_root_guard *guard
) {
	size_t count;
	const struct l3b_root_guard *guards = l3b_layout_guards(layout, &count);
	const uintptr_t address = (uintptr_t)guard;
	const uintptr_t first = (uintptr_t)guards;
	return guards != NULL && address >= first &&
	       (address - first) % sizeof(*guards) == 0 &&
	       (address - first) / sizeof(*guards) < count;
}

_Static_assert(sizeof(struct l3b_allocation_ref) == 16, "l3b reference size");
_Static_assert(
	sizeof(struct l3b_allocation_header) == 8, "l3b allocation header size"
);

/*
 * Burn a contiguous identity range before giving any member to a caller.
 *
 * The high-water mark resides in surviving authority storage. One strong
 * CAS bounds each attempt; a contender retries from the new high-water mark.
 * Zero means no range was issued, including on exhaustion.
 */
static inline uint64_t
l3b_allocation_reserve_ids(uint64_t *high_water, uint64_t count) {
	uint64_t last = __atomic_load_n(high_water, __ATOMIC_SEQ_CST);
	if (count == 0 || count > UINT64_MAX - last) {
		return 0;
	}
	uint64_t next = last + count;
	if (!__atomic_compare_exchange_n(
		    high_water,
		    &last,
		    next,
		    false,
		    __ATOMIC_SEQ_CST,
		    __ATOMIC_SEQ_CST
	    )) {
		return 0;
	}
	return last + 1;
}

/*
 * Resolve an exact allocation while the caller holds its location guard.
 *
 * Only an acquired, exclusively held guard may reach the allocation header.
 * Supply the exact block from checked pool geometry, not the whole pool or
 * a span computed from the requested size. Pool ownership is checked
 * separately. A reused location with a different identity must not satisfy an
 * old ref. The caller retains the guard through the last access even after
 * resolution.
 */
static inline const void *
l3b_allocation_resolve_guarded(
	const struct l3b_layout_header *layout,
	const struct l3b_root_guard *guard,
	struct l3b_allocation_ref ref,
	struct l3b_layout_extent block,
	size_t bytes,
	size_t alignment
) {
	if (!l3b_layout_has_guard(layout, guard) || ref.location == 0 ||
	    ref.identity == 0 || ref.location != block.offset ||
	    bytes < sizeof(struct l3b_allocation_header) ||
	    bytes > block.bytes ||
	    alignment < _Alignof(struct l3b_allocation_header) ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) !=
		    ref.location) {
		return NULL;
	}
	if (block.bytes > layout->pools.bytes) {
		return NULL;
	}
	const struct l3b_allocation_header *allocation = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_POOLS,
		block.offset,
		(size_t)block.bytes,
		alignment
	);
	return allocation != NULL && allocation->identity == ref.identity
		       ? allocation
		       : NULL;
}
