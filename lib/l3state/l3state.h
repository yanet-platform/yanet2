#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "lib/statemap/fwmap.h"

// Default lifetime of an l3 state record, in seconds; an entry past its
// deadline is treated as absent.
#define L3S_TTL_SECONDS 300

// Default hash index size of a table layer, in slots. Sized so a default
// service with its table fits a default agent arena alongside the module's
// other allocations; the control plane can raise it per service.
#define L3S_INDEX_SIZE (64u * 1024u)

// Default extra bucket count of a table layer.
#define L3S_EXTRA_BUCKETS 1024u

/*
 * Flow identity of an l3 state record: the client's source address and
 * source port.
 *
 * family discriminates the address family and selects how many bytes of
 * src_addr carry the address (4 for IPv4, zero-padded; 16 for IPv6), so one
 * table holds both families without cross-family key collisions. The
 * reserved byte keeps src_port aligned and must stay zero.
 */
struct l3s_key {
	uint8_t family;
	uint8_t reserved;
	uint16_t src_port; // little-endian
	uint8_t src_addr[16];
};

/*
 * The identity of the real server a flow is pinned to.
 *
 * Sessions outlive service updates, and a positional index would silently
 * denote a different backend after the real server list changes; the
 * destination address resolves against whatever list the current service
 * object carries, so a pinned flow keeps its backend or, when the backend is
 * gone or disabled, re-schedules and re-pins.
 */
struct l3s_value {
	// Address family of the pinned real server: 4 or 6. Any other value
	// marks an unoccupied slot.
	uint8_t family;
	uint8_t reserved;
	// Absolute record deadline in nanoseconds; stamped by the insert from
	// its time-to-live and carried along on promotion.
	uint64_t expires_at;
	// Destination address of the pinned real server; IPv4 uses the first
	// 4 bytes, zero-padded.
	uint8_t destination[16];
};

// Record the identity of a real server. addr carries 4 bytes for family 4
// and 16 bytes for family 6.
static inline void
l3s_value_of(uint8_t family, const uint8_t *addr, struct l3s_value *value) {
	memset(value, 0, sizeof(*value));
	value->family = family;
	size_t width = family == 4 ? 4 : 16;
	memcpy(value->destination, addr, width);
}

// Default record lifetime in nanoseconds, for callers passing a ttl.
static inline uint64_t
l3s_default_ttl(void) {
	return L3S_TTL_SECONDS * 1000000000ull;
}

/*
 * Look up the real server a flow is pinned to.
 *
 * Only a live record supplies the pinned real server's identity.
 */
static inline int32_t
l3s_table_lookup(
	fwmap_t *layer,
	uint64_t now,
	const struct l3s_key *key,
	struct l3s_value *pinned
) {
	struct l3s_value *value = NULL;
	rwlock_t *lock = NULL;

	int64_t result = fwmap_get(layer, now, key, (void **)&value, &lock);
	if (result < 0 || value == NULL) {
		if (lock != NULL) {
			rwlock_read_unlock(lock);
		}
		return -1;
	}

	struct l3s_value candidate = *value;
	if (lock != NULL) {
		rwlock_read_unlock(lock);
	}

	*pinned = candidate;
	return 0;
}

// Pin a flow to a real server until the specified lifetime expires.
static inline int32_t
l3s_table_insert(
	fwmap_t *layer,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const struct l3s_key *key,
	const struct l3s_value *value
) {
	// Stamp the record's absolute deadline so readers can report it
	// without reaching into the map's bucket metadata.
	struct l3s_value stamped = *value;
	stamped.expires_at = now + ttl;

	rwlock_t *lock = NULL;

	int64_t result =
		fwmap_put(layer, worker_idx, now, ttl, key, &stamped, &lock);

	if (lock != NULL) {
		rwlock_write_unlock(lock);
	}
	return result < 0 ? -1 : 0;
}
