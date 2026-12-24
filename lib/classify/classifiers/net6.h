#pragma once

#include "common/network.h"
#include "common/shm_vmap.h"

#include "lib/classify/classify.h"

#include <stdint.h>
#include <string.h>

// The top two bits select a class, row, leaf or child page.
// Leaf and child offsets count words from the index root.
#define FILTER_NET6_ROW_MARK 0x40000000u
#define FILTER_NET6_LEAF 0x80000000u
#define FILTER_NET6_CHILD 0xc0000000u
#define FILTER_NET6_OFFSET 0x3fffffffu
#define FILTER_NET6_PAGE_SIZE 128u

struct classify_net6_array {
	struct memory_context *memory_context;
	struct shm_vmap_desc words;
};

/*
 * Each half of a mask is a prefix. A high interval either gives the class
 * directly or selects a table row, with the low interval as its column.
 *
 * A dense table stores one word per cell. A paged table stores a directory
 * of page numbers followed by the distinct pages, aligned to 16 words.
 * Directory entries and classes independently take half a word or a word.
 * A marked high value names a dense row or the first directory entry of
 * the row. The last page of a row is padded with zeroes.
 */
struct classify_attr_net6 {
	struct classify_net6_array hi;
	struct classify_net6_array lo;
	struct classify_net6_array comb;
	uint32_t rows;
	uint32_t columns;
	uint32_t page_count;
	uint8_t wide_pages;
	uint8_t wide_classes;
	uint8_t hi_shift;
	uint8_t lo_shift;
};

// The two indexes and the join table at their mounted addresses. A dense
// table has no page pool.
struct classify_net6_roots {
	const uint32_t *hi;
	const uint32_t *lo;
	const uint32_t *cells;
	union {
		uint32_t columns;
		uint32_t pool_offset;
	};
	// A zero page number width selects the dense table.
	uint8_t page_bytes;
	uint8_t class_bytes;
	uint8_t hi_shift;
	uint8_t lo_shift;
};

/*
 * The root consumes one or two bytes and each child consumes one more.
 * A leaf holds two inclusive starts and the three values they separate.
 *
 * A single boundary repeats its last value, so the second comparison is
 * harmless even at the last address of the half.
 */
static inline uint32_t
classify_net6_half(const uint32_t *words, const uint8_t *addr, int shift) {
	uint64_t key = __builtin_bswap64(*(const net6_half *)addr);
	uint32_t slot = words[key >> shift];
	while (slot >= FILTER_NET6_CHILD) {
		shift -= 8;
		slot =
			words[(slot & FILTER_NET6_OFFSET) +
			      (uint8_t)(key >> shift)];
	}
	if (slot < FILTER_NET6_LEAF) {
		return slot;
	}
	const uint32_t *leaf = words + (slot & FILTER_NET6_OFFSET);
	uint64_t first, second;
	memcpy(&first, leaf, sizeof(first));
	memcpy(&second, leaf + 2, sizeof(second));
	return leaf[4 + (key >= first) + (key >= second)];
}

// Reads an entry from the directory or the page pool.
static inline uint32_t
classify_net6_entry(const uint32_t *words, size_t idx, uint8_t width) {
	if (width == sizeof(uint32_t)) {
		return words[idx];
	}
	uint16_t value;
	memcpy(&value,
	       (const uint8_t *)words + idx * sizeof(value),
	       sizeof(value));
	return value;
}

// Resolves one address, reading the low half only for a split row.
static inline uint32_t
classify_net6_lookup_addr(
	const struct classify_net6_roots *roots, const uint8_t *addr
) {
	uint32_t hi = classify_net6_half(roots->hi, addr, roots->hi_shift);
	if (!(hi & FILTER_NET6_ROW_MARK)) {
		return hi;
	}
	uint32_t lo = classify_net6_half(roots->lo, addr + 8, roots->lo_shift);
	uint32_t row = hi & FILTER_NET6_OFFSET;
	if (roots->page_bytes == 0) {
		return roots->cells[(size_t)row * roots->columns + lo];
	}
	size_t idx = row + lo / FILTER_NET6_PAGE_SIZE;
	size_t page = classify_net6_entry(roots->cells, idx, roots->page_bytes);
	size_t cell = page * FILTER_NET6_PAGE_SIZE + lo % FILTER_NET6_PAGE_SIZE;
	return classify_net6_entry(
		roots->cells + roots->pool_offset, cell, roots->class_bytes
	);
}

// The key getter of whole IPv6 addresses laid out one after another.
static inline const uint8_t *
classify_net6_addr_at(const void *keys, uint32_t idx) {
	return (const uint8_t *)keys + idx * NET6_LEN;
}

/*
 * Resolves the class of every address of a batch, each address read
 * through the key getter, as the single lookup does.
 */
static inline void
classify_net6_lookup_by(
	const struct classify_net6_roots *roots,
	classify_key_get get_key,
	const void *keys,
	uint32_t *results,
	uint32_t count
) {
	// The roots are copied, so the stores into the results cannot reload
	// the rows of the join table.
	const struct classify_net6_roots local = *roots;
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] =
			classify_net6_lookup_addr(&local, get_key(keys, idx));
	}
}

// Resolves the class of every address of a batch held as whole IPv6
// addresses, one after another.
static inline void
classify_net6_lookup(
	const struct classify_net6_roots *roots,
	const uint8_t *addrs,
	uint32_t *results,
	uint32_t count
) {
	classify_net6_lookup_by(
		roots, classify_net6_addr_at, addrs, results, count
	);
}
