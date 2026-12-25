#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "common/memory.h"
#include "common/rwlock.h"
#include "fwmap.h"

// The control plane owns the live and retired layer chains.
// Workers search the live chain newest first and write to its head.
typedef struct fwtable {
	fwmap_t *head;
	fwmap_t *stale;
	// Only the assigner sees the candidate until all mappings succeed.
	fwmap_t *pending;
} fwtable_t;

// Each context holds a null-terminated array of mounted layers. A rotation
// prepares the incoming layer in front of the current chain. Both generations
// write to the same head until the last old worker has switched contexts.
typedef struct fwtable_view {
	fwmap_t **layers;
	const uint64_t *generation;
	uint64_t activate_at;
} fwtable_view_t;

static inline fwmap_t **
fwtable_layers(const fwtable_view_t *table) {
	uint64_t generation =
		__atomic_load_n(table->generation, __ATOMIC_ACQUIRE);
	// A pending context is at most two increments behind, even at wrap.
	return table->layers + ((int64_t)(generation - table->activate_at) < 0);
}

// Search newest first. An expired copy shadows every older copy until
// another key reuses its slot. Only the newest two probes may hand back
// their bucket lock. After the rotation barrier, deeper layers have stable
// slots, but reverse traffic can still increment their packet counters.
static inline int64_t
fwtable_lookup_internal(
	fwmap_t *const *layers,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	uint64_t *deadline,
	bool *from_stale
) {
	*from_stale = false;
	for (size_t idx = 0; layers[idx] != NULL; ++idx) {
		rwlock_t *deep_lock = NULL;
		rwlock_t **held = idx < 2 ? lock : &deep_lock;
		int64_t result = fwmap_find_value_and_deadline(
			layers[idx], now, key, value, held, deadline
		);
		if (held != NULL && (result < 0 || idx >= 2)) {
			rwlock_read_unlock(*held);
			*held = NULL;
		}
		if (result >= 0) {
			*from_stale = idx != 0;
			return result;
		}
		if (result == FWMAP_KEY_EXPIRED) {
			break;
		}
	}
	return -1;
}

// Read-only lookup across all layers of the table.
//
// Returns the key index on hit or -1 on miss.  *from_stale is false
// when the hit is in the active layer, true when it comes from a stale
// layer.  When lock is non-NULL, a hit in either of the two newest
// layers returns that layer's bucket read-lock, which the caller must
// release.
static inline int64_t
fwtable_lookup(
	const fwtable_view_t *table,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	bool *from_stale
) {
	return fwtable_lookup_internal(
		fwtable_layers(table), now, key, value, lock, NULL, from_stale
	);
}

// Read-only lookup that also returns the entry deadline.
//
// Same contract as fwtable_lookup, with the addition of *deadline
// receiving the entry's expiry timestamp on hit.
static inline int64_t
fwtable_lookup_with_deadline(
	const fwtable_view_t *table,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	uint64_t *deadline,
	bool *from_stale
) {
	return fwtable_lookup_internal(
		fwtable_layers(table),
		now,
		key,
		value,
		lock,
		deadline,
		from_stale
	);
}

// Insert or update an entry in the table's current head layer, promoting
// any existing value found in an older layer behind it.
//
// A slot whose key has expired hides the lower layers, as a lookup does,
// until another key takes it: nothing is promoted into it. Returns the
// key index on success, or -1 when the table has no head layer or the
// head layer is full. The layer output, when asked for, names the layer
// written to on success and reports null on failure: a caller that reads
// its entry back under the returned write lock inspects the layer it
// wrote even once a newer head is published. A bucket lock asked for
// stays held on a full layer too, and is the caller's to release.
static inline int64_t
fwtable_insert_in_head(
	const fwtable_view_t *table,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const void *key,
	const void *value,
	rwlock_t **lock,
	fwmap_t **head_out
) {
	if (head_out != NULL) {
		*head_out = NULL;
	}
	fwmap_t **layers = fwtable_layers(table);
	fwmap_t *active = layers[0];
	if (active == NULL) {
		return -1;
	}

	// A promotion in the new head takes the old bucket's read lock.
	// If activation beat us to its write lock, restart on the new head.
	struct fwmap_entry_discovery discovery =
		fwmap_entry_discover(active, now, key, lock);
	if (layers != table->layers && layers != fwtable_layers(table)) {
		if (lock != NULL) {
			rwlock_write_unlock(*lock);
		}
		layers = table->layers;
		active = layers[0];
		discovery = fwmap_entry_discover(active, now, key, lock);
	}

	fwmap_copy_key_fn_t copy_key_fn = (fwmap_copy_key_fn_t
	)fwmap_func_registry[active->copy_key_fn_id];
	fwmap_update_value_fn_t update_value_fn = (fwmap_update_value_fn_t
	)fwmap_func_registry[active->update_value_fn_id];
	fwmap_promote_value_fn_t promote_value_fn = (fwmap_promote_value_fn_t
	)fwmap_func_registry[active->promote_value_fn_id];

	fwmap_entry_t entry =
		fwmap_entry_commit(active, worker_idx, now, ttl, discovery);
	if (!entry.key) {
		return -1;
	}
	if (head_out != NULL) {
		*head_out = active;
	}

	if (entry.empty) {
		copy_key_fn(entry.key, key, active->key_size);

		// A key that expired in this slot hides the stale layers from
		// the insert as it does from a lookup.
		if (layers[1] != NULL && !entry.expired) {
			rwlock_t *read_lock = NULL;
			void *old_value = NULL;
			bool from_stale = false;

			int64_t found = fwtable_lookup_internal(
				layers + 1,
				now,
				key,
				&old_value,
				&read_lock,
				NULL,
				&from_stale
			);
			if (found >= 0) {
				promote_value_fn(
					entry.value,
					value,
					old_value,
					active->value_size
				);
				if (read_lock) {
					rwlock_read_unlock(read_lock);
				}
				return (int64_t)entry.idx;
			}
			if (read_lock) {
				rwlock_read_unlock(read_lock);
			}
		}
	}

	update_value_fn(entry.value, value, entry.empty, active->value_size);
	return (int64_t)entry.idx;
}

// Insert or update key in the active layer, promoting any existing
// value found in a stale layer.
//
// Same contract as fwtable_insert_in_head, with no layer reported.
static inline int64_t
fwtable_insert(
	const fwtable_view_t *table,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const void *key,
	const void *value,
	rwlock_t **lock
) {
	return fwtable_insert_in_head(
		table, worker_idx, now, ttl, key, value, lock, NULL
	);
}
