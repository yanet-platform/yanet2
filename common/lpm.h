#pragma once

/*
 * Longest Prefix Match (LPM) tree used to map a range of n-byte values into
 * 4-byte unsigned one. The tree organized into variable-length page tree
 * where values marked with the special flag.
 *
 * The control plane builds every tree in shared memory, and the dataplane
 * only reads it.
 */

#include <stddef.h>
#include <stdint.h>

#include "memory.h"
#include "memory_address.h"

#define LPM_VALUE_INVALID 0xffffffff
#define LPM_VALUE_FLAG 0x00000001
// A leaf keeps its 32-bit value shifted past the flag bit, so the shift is
// done in 64 bits to keep the value's top bit.
#define LPM_VALUE_SET(value) ((((uint64_t)(value)) << 1) | LPM_VALUE_FLAG)
#define LPM_VALUE_GET(value) ((value) >> 1)
#define LPM_CHUNK_SIZE 16
// Max LPM key size in bytes (IPv6 address).
#define LPM_KEY_SIZE_MAX 16

struct lpm_page;

union lpm_value {
	struct lpm_page *page;
	uint64_t value;
};

struct lpm_page {
	union lpm_value values[256];
};

// TODO chunked storage
struct lpm {
	struct memory_context memory_context;
	struct lpm_page **pages;
	size_t page_count;
};

static inline struct lpm_page *
lpm_page(const struct lpm *lpm, uint32_t page_idx) {
	struct lpm_page **pages = ADDR_OF(&lpm->pages);
	struct lpm_page *chunk = ADDR_OF(&pages[page_idx / LPM_CHUNK_SIZE]);
	return chunk + page_idx % LPM_CHUNK_SIZE;
}

/*
 * Resolves the value of a key from a page of the trie on.
 *
 * A lookup over many keys of one trie resolves its root page once and
 * reads every key from that page: the root is the same for all of them,
 * and a walk that starts at the trie for each key loads it once per key.
 */
static inline uint32_t
lpm_lookup_page(struct lpm_page *page, uint8_t key_size, const uint8_t *key) {
	union lpm_value *value = NULL;

	for (uint8_t hop = 0; hop < key_size; ++hop) {
		value = page->values + key[hop];
		if (value->value & LPM_VALUE_FLAG) {
			break;
		}
		// An intermediate node (flag clear) always has a child page, so
		// the relative pointer is never NULL here — skip the NULL test.
		page = ADDR_OF_NONNULL(&value->page);
	}

	return LPM_VALUE_GET(value->value);
}

static inline uint32_t
lpm_lookup(const struct lpm *lpm, uint8_t key_size, const uint8_t *key) {
	return lpm_lookup_page(lpm_page(lpm, 0), key_size, key);
}

static inline uint32_t
lpm8_lookup(const struct lpm *lpm8, const uint8_t *key) {
	return lpm_lookup(lpm8, 8, key);
}

static inline uint32_t
lpm4_lookup(const struct lpm *lpm4, const uint8_t *key) {
	return lpm_lookup(lpm4, 4, key);
}
