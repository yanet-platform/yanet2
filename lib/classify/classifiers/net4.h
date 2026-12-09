#pragma once

#include "common/lpm.h"
#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classify.h"

#include <stdint.h>
#include <string.h>

/*
 * IPv4 network classifier: the longest prefix match over the address.
 *
 * The struct is embedded by value in a consumer classifier; the match
 * dies with the consumer through the free below.
 */
struct classify_attr_net4 {
	struct lpm lpm;
};

// Releases the internals of an embedded IPv4 network classifier and
// zeroes it, so a destroy path is idempotent.
static inline void
classify_attr_net4_free(
	struct memory_context *memory_context, struct classify_attr_net4 *attr
) {
	(void)memory_context;

	lpm_free(&attr->lpm);
	memset(attr, 0, sizeof(*attr));
}

// Resolves the class of one address, one big-endian word.
static inline uint32_t
classify_net4_lookup_addr(
	const struct classify_attr_net4 *attr, const uint8_t *addr
) {
	return lpm4_lookup(&attr->lpm, addr);
}

// The key getter of addresses laid out one after another, one
// big-endian word each.
static inline const uint8_t *
classify_net4_addr_at(const void *keys, uint32_t idx) {
	return (const uint8_t *)keys + idx * NET4_LEN;
}

/*
 * Resolves the class of every address of a batch, each address read
 * through the key getter, as the single lookup does.
 */
static inline void
classify_net4_lookup_by(
	const struct classify_attr_net4 *attr,
	classify_key_get get_key,
	const void *keys,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] =
			classify_net4_lookup_addr(attr, get_key(keys, idx));
	}
}

// Resolves the class of every address of a batch held as one
// big-endian word per address, one after another.
static inline void
classify_net4_lookup(
	const struct classify_attr_net4 *attr,
	const uint32_t *addrs,
	uint32_t *results,
	uint32_t count
) {
	classify_net4_lookup_by(
		attr, classify_net4_addr_at, addrs, results, count
	);
}
