#pragma once

#include "common/lpm.h"
#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classify.h"

#include <stdint.h>
#include <string.h>

// Marks a high half region whose row needs the two dimensional lookup:
// the high half trie value carries the final result class directly for
// every other region, a marked value carries the dense row of the join
// table behind the mark. The trie stores its values shifted left by
// one, so the mark lives in the top value bit the trie preserves and
// the classes and dense rows stay below it.
#define FILTER_NET6_ROW_MARK 0x40000000u

/*
 * IPv6 network classifier: the two half longest prefix matches with
 * their join table.
 *
 * It holds bi-contiguous networks only: each 64 bit half of a mask is a
 * prefix of its own. The struct is embedded by value in a consumer classifier;
 * the halves and the table die with the consumer through the free below.
 */
struct classify_attr_net6 {
	// The high half trie value is the final result class, or the dense
	// join table row behind FILTER_NET6_ROW_MARK; the table itself
	// holds only the rows referenced from the marked values.
	struct lpm hi;
	struct lpm lo;
	struct value_table comb;
};

// Releases the internals of an embedded IPv6 network classifier and
// zeroes it, so a destroy path is idempotent.
static inline void
classify_attr_net6_free(
	struct memory_context *memory_context, struct classify_attr_net6 *attr
) {
	(void)memory_context;

	lpm_free(&attr->hi);
	lpm_free(&attr->lo);
	value_table_free(&attr->comb);
	memset(attr, 0, sizeof(*attr));
}

/*
 * The root page of each half and the rows of the join table: what stays
 * the same from one address of a batch to the next.
 */
struct classify_net6_roots {
	struct lpm_page *hi;
	struct lpm_page *lo;
	uint32_t **comb_rows;
};

// Resolves the roots of a batch once, for every address of it.
static inline void
classify_net6_roots(
	const struct classify_attr_net6 *attr, struct classify_net6_roots *roots
) {
	roots->hi = lpm_page(&attr->hi, 0);
	roots->lo = lpm_page(&attr->lo, 0);
	roots->comb_rows = ADDR_OF_NONNULL(&attr->comb.values);
}

/*
 * Resolves the class of one address through the two half longest prefix
 * matches, from the roots of its batch.
 *
 * An address resolves through the high half alone unless its region row
 * carries a low half distinction, in which case the low half resolves the
 * row of the join table behind the mark.
 */
static inline uint32_t
classify_net6_lookup_rooted(
	const struct classify_net6_roots *roots, const uint8_t *addr
) {
	uint32_t hi = lpm_lookup_page(roots->hi, 8, addr);
	if (!(hi & FILTER_NET6_ROW_MARK)) {
		return hi;
	}
	uint32_t lo = lpm_lookup_page(roots->lo, 8, addr + 8);
	uint32_t *row = ADDR_OF_NONNULL(
		roots->comb_rows + (hi & ~FILTER_NET6_ROW_MARK)
	);
	return row[lo];
}

// Resolves the class of one address as an address of a batch of one.
static inline uint32_t
classify_net6_lookup_addr(
	const struct classify_attr_net6 *attr, const uint8_t *addr
) {
	struct classify_net6_roots roots;
	classify_net6_roots(attr, &roots);
	return classify_net6_lookup_rooted(&roots, addr);
}

// The key getter of whole IPv6 addresses laid out one after another.
static inline const uint8_t *
classify_net6_addr_at(const void *keys, uint32_t idx) {
	return (const uint8_t *)keys + idx * NET6_LEN;
}

/*
 * Resolves the class of every address of a batch, each address read
 * through the key getter, as the single lookup does.
 *
 * The roots of the two halves resolve once for the whole batch and every
 * address walks from them, so a long prefix costs its hops alone.
 */
static inline void
classify_net6_lookup_by(
	const struct classify_attr_net6 *attr,
	classify_key_get get_key,
	const void *keys,
	uint32_t *results,
	uint32_t count
) {
	// An empty batch reads nothing of the classifier, which may hold no
	// page yet.
	if (count == 0) {
		return;
	}

	struct classify_net6_roots roots;
	classify_net6_roots(attr, &roots);

	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] =
			classify_net6_lookup_rooted(&roots, get_key(keys, idx));
	}
}

// Resolves the class of every address of a batch held as whole IPv6
// addresses, one after another.
static inline void
classify_net6_lookup(
	const struct classify_attr_net6 *attr,
	const uint8_t *addrs,
	uint32_t *results,
	uint32_t count
) {
	classify_net6_lookup_by(
		attr, classify_net6_addr_at, addrs, results, count
	);
}
