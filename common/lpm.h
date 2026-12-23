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

// A class tree keeps the memory context out of the module's fixed header.
struct lpm_class_tree {
	struct memory_context *memory_context;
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

// Resolve packed keys one byte at a time across the batch.
//
// Each host-order word holds one to eight significant bytes at the low
// end. Read the most significant of these first, keeping early answers
// in place while other keys follow their next page.
static inline void
lpm_lookup_batch(
	const struct lpm_page *base,
	uint8_t key_size,
	const uint64_t *keys,
	uint32_t *results,
	uint32_t count
) {
	uint32_t shift = (key_size - 1) * 8;
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] = base->values[(uint8_t)(keys[idx] >> shift)];
	}
	while (shift != 0) {
		shift -= 8;
		for (uint32_t idx = 0; idx < count; ++idx) {
			uint32_t slot = results[idx];
			if (!(slot & LPM_VALUE_FLAG)) {
				const struct lpm_page *page =
					base + (slot >> 1);
				results[idx] =
					page->values[(uint8_t)(keys[idx] >>
							       shift)];
			}
		}
	}
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] = LPM_VALUE_GET(results[idx]);
	}
}
