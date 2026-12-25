#pragma once

/*
 * Longest Prefix Match (LPM) tree used to map a range of n-byte values into
 * 4-byte unsigned one. The tree organized into variable-length page tree
 * where values marked with the special flag.
 *
 * Inserted ranges cannot be deleted. Inserting a range overwrites the values
 * of every key it covers, so on overlap the last insert wins.
 */

#include <errno.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>

#include <string.h>

#include "key.h"
#include "memory.h"
#include "memory_address.h"
#include "numutils.h"
#include "value.h"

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
 * The number of entries the chunk directory holds for a chunk count.
 *
 * The directory grows to the next power of two, so a tree build copies
 * amortised O(1) offsets per chunk. The capacity is derived from the page
 * count alone, so the growth and the free agree on the size without a
 * stored field.
 */
static inline size_t
lpm_chunk_capacity(size_t chunk_count) {
	return chunk_count ? next_power_of_two(chunk_count) : 0;
}

static inline int
lpm_new_page(struct lpm *lpm, union lpm_value *value) {
	if (!(lpm->page_count % LPM_CHUNK_SIZE)) {
		size_t old_chunk_count = lpm->page_count / LPM_CHUNK_SIZE;
		size_t old_capacity = lpm_chunk_capacity(old_chunk_count);
		bool grow = old_chunk_count == old_capacity;
		size_t new_capacity = lpm_chunk_capacity(old_chunk_count + 1);

		struct memory_context *memory_context = &lpm->memory_context;

		struct lpm_page **old_pages = ADDR_OF(&lpm->pages);
		struct lpm_page **pages = old_pages;
		if (grow) {
			pages = (struct lpm_page **)memory_balloc(
				memory_context,
				sizeof(struct lpm_page *) * new_capacity
			);
			if (pages == NULL) {
				errno = ENOMEM;
				return -1;
			}
		}

		struct lpm_page *page = (struct lpm_page *)memory_balloc(
			memory_context, sizeof(struct lpm_page) * LPM_CHUNK_SIZE
		);
		if (page == NULL) {
			if (grow) {
				memory_bfree(
					memory_context,
					pages,
					sizeof(struct lpm_page *) * new_capacity
				);
			}

			errno = ENOMEM;
			return -1;
		}

		SET_OFFSET_OF(&pages[old_chunk_count], page);

		if (grow) {
			// Set correct relative addresses
			for (size_t chunk_idx = 0; chunk_idx < old_chunk_count;
			     ++chunk_idx) {
				EQUATE_OFFSET(
					&pages[chunk_idx], &old_pages[chunk_idx]
				);
			}
			SET_OFFSET_OF(&lpm->pages, pages);
			memory_bfree(
				memory_context,
				old_pages,
				sizeof(struct lpm_page *) * old_capacity
			);
		}
	}
	struct lpm_page *np = lpm_page(lpm, lpm->page_count);
	lpm->page_count += 1;

	if (value != NULL) {
		// Propagate the existing leaf value into every slot of the
		// new page so that broader prefixes are not lost when
		// splitting a node.
		for (int i = 0; i < 256; i++) {
			np->values[i].value = value->value;
		}

		SET_OFFSET_OF(&value->page, lpm_page(lpm, lpm->page_count - 1));
	} else {
		memset(np, 0xff, sizeof(struct lpm_page));
	}

	return 0;
}

static inline int
lpm_init(
	struct lpm *lpm, struct memory_context *memory_context, const char *name
) {
	memory_context_init_from(&lpm->memory_context, memory_context, name);
	lpm->pages = NULL;
	lpm->page_count = 0;
	return lpm_new_page(lpm, NULL);
}

static inline void
lpm_free(struct lpm *lpm) {
	struct memory_context *memory_context = &lpm->memory_context;
	struct lpm_page **pages = ADDR_OF(&lpm->pages);

	if (pages != NULL) {
		size_t chunk_count =
			(lpm->page_count + LPM_CHUNK_SIZE - 1) / LPM_CHUNK_SIZE;

		for (size_t chunk_idx = 0; chunk_idx < chunk_count;
		     ++chunk_idx) {
			memory_bfree(
				&lpm->memory_context,
				ADDR_OF(&pages[chunk_idx]),
				sizeof(struct lpm_page) * LPM_CHUNK_SIZE
			);
		}

		memory_bfree(
			memory_context,
			pages,
			sizeof(struct lpm_page *) *
				lpm_chunk_capacity(chunk_count)
		);
	}

	memory_context_fini(memory_context);
}

