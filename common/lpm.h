#pragma once

/*
 * Longest Prefix Match (LPM) tree used to map a range of n-byte values into
 * 31-bit unsigned one. The tree organized into variable-length page tree
 * where values marked with the special flag.
 *
 * The control plane builds every tree in shared memory as one array of
 * pages, and the dataplane only reads it, from the address that the mount of
 * the owning entity gives the pages.
 */

#include <stddef.h>
#include <stdint.h>

#include "memory.h"
#include "shm_vmap.h"

// A slot of all ones, which an empty page holds, reads as this value.
#define LPM_VALUE_INVALID 0x7fffffff
#define LPM_VALUE_FLAG 0x00000001
// A leaf keeps its 31-bit value shifted past the flag bit.
#define LPM_VALUE_GET(value) ((value) >> 1)
// Max LPM key size in bytes (IPv6 address).
#define LPM_KEY_SIZE_MAX 16

/*
 * A page of a tree: a slot for each value of one key byte.
 *
 * A slot with the flag holds a value shifted past it. One without holds the
 * index of its child page shifted past it, counted from the first page of
 * the slice, whichever root leads to it.
 */
struct lpm_page {
	uint32_t values[256];
};

/*
 * A tree: its pages in one virtual slice of its owning entity, page 0 the
 * root. Further roots may start trees of their own in the same pages.
 *
 * The pages link by index alone, so a slice of several extents reads at
 * the address it is mapped at. A zeroed tree holds no page.
 */
struct lpm {
	struct memory_context memory_context;
	struct shm_vmap_desc pages;
};

/*
 * Resolves the value of a key in the tree of a root page.
 *
 * The pages may hold a forest: further trees in the same slice, each from
 * a root page of its own, which the control plane names by its index. A
 * child's slot keeps its index from the base shifted past the flag,
 * whichever root the walk starts from, so each hop is one load from the
 * base: half a page times the slot is the child's offset.
 */
static inline uint32_t
lpm_lookup_from(
	const struct lpm_page *base,
	uint32_t root,
	uint8_t key_size,
	const uint8_t *key
) {
	const struct lpm_page *page = base + root;
	uint32_t slot = 0;

	for (uint8_t hop = 0; hop < key_size; ++hop) {
		slot = page->values[key[hop]];
		if (slot & LPM_VALUE_FLAG) {
			break;
		}
		page = (const struct lpm_page *)((uintptr_t)base +
						 slot * (sizeof(*page) / 2));
	}

	return LPM_VALUE_GET(slot);
}

// Resolves the value of a key in the tree of the first page.
static inline uint32_t
lpm_lookup(const struct lpm_page *base, uint8_t key_size, const uint8_t *key) {
	return lpm_lookup_from(base, 0, key_size, key);
}

static inline uint32_t
lpm8_lookup(const struct lpm_page *base, const uint8_t *key) {
	return lpm_lookup(base, 8, key);
}

static inline uint32_t
lpm4_lookup(const struct lpm_page *base, const uint8_t *key) {
	return lpm_lookup(base, 4, key);
}

// How many walks of a batch run side by side.
#define LPM8_LANES 4

_Static_assert(LPM8_LANES == 4, "the end of a group is tested lane by lane");

/*
 * Resolves the values of eight-byte keys, several walks side by side, and
 * returns the bitwise or of the values. Takes at least one group of keys.
 *
 * Where a walk ends depends on its key, and a wrong guess of it shows only
 * after all the loads of the walk. The walks of a group therefore end
 * together, after no fewer steps than any group before took: a walk that is at
 * its leaf reads it again. So the end is mostly foreseen, and the loads of one
 * group do not wait for those of another.
 */
static __attribute__((noinline, unused)) uint32_t
lpm8_lookup_batch(
	const struct lpm_page *base,
	const uint64_t *keys,
	uint32_t *values,
	uint32_t count
) {
	const uint32_t *slots = base->values;
	uint32_t steps = 1;
	uint32_t seen = 0;

	for (uint32_t idx = 0; idx < count; idx += LPM8_LANES) {
		// The last group takes keys of the one before to be full.
		if (count - idx < LPM8_LANES) {
			idx = count - LPM8_LANES;
		}
		const uint8_t *key = (const uint8_t *)(keys + idx);
		uint64_t at[LPM8_LANES];
		uint32_t slot[LPM8_LANES];

#pragma GCC unroll 4
		for (uint32_t lane = 0; lane < LPM8_LANES; ++lane) {
			at[lane] = key[lane * sizeof(*keys)];
			slot[lane] = slots[at[lane]];
		}
		uint32_t step = 1;
		for (; step < steps ||
		       (step < sizeof(*keys) && !(slot[0] & slot[1] & slot[2] &
						  slot[3] & LPM_VALUE_FLAG));
		     ++step) {
#pragma GCC unroll 4
			for (uint32_t lane = 0; lane < LPM8_LANES; ++lane) {
				// A child slot is twice the index of its page.
				uint64_t next =
					(uint64_t)slot[lane] * 128 +
					key[lane * sizeof(*keys) + step];
				// The compiler cannot see through this, and
				// so makes the choice below without a jump.
				__asm__("" : "+r"(next));
				at[lane] = slot[lane] & LPM_VALUE_FLAG
						   ? at[lane]
						   : next;
				slot[lane] = slots[at[lane]];
			}
		}
		steps = step;
#pragma GCC unroll 4
		for (uint32_t lane = 0; lane < LPM8_LANES; ++lane) {
			values[idx + lane] = LPM_VALUE_GET(slot[lane]);
			seen |= slot[lane];
		}
	}

	return LPM_VALUE_GET(seen);
}
