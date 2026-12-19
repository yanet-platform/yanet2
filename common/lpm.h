#pragma once

/*
 * Longest Prefix Match (LPM) tree used to map a range of n-byte values into
 * 31-bit unsigned one. The tree organized into variable-length page tree
 * where values marked with the special flag.
 *
 * The control plane builds every tree in shared memory as one array of
 * pages, and the dataplane only reads it, from the first page that its
 * commit resolves.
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
 * the tree, its root.
 */
struct lpm_page {
	uint32_t values[256];
};

/*
 * A tree: its pages in one virtual slice of its owning entity, page 0 the
 * root.
 *
 * The pages link by index alone, so a slice of several extents reads at
 * the base its mapping resolves to. A zeroed tree holds no page.
 */
struct lpm {
	struct memory_context memory_context;
	struct shm_vmap_desc pages;
};

/*
 * Resolves the value of a key from the root page of its tree.
 *
 * Each hop is one load from the root: a child's slot keeps its index
 * shifted past the flag, so half a page times the slot is the child's
 * offset.
 */
static inline uint32_t
lpm_lookup(const struct lpm_page *root, uint8_t key_size, const uint8_t *key) {
	const struct lpm_page *page = root;
	uint32_t slot = 0;

	for (uint8_t hop = 0; hop < key_size; ++hop) {
		slot = page->values[key[hop]];
		if (slot & LPM_VALUE_FLAG) {
			break;
		}
		page = (const struct lpm_page *)((uintptr_t)root +
						 slot * (sizeof(*page) / 2));
	}

	return LPM_VALUE_GET(slot);
}

static inline uint32_t
lpm8_lookup(const struct lpm_page *root, const uint8_t *key) {
	return lpm_lookup(root, 8, key);
}

static inline uint32_t
lpm4_lookup(const struct lpm_page *root, const uint8_t *key) {
	return lpm_lookup(root, 4, key);
}
