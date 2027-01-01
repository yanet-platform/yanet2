#pragma once

#include "common/lpm.h"
#include "common/memory_address.h"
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
 * prefix of its own. The struct is embedded by value in a consumer classifier,
 * and the halves and the table die with the consumer.
 */
struct classify_attr_net6 {
	// The high half trie value is the final result class, or the dense
	// join table row behind FILTER_NET6_ROW_MARK; the table itself
	// holds only the rows referenced from the marked values.
	struct lpm hi;
	struct lpm lo;
	struct value_table comb;
};

/*
 * The root page of each half and the rows of the join table, at the
 * addresses their slices are mounted at.
 */
struct classify_net6_roots {
	const struct lpm_page *hi;
	const struct lpm_page *lo;
	struct value_rows comb;
};

/*
 * Resolves the class of an address whose high half is looked up already.
 *
 * An address resolves through the high half alone unless its region row
 * carries a low half distinction, in which case the low half resolves the
 * row of the join table behind the mark.
 */
static inline uint32_t
classify_net6_lookup_low(
	const struct classify_net6_roots *roots,
	uint32_t hi,
	const uint8_t *addr
) {
	if (!(hi & FILTER_NET6_ROW_MARK)) {
		return hi;
	}
	uint32_t lo = lpm8_lookup(roots->lo, addr + 8);
	return value_rows_get(&roots->comb, hi & ~FILTER_NET6_ROW_MARK, lo);
}

// Resolves the class of one address through the two half longest prefix
// matches, from the roots of its classifier.
static inline uint32_t
classify_net6_lookup_addr(
	const struct classify_net6_roots *roots, const uint8_t *addr
) {
	uint32_t hi = lpm8_lookup(roots->hi, addr);
	return classify_net6_lookup_low(roots, hi, addr);
}

// The key getter of whole IPv6 addresses laid out one after another.
static inline const uint8_t *
classify_net6_addr_at(const void *keys, uint32_t idx) {
	return (const uint8_t *)keys + idx * NET6_LEN;
}

// How many addresses have their high halves looked up together: at most, and
// at least, as fewer may lose more than they gain by it.
#define CLASSIFY_NET6_BATCH 64
#define CLASSIFY_NET6_BATCH_MIN 8

_Static_assert(
	CLASSIFY_NET6_BATCH_MIN >= LPM8_LANES,
	"a batch of walks holds a full group"
);

/*
 * Resolves the class of every address of a batch, each address read
 * through the key getter, as the single lookup does.
 *
 * The high halves are copied out first, so that nothing but the walks stands
 * between one group of walks and the next. Inlined together with the getter of
 * its caller.
 */
static inline __attribute__((always_inline)) void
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

	for (uint32_t from = 0; from < count; from += CLASSIFY_NET6_BATCH) {
		uint32_t *classes = results + from;
		uint32_t part = count - from;
		if (part > CLASSIFY_NET6_BATCH) {
			part = CLASSIFY_NET6_BATCH;
		}
		if (part < CLASSIFY_NET6_BATCH_MIN) {
			for (uint32_t idx = 0; idx < part; ++idx) {
				classes[idx] = classify_net6_lookup_addr(
					&local, get_key(keys, from + idx)
				);
			}
			break;
		}

		uint64_t high[CLASSIFY_NET6_BATCH];
		for (uint32_t idx = 0; idx < part; ++idx) {
			memcpy(&high[idx],
			       get_key(keys, from + idx),
			       sizeof(high[idx]));
		}
		uint32_t seen =
			lpm8_lookup_batch(local.hi, high, classes, part);
		if (__builtin_expect(!(seen & FILTER_NET6_ROW_MARK), 1)) {
			continue;
		}
		for (uint32_t idx = 0; idx < part; ++idx) {
			if (classes[idx] & FILTER_NET6_ROW_MARK) {
				classes[idx] = classify_net6_lookup_low(
					&local,
					classes[idx],
					get_key(keys, from + idx)
				);
			}
		}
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
