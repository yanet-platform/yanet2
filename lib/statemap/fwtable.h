#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "common/memory.h"
#include "common/rwlock.h"
#include "fwmap.h"

// A multi-layer firewall-state table.
//
// The head fwmap is the active (read-write) layer; each layer reachable
// through fwmap_t::next is progressively older.  The control plane
// grows the chain with fwtable_insert_layer_cp, reclaims expired
// layers with fwtable_unlink_stale_cp, and frees them with
// fwtable_free_stale once a config generation barrier has elapsed.
// The dataplane searches the chain with fwtable_lookup and writes
// through fwtable_insert.
//
// Unlink reuses fwmap_t::next to thread stale layers, so the dataplane
// reads the chain and table head with acquire loads and the control
// plane publishes them with release stores; see
// fwtable_unlink_stale_cp for the reader-lifetime precondition.
typedef struct fwtable {
	fwmap_t *head;
	fwmap_t *stale;
} fwtable_t;

// Prepend a newly allocated fwmap as the active head.
//
// The previous head becomes the first stale layer.  Works on an empty
// table (head == NULL) to install the very first layer.
//
// Returns 0 on success or -1 with errno set when the layer cannot be built.
static inline int
fwtable_insert_layer_cp(
	fwtable_t *table,
	const fwmap_config_t *config,
	struct memory_context *ctx
) {
	fwmap_t *new_layer = fwmap_new(config, ctx);
	if (!new_layer) {
		return -1;
	}

	fwmap_t *head = ADDR_OF(&table->head);
	SET_OFFSET_OF(&new_layer->next, head);
	ATOMIC_SET_OFFSET_OF(&table->head, new_layer);
	return 0;
}

// Free every layer in the stale chain.
//
// Safe only after a config generation barrier that every worker
// advanced past since the layers were unlinked: a reader that started
// before the unlink can still be walking them, and it is the barrier
// that proves no such reader remains. Also usable standalone during
// table destruction, where no concurrent readers exist.
static inline void
fwtable_free_stale(fwtable_t *table, struct memory_context *ctx) {
	fwmap_t *layer = ADDR_OF(&table->stale);
	while (layer) {
		fwmap_t *next = (fwmap_t *)ADDR_OF(&layer->next);
		fwmap_free(layer, ctx);
		layer = next;
	}
	SET_OFFSET_OF(&table->stale, NULL);
}

// The oldest layer past the head, or NULL when the chain has none.
//
// The head is never a reclamation candidate: it is the layer writes go
// to, so only what sits behind it can drain and be released.
static inline fwmap_t *
fwtable_tail_layer(const fwtable_t *table, fwmap_t **prev_out) {
	fwmap_t *head = ADDR_OF(&table->head);
	if (!head || !head->next) {
		return NULL;
	}

	fwmap_t *prev = head;
	fwmap_t *tail = (fwmap_t *)ADDR_OF(&head->next);
	while (tail->next) {
		prev = tail;
		tail = (fwmap_t *)ADDR_OF(&tail->next);
	}

	if (prev_out) {
		*prev_out = prev;
	}
	return tail;
}

// How many layers are parked awaiting a release.
//
// Parked layers hold their whole key and value stores, so a chain that
// stops draining is the difference between a bounded table and one that
// grows without limit.
static inline uint32_t
fwtable_stale_count(const fwtable_t *table) {
	uint32_t count = 0;
	for (const fwmap_t *layer = ADDR_OF(&table->stale); layer != NULL;
	     layer = (const fwmap_t *)ADDR_OF(&layer->next)) {
		count += 1;
	}
	return count;
}

// Whether a reclamation round would do anything.
//
// Mirrors the conditions the unlink and the release steps act on, so a
// caller can decline to pay the generation barriers those need when
// neither has work. Reading it without a barrier is safe in
// both directions: deadlines only move forward, so a round skipped on a
// stale read is picked up by the next one, and a round started on one
// simply finds nothing to unlink.
static inline bool
fwtable_has_reclaimable(const fwtable_t *table, uint64_t now) {
	if (ADDR_OF(&table->stale) != NULL) {
		return true;
	}

	const fwmap_t *tail = fwtable_tail_layer(table, NULL);
	return tail != NULL && fwmap_max_deadline(tail) <= now;
}