// A range insert as every page of its walk reads it.
struct lpm_insert_range {
	struct lpm *lpm;
	uint8_t key_size;
	const uint8_t *from;
	const uint8_t *to;
	// The length of the start up to its last nonzero byte, 0 if none.
	uint8_t from_len;
	// The length of the end up to its last byte other than 0xff, 0 if none.
	uint8_t to_len;
	uint64_t leaf;
};

/*
 * Writes the value into the slots of one page the range covers, in key order.
 *
 * The flags tell whether the key prefix leading to the page equals the
 * prefix of the range start and of the range end: only then does the page
 * bound the walk, and only its slot on that boundary can cover a subtree in
 * part. Such a slot splits its leaf into a page of the old value and the
 * walk goes down; any other leaf takes the value. An existing child page
 * is always walked and never collapsed, so the tree only grows.
 */
static inline int
lpm_insert_page(
	const struct lpm_insert_range *range,
	struct lpm_page *page,
	uint8_t hop,
	bool on_from,
	bool on_to
) {
	uint32_t first = on_from ? range->from[hop] : 0x00;
	uint32_t last = on_to ? range->to[hop] : 0xff;
	bool last_hop = hop + 1 == range->key_size;

	for (uint32_t key = first; key <= last; ++key) {
		union lpm_value *stored_value = page->values + key;
		bool key_from = on_from && key == first;
		bool key_to = on_to && key == last;

		if (stored_value->value & LPM_VALUE_FLAG) {
			bool partial =
				!last_hop &&
				((key_from && range->from_len > hop + 1) ||
				 (key_to && range->to_len > hop + 1));
			if (!partial) {
				stored_value->value = range->leaf;
				continue;
			}
			if (lpm_new_page(range->lpm, stored_value)) {
				return -1;
			}
		}

		if (lpm_insert_page(
			    range,
			    ADDR_OF(&stored_value->page),
			    hop + 1,
			    key_from,
			    key_to
		    )) {
			return -1;
		}
	}

	return 0;
}

/**
 * Maps the range [from..to] to a given value.
 *
 * @param from   The starting point of the range (inclusive).
 * @param to     The ending point of the range (inclusive).
 * @param value  The value to which the range is mapped.
 *
 * @note Keys are big-endian encoded. A range whose start is past its end is
 *       empty: it maps nothing and leaves the tree as it was.
 *
 * @return On success, returns 0. If an error occurs, sets errno and returns -1:
 *         EINVAL for a key size of 0, which leaves the tree untouched,
 *         ENOMEM when a page cannot be allocated.
 */
