/*
 * Lookups of the prefix trees of a forest from each root.
 *
 * The control plane may build several trees into one slice of pages, each
 * from a root of its own, and every child index counts from the first page
 * of the slice. A walk from a further root must resolve its children from
 * that base rather than from its root.
 */

#include "common/lpm.h"

#include <assert.h>
#include <stdint.h>
#include <string.h>

// The slot of a leaf of a value, shifted past the flag as the builder
// stores it.
static uint32_t
leaf(uint32_t value) {
	return value << 1 | LPM_VALUE_FLAG;
}

// The slot of the child page of an index from the first page.
static uint32_t
child(uint32_t index) {
	return index << 1;
}

// Fills every slot of a page with a slot value.
static void
fill(struct lpm_page *page, uint32_t slot) {
	for (size_t idx = 0; idx < 256; ++idx) {
		page->values[idx] = slot;
	}
}

/*
 * A forest of two trees in five pages.
 *
 * The tree of root 0 maps keys from 10 through page 2 to 5. The tree of
 * root 1 maps keys from 20 through page 3 to 9. Page 4 maps every key to 7,
 * where a walk from root 1 would land if it counted page 3 from its root.
 * Every other slot is the invalid mark.
 */
static void
forest(struct lpm_page pages[5]) {
	memset(pages, 0xff, 5 * sizeof(*pages));
	pages[0].values[10] = child(2);
	pages[1].values[20] = child(3);
	fill(&pages[2], leaf(5));
	fill(&pages[3], leaf(9));
	fill(&pages[4], leaf(7));
}

// The tree of the first page resolves its key through its child page.
static void
test_lookup_walks_the_tree_of_the_first_page(void) {
	struct lpm_page pages[5];
	forest(pages);
	const uint8_t key[4] = {10, 1, 2, 3};

	assert(lpm4_lookup(pages, key) == 5);
	assert(lpm_lookup_from(pages, 0, 4, key) == 5);
}

// A further root resolves its child page from the first page.
static void
test_lookup_from_counts_children_from_the_first_page(void) {
	struct lpm_page pages[5];
	forest(pages);
	const uint8_t key[16] = {20, 1, 2, 3};

	assert(lpm_lookup_from(pages, 1, 4, key) == 9);
	assert(lpm_lookup_from(pages, 1, 16, key) == 9);
}

// Each tree maps only its own keys, the other tree's reading as invalid.
static void
test_lookup_from_maps_only_its_tree(void) {
	struct lpm_page pages[5];
	forest(pages);
	const uint8_t first[4] = {10, 1, 2, 3};
	const uint8_t second[4] = {20, 1, 2, 3};

	assert(lpm_lookup_from(pages, 1, 4, first) == LPM_VALUE_INVALID);
	assert(lpm4_lookup(pages, second) == LPM_VALUE_INVALID);
}

// A batch mixes misses, early answers and different keys sharing a child.
static void
test_batch_matches_single_lookup(void) {
	struct lpm_page pages[5];
	forest(pages);
	pages[0].values[11] = child(2);
	pages[0].values[12] = leaf(42);
	pages[2].values[1] = child(3);
	pages[3].values[2] = leaf(0);
	const uint64_t keys[] = {0x0a0102, 0x0b0103, 0x0c0000, 0x0a0000, 0};
	uint32_t results[5];
	lpm_lookup_batch(pages, 3, keys, results, 5);
	for (size_t idx = 0; idx < 5; ++idx) {
		const uint8_t bytes[] = {
			keys[idx] >> 16, keys[idx] >> 8, keys[idx]
		};
		assert(results[idx] == lpm_lookup(pages, 3, bytes));
	}
}

// All widths reach the last byte, including keys with the high bit set.
static void
test_batch_key_widths(void) {
	struct lpm_page pages[8] = {0};
	const uint8_t bytes[] = {0xfe, 1, 2, 3, 4, 5, 6, 7};
	uint64_t key = 0;
	uint32_t result = 42;

	lpm_lookup_batch(pages, 1, &key, &result, 0);
	assert(result == 42);
	for (uint8_t idx = 0; idx < sizeof(bytes); ++idx) {
		key = key << 8 | bytes[idx];
		fill(&pages[idx], leaf(LPM_VALUE_INVALID));
		pages[idx].values[bytes[idx]] = leaf(idx);
		if (idx != 0) {
			pages[idx - 1].values[bytes[idx - 1]] = child(idx);
		}
		lpm_lookup_batch(pages, idx + 1, &key, &result, 1);
		assert(result == idx);
		assert(result == lpm_lookup(pages, idx + 1, bytes));
	}
}

int
main(void) {
	test_batch_key_widths();
	test_batch_matches_single_lookup();
	test_lookup_walks_the_tree_of_the_first_page();
	test_lookup_from_counts_children_from_the_first_page();
	test_lookup_from_maps_only_its_tree();
	return 0;
}