// Unlink an expired tail layer from the active chain.
//
// If the oldest layer past the head is expired, atomically unlinks it
// into table->stale without freeing anything.  Only the tail is
// unlinked, so middle next links stay intact and a reader walking from
// the head always reaches the current tail; the head is never
// unlinked.  The unlinked layers are released by fwtable_free_stale
// after the caller's generation barrier elapses; a failed barrier
// simply leaves them parked for a later round.  Returns 0.
static inline int
fwtable_unlink_stale_cp(fwtable_t *table, uint64_t now) {
	fwmap_t *prev = NULL;
	fwmap_t *tail = fwtable_tail_layer(table, &prev);
	if (!tail || fwmap_max_deadline(tail) > now) {
		return 0;
	}

	ATOMIC_SET_OFFSET_OF(&prev->next, NULL);
	fwmap_t *stale_head = ADDR_OF(&table->stale);
	ATOMIC_SET_OFFSET_OF(&tail->next, stale_head);
	SET_OFFSET_OF(&table->stale, tail);

	return 0;
}

// Search a layer chain newest-to-oldest for key, as far as the first
// layer that holds it.
//
// The search starts at the table head, or at the second layer for an
// insert, which has already probed the active one. The first layer
// holding the key decides, live or expired: an expired entry hides
// every copy behind it until another key takes its slot. A hit in
// either of the first two layers probed returns that layer's bucket
// read-lock through *lock, a deeper one returns without. Returns the
// key index on hit or -1 on miss, *from_stale being false for a hit in
// start itself. When deadline is non-NULL it receives the entry's expiry.
static inline int64_t
fwtable_lookup_internal(
	fwmap_t *start,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	uint64_t *deadline,
	bool *from_stale
) {
	int64_t result = fwmap_find_value_and_deadline(
		start, now, key, value, lock, deadline
	);
	if (result >= 0) {
		*from_stale = false;
		return result;
	}

	// The probe above leaves its bucket read-lock in *lock even on a
	// miss, so release it before the next layer's probe stores its own
	// lock through the same out-parameter. Without this the start
	// layer's lock leaks on every miss that probes deeper, and a later
	// insert on the same bucket of that layer deadlocks against the
	// read lock this thread still holds.
	if (lock && *lock) {
		rwlock_read_unlock(*lock);
		*lock = NULL;
	}

	// The layer that holds the key, at or past its deadline or not, is
	// newer than the copies behind it and decides for them.
	//
	// A lifetime can shrink in the active layer, as a closed
	// connection's does, while a copy in a stale layer keeps the longer
	// deadline it was frozen with and so outlives the state the newer
	// layer ended. The shadow lasts only until another key takes the
	// expired slot.
	if (result == FWMAP_KEY_EXPIRED) {
		return -1;
	}

	*from_stale = true;
	fwmap_t *layer = (fwmap_t *)ATOMIC_ADDR_OF(&start->next);
	if (!layer) {
		return -1;
	}
	result = fwmap_find_value_and_deadline(
		layer, now, key, value, lock, deadline
	);
	if (result >= 0) {
		return result;
	}

	// Release the second-layer lock before walking the deeper layers.
	if (lock && *lock) {
		rwlock_read_unlock(*lock);
		*lock = NULL;
	}

	if (result == FWMAP_KEY_EXPIRED) {
		return -1;
	}

	while (true) {
		fwmap_t *next = (fwmap_t *)ATOMIC_ADDR_OF(&layer->next);
		if (!next) {
			break;
		}
		layer = next;
		// Every layer is probed under its own bucket read-lock, even
		// below the head.
		//
		// Another thread may still be working with the layer's
		// buckets. The lock is dropped before advancing, and a deep
		// hit returns without one, as the doc above says.
		rwlock_t *layer_lock = NULL;
		result = fwmap_find_value_and_deadline(
			layer, now, key, value, &layer_lock, deadline
		);
		if (layer_lock) {
			rwlock_read_unlock(layer_lock);
		}
		if (result >= 0) {
			return result;
		}
		if (result == FWMAP_KEY_EXPIRED) {
			return -1;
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
	fwtable_t *table,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	bool *from_stale
) {
	fwmap_t *head = ATOMIC_ADDR_OF(&table->head);
	if (!head) {
		*from_stale = false;
		return -1;
	}
	return fwtable_lookup_internal(
		head, now, key, value, lock, NULL, from_stale
	);
}

// Read-only lookup that also returns the entry deadline.
//
// Same contract as fwtable_lookup, with the addition of *deadline
// receiving the entry's expiry timestamp on hit.
static inline int64_t
fwtable_lookup_with_deadline(
	fwtable_t *table,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	uint64_t *deadline,
	bool *from_stale
) {
	fwmap_t *head = ATOMIC_ADDR_OF(&table->head);
	if (!head) {
		*from_stale = false;
		return -1;
	}
	return fwtable_lookup_internal(
		head, now, key, value, lock, deadline, from_stale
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
	fwtable_t *table,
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
	fwmap_t *active = ATOMIC_ADDR_OF(&table->head);
	if (!active) {
		return -1;
	}

	fwmap_copy_key_fn_t copy_key_fn = (fwmap_copy_key_fn_t
	)fwmap_func_registry[active->copy_key_fn_id];
	fwmap_update_value_fn_t update_value_fn = (fwmap_update_value_fn_t
	)fwmap_func_registry[active->update_value_fn_id];
	fwmap_promote_value_fn_t promote_value_fn = (fwmap_promote_value_fn_t
	)fwmap_func_registry[active->promote_value_fn_id];

	fwmap_entry_t entry =
		fwmap_entry(active, worker_idx, now, ttl, key, lock);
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
		fwmap_t *next_layer = (fwmap_t *)ATOMIC_ADDR_OF(&active->next);
		if (next_layer && !entry.expired) {
			rwlock_t *read_lock = NULL;
			void *old_value = NULL;
			bool from_stale = false;

			int64_t found = fwtable_lookup_internal(
				next_layer,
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
	fwtable_t *table,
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

// What fwtable_insert_in_head_if returns where the entry holding the key
// live refused the write.
#define FWTABLE_INSERT_REFUSED -2

// Whether a write is the refresh of the entry that holds its key live: the
// writer's context, and the entry as it stands.
typedef bool (*fwmap_insert_allowed_fn_t)(void *ctx, const void *stored);

// Insert or update as fwtable_insert_in_head does, an entry that holds the
// key live deciding first whether the write is its refresh.
//
// The entry, in the head layer or the copy behind it that a first write
// would promote, is asked under the head bucket's lock and before anything
// is written. On a refusal it is left as it is, no lock is left taken, and
// FWTABLE_INSERT_REFUSED is returned. A vacant slot takes the value as a
// first write unasked; a key expired in a slot of the head layer is vacant.
// The lock and the layer outputs follow fwtable_insert_in_head.
static inline int64_t
fwtable_insert_in_head_if(
	fwtable_t *table,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const void *key,
	const void *value,
	rwlock_t **lock,
	fwmap_t **head_out,
	fwmap_insert_allowed_fn_t allowed,
	void *ctx
) {
	if (head_out != NULL) {
		*head_out = NULL;
	}
	fwmap_t *active = ATOMIC_ADDR_OF(&table->head);
	if (!active) {
		return -1;
	}

	fwmap_copy_key_fn_t copy_key_fn = (fwmap_copy_key_fn_t
	)fwmap_func_registry[active->copy_key_fn_id];
	fwmap_update_value_fn_t update_value_fn = (fwmap_update_value_fn_t
	)fwmap_func_registry[active->update_value_fn_id];
	fwmap_promote_value_fn_t promote_value_fn = (fwmap_promote_value_fn_t
	)fwmap_func_registry[active->promote_value_fn_id];

	struct fwmap_entry_discovery discovery =
		fwmap_entry_discover(active, now, key, lock);
	// The live entry the write would refresh, none for a vacant slot.
	//
	// A key at its deadline is gone from the head, and hides the layers
	// behind it, where an insert would otherwise promote from.
	void *refreshed = NULL;
	rwlock_t *read_lock = NULL;
	if (discovery.matched) {
		if (discovery.bucket->deadline[discovery.slot] > now) {
			refreshed = fwmap_get_value(active, discovery.idx);
		}
	} else {
		fwmap_t *next_layer = (fwmap_t *)ATOMIC_ADDR_OF(&active->next);
		if (next_layer) {
			bool from_stale = false;
			if (fwtable_lookup_internal(
				    next_layer,
				    now,
				    key,
				    &refreshed,
				    &read_lock,
				    NULL,
				    &from_stale
			    ) < 0) {
				refreshed = NULL;
			}
		}
	}
	if (refreshed != NULL && !allowed(ctx, refreshed)) {
		if (read_lock) {
			rwlock_read_unlock(read_lock);
		}
		if (lock != NULL) {
			rwlock_write_unlock(*lock);
			*lock = NULL;
		}
		return FWTABLE_INSERT_REFUSED;
	}

	fwmap_entry_t entry =
		fwmap_entry_commit(active, worker_idx, now, ttl, discovery);
	if (!entry.key) {
		if (read_lock) {
			rwlock_read_unlock(read_lock);
		}
		return -1;
	}
	if (head_out != NULL) {
		*head_out = active;
	}

	if (entry.empty) {
		copy_key_fn(entry.key, key, active->key_size);

		if (refreshed != NULL) {
			promote_value_fn(
				entry.value,
				value,
				refreshed,
				active->value_size
			);
			if (read_lock) {
				rwlock_read_unlock(read_lock);
			}
			return (int64_t)entry.idx;
		}
	}

	update_value_fn(entry.value, value, entry.empty, active->value_size);
	return (int64_t)entry.idx;
}
