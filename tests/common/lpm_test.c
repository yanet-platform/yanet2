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
#include <stdlib.h>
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

// Returns a number below a bound, the same ones on every run.
static uint32_t
draw(uint32_t bound) {
	static uint64_t state = 1;
	state = state * 6364136223846793005u + 1442695040888963407u;
	return (uint32_t)(state >> 33) % bound;
}

/*
 * Grows a random tree and returns a key below each of its pages.
 *
 * Every page but the first hangs below the one before it or below any other,
 * so walks of every length up to all eight bytes of a key occur.
 */
static void
grow(struct lpm_page *pages, uint64_t *keys, uint32_t count) {
	uint32_t level[64] = {0};
	for (uint32_t page = 0; page < count; ++page) {
		for (size_t idx = 0; idx < 256; ++idx) {
			pages[page].values[idx] = leaf(draw(1u << 31));
		}
		uint8_t key[8];
		for (size_t idx = 0; idx < sizeof(key); ++idx) {
			key[idx] = draw(256);
		}
		if (page > 0) {
			uint32_t parent = draw(4) ? page - 1 : draw(page);
			if (level[parent] == 7) {
				parent = 0;
			}
			level[page] = level[parent] + 1;
			uint8_t *byte = &key[level[parent]];
			memcpy(key, &keys[parent], level[parent]);
			while (!(pages[parent].values[*byte] & LPM_VALUE_FLAG)
			) {
				*byte = draw(256);
			}
			pages[parent].values[*byte] = child(page);
		}
		memcpy(&keys[page], key, sizeof(key));
	}
}

// A batch of any length resolves each key as its single lookup does, and
// reports every bit the values have.
static void
test_lookup_batch_resolves_what_single_lookups_do(void) {
	struct lpm_page *pages = malloc(64 * sizeof(*pages));
	assert(pages != NULL);
	for (uint32_t tree = 0; tree < 200; ++tree) {
		uint64_t roots[64];
		grow(pages, roots, 64);
		for (uint32_t count = LPM8_LANES; count <= 70; ++count) {
			uint64_t keys[70];
			uint32_t values[70];
			uint32_t bits = 0;
			for (uint32_t idx = 0; idx < count; ++idx) {
				keys[idx] = roots[draw(64)];
			}
			uint32_t seen =
				lpm8_lookup_batch(pages, keys, values, count);
			for (uint32_t idx = 0; idx < count; ++idx) {
				const uint8_t *key =
					(const uint8_t *)&keys[idx];
				assert(values[idx] == lpm8_lookup(pages, key));
				bits |= values[idx];
			}
			assert(seen == bits);
		}
	}
	free(pages);
}

int
main(void) {
	test_lookup_walks_the_tree_of_the_first_page();
	test_lookup_from_counts_children_from_the_first_page();
	test_lookup_from_maps_only_its_tree();
	test_lookup_batch_resolves_what_single_lookups_do();
	return 0;
}