static inline int
lpm_insert(
	struct lpm *lpm,
	uint8_t key_size,
	const uint8_t *from,
	const uint8_t *to,
	uint32_t value
) {
	if (key_size == 0) {
		errno = EINVAL;
		return -1;
	}
	if (filter_key_cmp(key_size, from, to) > 0) {
		return 0;
	}

	struct lpm_insert_range range = {
		.lpm = lpm,
		.key_size = key_size,
		.from = from,
		.to = to,
		.leaf = LPM_VALUE_SET(value),
	};

	for (uint8_t len = key_size; len > 0; --len) {
		if (range.from_len == 0 && from[len - 1] != 0x00) {
			range.from_len = len;
		}
		if (range.to_len == 0 && to[len - 1] != 0xff) {
			range.to_len = len;
		}
	}

	return lpm_insert_page(&range, lpm_page(lpm, 0), 0, true, true);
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

	// An IPv6 half takes at most eight hops. Unrolling removes the loop
	// branch while keeping the early exit for shorter prefixes.
#pragma GCC unroll 8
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

static inline size_t
lpm_memory_usage(struct lpm *lpm) {
	return lpm->memory_context.balloc_size - lpm->memory_context.bfree_size;
}

// Pull-based LPM iterator.
//
// Walks the LPM tree one range at a time. Each call to lpm_iter_next()
// advances to the next (from, to, value) triple.
struct lpm_iter {
	const struct lpm *lpm;
	uint8_t key_size;

	// Current entry.
	//
	// Valid after a successful lpm_iter_next().
	uint8_t cur_from[LPM_KEY_SIZE_MAX];
	uint8_t cur_to[LPM_KEY_SIZE_MAX];
	uint32_t cur_value;

	// Internal walk state.
	uint8_t key[LPM_KEY_SIZE_MAX];
	struct lpm_page *pages[LPM_KEY_SIZE_MAX];
	uint8_t range_from[LPM_KEY_SIZE_MAX];
	uint8_t range_to[LPM_KEY_SIZE_MAX];
	uint8_t prev_from[LPM_KEY_SIZE_MAX];
	uint8_t prev_to[LPM_KEY_SIZE_MAX];
	uint32_t prev_value;
	int8_t hop;
	int8_t hi_limit;
	int8_t max_hop;
	bool done;
};

static inline void
lpm_iter_init(
	struct lpm_iter *it,
	const struct lpm *lpm,
	uint8_t key_size,
	const uint8_t *from,
	const uint8_t *to
) {
	memset(it, 0, sizeof(*it));
	it->lpm = lpm;
	it->key_size = key_size;
	it->prev_value = LPM_VALUE_INVALID;

	memcpy(it->range_from, from, key_size);
	memcpy(it->range_to, to, key_size);
	memcpy(it->prev_from, from, key_size);

	it->key[0] = from[0];
	it->pages[0] = lpm_page(lpm, 0);
}

// Advances the iterator to the next entry.
//
// Returns true if a new entry is available (read cur_from, cur_to,
// cur_value), false when iteration is complete.
static inline bool
lpm_iter_next(struct lpm_iter *it) {
	if (it->done) {
		return false;
	}

	uint8_t ks = it->key_size;

	while (1) {
		union lpm_value *value =
			it->pages[it->hop]->values + it->key[it->hop];

		if (value->value & LPM_VALUE_FLAG) {
			uint32_t new_val = LPM_VALUE_GET(value->value);

			if (it->prev_value != new_val) {
				bool has_yield =
					it->prev_value != LPM_VALUE_INVALID;

				if (has_yield) {
					// Save the completed range into
					// cur_* before overwriting prev_*.
					memcpy(it->cur_from, it->prev_from, ks);
					memcpy(it->cur_to, it->prev_to, ks);
					it->cur_value = it->prev_value;
				}

				// Start tracking the new range.
				it->prev_value = new_val;
				memcpy(it->prev_from, it->key, ks);
				memset(it->prev_from + it->hop + 1,
				       0x00,
				       ks - it->hop - 1);
				memcpy(it->prev_to, it->key, ks);
				memset(it->prev_to + it->hop + 1,
				       0xff,
				       ks - it->hop - 1);

				if (has_yield) {
					return true;
				}
			} else {
				// Same value — extend the range end.
				memcpy(it->prev_to, it->key, ks);
				memset(it->prev_to + it->hop + 1,
				       0xff,
				       ks - it->hop - 1);
			}
		} else {
			if (it->key[it->hop] == it->range_to[it->hop] &&
			    it->hop == it->hi_limit) {
				++it->hi_limit;
			}

			++it->hop;
			if (it->hop > it->max_hop) {
				it->key[it->hop] = it->range_from[it->hop];
				it->max_hop = it->hop;
			} else {
				it->key[it->hop] = 0;
			}
			it->pages[it->hop] = ADDR_OF(&value->page);
			continue;
		}

		// Advance key.
		do {
			it->key[it->hop]++;
			uint8_t upper_bound = 0xff;
			if (it->hop == it->hi_limit) {
				upper_bound = it->range_to[it->hop];
			}
			if (it->key[it->hop] == (uint8_t)(upper_bound + 1)) {
				if (it->hop == it->hi_limit) {
					goto out;
				}
				--it->hop;
			} else {
				break;
			}
		} while (1);
	}

out:
	it->done = true;

	// Yield the last pending entry.
	if (it->prev_value != LPM_VALUE_INVALID) {
		memcpy(it->cur_from, it->prev_from, ks);
		memcpy(it->cur_to, it->prev_to, ks);
		it->cur_value = it->prev_value;
		return true;
	}
	return false;
}

/*
 * LPM iteration callback called for each valid value.
 */
typedef int (*lpm_collect_values_func)(uint32_t value, void *data);

/*
 * Collect all valid values for [from..to] key range.
 */
static inline int
lpm_collect_values(
	const struct lpm *lpm,
	uint8_t key_size,
	const uint8_t *from,
	const uint8_t *to,
	lpm_collect_values_func collect_func,
	void *collect_func_data
) {
	uint8_t key[key_size];
	struct lpm_page *pages[key_size];

	int8_t hop = 0;
	int8_t hi_limit = 0;

	key[hop] = from[hop];
	pages[hop] = lpm_page(lpm, 0);
	int8_t max_hop = 0;

	uint32_t prev_value = LPM_VALUE_INVALID;

	while (1) {
		union lpm_value *value = pages[hop]->values + key[hop];
		if (value->value & LPM_VALUE_FLAG) {
			if (LPM_VALUE_GET(value->value) != prev_value) {
				prev_value = LPM_VALUE_GET(value->value);
				if (collect_func(
					    prev_value, collect_func_data
				    )) {
					return -1;
				}
			}
		} else {
			if (key[hop] == to[hop] && hop == hi_limit) {
				++hi_limit;
			}

			++hop;
			if (hop > max_hop) {
				key[hop] = from[hop];
				max_hop = hop;
			} else {
				key[hop] = 0;
			}
			pages[hop] = ADDR_OF(&value->page);
			continue;
		}

		do {
			key[hop]++;

			uint8_t upper_bound = 0xff;
			if (hop == hi_limit) {
				upper_bound = to[hop];
			}
			if (key[hop] == (uint8_t)(upper_bound + 1)) {
				if (hop == hi_limit) {
					goto out;
				}
				--hop;
			} else {
				break;
			}

		} while (1);
	}

out:

	return 0;
}

/*
 * The routine combine LPM and value table mapping.
 * This means that some value from the LPM could map into one value from
 * the mapping. Compactification assumes rewrite LPM stored values into mapped
 * ones.
 */
static inline void
lpm_remap(struct lpm *lpm, uint8_t key_size, struct value_table *table) {
	uint8_t key[key_size];
	struct lpm_page *pages[key_size];

	int8_t hop = 0;
	key[hop] = 0;
	pages[hop] = lpm_page(lpm, 0);

	while (1) {
		union lpm_value *value = pages[hop]->values + key[hop];
		if (value->value & LPM_VALUE_FLAG) {
			value->value = LPM_VALUE_SET(value_table_get(
				table, 0, LPM_VALUE_GET(value->value)
			));
		} else {
			++hop;
			key[hop] = 0;
			pages[hop] = ADDR_OF(&value->page);
			continue;
		}

		do {
			key[hop]++;
			if (key[hop] == 0) {
				if (hop == 0) {
					goto out;
				}
				--hop;
			} else {
				break;
			}
		} while (1);
	}

out:
	return;
}

static inline void
lpm_compact(struct lpm *lpm, uint8_t key_size) {
	uint8_t key[key_size];
	struct lpm_page *pages[key_size];

	int8_t hop = 0;
	key[hop] = 0;
	pages[hop] = lpm_page(lpm, 0);

	while (1) {
		union lpm_value *value = pages[hop]->values + key[hop];
		if (!(value->value & LPM_VALUE_FLAG)) {
			++hop;
			key[hop] = 0;
			pages[hop] = ADDR_OF(&value->page);
			continue;
		}

		do {
			key[hop]++;
			if (key[hop] == 0) {
				if (hop == 0) {
					goto out;
				}

				uint64_t first_value =
					pages[hop]->values[0].value;
				bool is_monolite = first_value & LPM_VALUE_FLAG;

				for (uint8_t idx = 255; is_monolite && idx > 0;
				     --idx) {
					is_monolite &=
						first_value ==
						pages[hop]->values[idx].value;
				}

				--hop;
				if (is_monolite) {
					pages[hop]->values[key[hop]].value =
						first_value;
				}
			} else {
				break;
			}
		} while (1);
	}

out:
	return;
}

static inline int
lpm8_insert(
	struct lpm *lpm8, const uint8_t *from, const uint8_t *to, uint32_t value
) {
	return lpm_insert(lpm8, 8, from, to, value);
}

static inline uint32_t
lpm8_lookup(const struct lpm *lpm8, const uint8_t *key) {
	return lpm_lookup(lpm8, 8, key);
}

static inline int
lpm8_collect_values(
	const struct lpm *lpm8,
	const uint8_t *from,
	const uint8_t *to,
	lpm_collect_values_func collect_func,
	void *collect_func_data
) {
	return lpm_collect_values(
		lpm8, 8, from, to, collect_func, collect_func_data
	);
}

static inline void
lpm8_remap(struct lpm *lpm8, struct value_table *table) {
	return lpm_remap(lpm8, 8, table);
}

static inline void
lpm8_compact(struct lpm *lpm8) {
	return lpm_compact(lpm8, 8);
}

static inline int
lpm4_insert(
	struct lpm *lpm4, const uint8_t *from, const uint8_t *to, uint32_t value
) {
	return lpm_insert(lpm4, 4, from, to, value);
}

static inline uint32_t
lpm4_lookup(const struct lpm *lpm4, const uint8_t *key) {
	return lpm_lookup(lpm4, 4, key);
}

static inline int
lpm4_collect_values(
	const struct lpm *lpm4,
	const uint8_t *from,
	const uint8_t *to,
	lpm_collect_values_func collect_func,
	void *collect_func_data
) {
	return lpm_collect_values(
		lpm4, 4, from, to, collect_func, collect_func_data
	);
}

static inline void
lpm4_remap(struct lpm *lpm4, struct value_table *table) {
	return lpm_remap(lpm4, 4, table);
}

static inline void
lpm4_compact(struct lpm *lpm4) {
	return lpm_compact(lpm4, 4);
}
