#pragma once
#include <assert.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "common/memory.h"
#include "common/rwlock.h"
#include "common/shm_vmap.h"

// Constants and Global Registry
// ============================================================================

#define FWMAP_BUCKET_ENTRIES 4

// Function registry for cross-process compatibility.
// NOLINTBEGIN(readability-identifier-naming)
typedef enum {
	FWMAP_UNINITIALIZED = 0,
	FWMAP_HASH_FNV1A,
	FWMAP_KEY_EQUAL_DEFAULT,
	FWMAP_RAND_LCG,
	FWMAP_RAND_SECURE,
	FWMAP_COPY_KEY_DEFAULT,
	FWMAP_UPDATE_VALUE_DEFAULT,
	FWMAP_PROMOTE_VALUE_DEFAULT,
	FWMAP_COPY_KEY_FW4,
	FWMAP_COPY_KEY_FW6,
	FWMAP_UPDATE_VALUE_FWSTATE,
	FWMAP_PROMOTE_VALUE_FWSTATE,
	FWMAP_KEY_EQUAL_FW4,
	FWMAP_KEY_EQUAL_FW6,
	FWMAP_PROMOTE_VALUE_KEEP_OLD,
	FWMAP_UPDATE_VALUE_NAT64STATE,
	FWMAP_PROMOTE_VALUE_NAT64STATE,
	FWMAP_HASH_NAT64STATE_LAN,
	FWMAP_HASH_NAT64STATE_WAN,
	FWMAP_KEY_EQUAL_NAT64STATE_LAN,
	FWMAP_KEY_EQUAL_NAT64STATE_WAN,
	FWMAP_FUNC_COUNT
} fwmap_func_id_t;
// NOLINTEND(readability-identifier-naming)

static_assert(FWMAP_FUNC_COUNT < 255, "Too many functions");

// Global function registry (declared here, defined at the bottom).
extern void *fwmap_func_registry[FWMAP_FUNC_COUNT];

// Hash function type.
typedef uint64_t (*fwmap_hash_fn_t)(
	const void *key, size_t key_size, uint32_t seed
);

// Key comparison function type.
typedef bool (*fwmap_key_equal_fn_t)(
	const void *key1, const void *key2, size_t key_size
);

// Copy/merge function types for custom key/value handling.
//
// - copy_key: copies the key into a freshly allocated slot.
// - update_value: applied when the key already lives in (or is being inserted
//   into) the active layer. The "old" value, if any, is already located at
//   *dst; dst_empty tells whether this is the first write to the slot.
//   Implementations are expected to merge with the existing dst contents when
//   !dst_empty (e.g. OR-accumulate flags, sum packet counters).
// - promote_value: applied exactly once when a key found only in a stale
//   (lower) layer is being promoted into a fresh slot of the active layer.
//   The previous value lives in *old_value (in the stale layer); the incoming
//   value is *new_value; *dst is empty.
typedef void (*fwmap_copy_key_fn_t)(void *dst, const void *src, size_t size);
typedef void (*fwmap_update_value_fn_t)(
	void *dst, const void *src, bool dst_empty, size_t size
);
typedef void (*fwmap_promote_value_fn_t)(
	void *dst, const void *new_value, const void *old_value, size_t size
);

typedef struct fwmap_bucket {
	rwlock_t lock;
	uint32_t next;
	uint16_t sig[FWMAP_BUCKET_ENTRIES];
	uint64_t deadline[FWMAP_BUCKET_ENTRIES];
	uint32_t idx[FWMAP_BUCKET_ENTRIES];
} __attribute__((__aligned__(64))) fwmap_bucket_t;

static_assert(sizeof(fwmap_bucket_t) == 64, "a bucket must fit one cache line");

typedef struct fwmap_counter {
	uint64_t max_chain;
	uint64_t total_elements;
	uint64_t max_deadline;
	uint64_t padding[5];
} __attribute__((__aligned__(64))) fwmap_counter_t;

typedef struct fwmap {
	uint32_t extra_size;
	uint32_t index_mask;

	uint16_t key_size;
	uint16_t value_size;
	uint16_t worker_count;

	uint32_t hash_seed;

	// Indices into the function registry
	uint8_t hash_fn_id;
	uint8_t key_equal_fn_id;
	uint8_t copy_key_fn_id;
	uint8_t update_value_fn_id;
	uint8_t promote_value_fn_id;

	uint32_t index_size;

	uint64_t max_deadline;
	struct fwmap *next;
	struct shm_vmap_desc buckets;
	struct shm_vmap_desc key_store;
	struct shm_vmap_desc value_store;

	// Each layer can enter and leave a live table independently.
	struct shm_vmap_list vmaps;
	struct dp_vmap_entity *abs_vmap;
	uint64_t dp_refcnt;

	// Keep writes on insertion off the lines read for every lookup.
	uint32_t key_cursor;
	uint32_t extra_free_idx;
	fwmap_counter_t counters[];
} __attribute__((__aligned__(64))) fwmap_t;

typedef struct fwmap_stats {
	uint32_t index_size;
	uint32_t extra_bucket_count;
	uint32_t max_chain_length;
	uint64_t total_elements;
	uint64_t max_deadline;
	size_t memory_used;
} fwmap_stats_t;

typedef struct fwmap_entry {
	void *key;
	void *value;
	uint32_t idx;
	bool empty;
	// The slot already held this key, at or past its deadline.
	bool expired;
} fwmap_entry_t;

// Default Functions
// ============================================================================

// Default FNV-1a hash function with loop unrolling.
static inline uint64_t
fwmap_hash_fnv1a(const void *key, size_t key_size, uint32_t seed) {
	const uint8_t *data = (const uint8_t *)key;
	uint64_t hash = 14695981039346656037ULL ^ (uint64_t)seed;
	const uint64_t fnv_prime = 1099511628211ULL;

	// Process 4 bytes at a time
	size_t i = 0;
	size_t unroll_limit = key_size & ~3ULL; // Round down to multiple of 4

	for (; i < unroll_limit; i += 4) {
		hash ^= data[i];
		hash *= fnv_prime;
		hash ^= data[i + 1];
		hash *= fnv_prime;
		hash ^= data[i + 2];
		hash *= fnv_prime;
		hash ^= data[i + 3];
		hash *= fnv_prime;
	}

	// Process remaining bytes (0-3 bytes)
	switch (key_size & 3) {
	case 3:
		hash ^= data[i + 2];
		hash *= fnv_prime;
		// fallthrough
	case 2:
		hash ^= data[i + 1];
		hash *= fnv_prime;
		// fallthrough
	case 1:
		hash ^= data[i];
		hash *= fnv_prime;
		// fallthrough
	case 0:
		break;
	}

	return hash;
}

// Default key comparison function using memcmp.
static inline bool
fwmap_default_key_equal(const void *a, const void *b, size_t size) {
	switch (size) {
	case 4: {
		uint32_t a_value, b_value;
		memcpy(&a_value, a, sizeof(a_value));
		memcpy(&b_value, b, sizeof(b_value));
		return a_value == b_value;
	}
	case 8: {
		uint64_t a_value, b_value;
		memcpy(&a_value, a, sizeof(a_value));
		memcpy(&b_value, b, sizeof(b_value));
		return a_value == b_value;
	}
	default:
		return memcmp(a, b, size) == 0;
	}
}

// Default copy functions using memcpy.
static inline void
fwmap_default_copy_key(void *dst, const void *src, size_t size) {
	memcpy(dst, src, size);
}

static inline void
fwmap_default_update_value(
	void *dst, const void *src, bool dst_empty, size_t size
) {
	(void)dst_empty;
	memcpy(dst, src, size);
}

static inline void
fwmap_default_promote_value(
	void *dst, const void *old_value, const void *new_value, size_t size
) {
	(void)dst, (void)old_value, (void)new_value, (void)size;
	// nop
	return;
}

// First write wins: a fresh layer entry inherits the value the deeper
// layer already carries, ignoring the value this insert proposed. The
// typedef names the incoming value first, the stale one second.
static inline void
fwmap_promote_value_keep_old(
	void *dst, const void *new_value, const void *old_value, size_t size
) {
	(void)new_value;
	memcpy(dst, old_value, size);
}

// Utility Operations
// ============================================================================

static inline fwmap_bucket_t *
fwmap_get_bucket(const fwmap_t *map, uint32_t hash) {
	fwmap_bucket_t *buckets = map->buckets.abs_view;
	return &buckets[hash & map->index_mask];
}

static inline fwmap_bucket_t *
fwmap_get_extra(const fwmap_t *map, uint32_t idx) {
	fwmap_bucket_t *buckets = map->buckets.abs_view;
	return &buckets[map->index_mask + 1 + idx];
}

// A bucket holds only indices reserved within index_size. Other callers
// validate their cursor before accessing either array.
static inline uint8_t *
fwmap_get_key(const fwmap_t *map, uint32_t idx) {
	uint8_t *keys = map->key_store.abs_view;
	return keys + (size_t)idx * map->key_size;
}

static inline uint8_t *
fwmap_get_value(const fwmap_t *map, uint32_t idx) {
	uint8_t *values = map->value_store.abs_view;
	return values + (size_t)idx * map->value_size;
}

static inline size_t
fwmap_size(const fwmap_t *map) {
	size_t total = 0;
	if (map) {
		for (size_t i = 0; i < map->worker_count; i++) {
			total += map->counters[i].total_elements;
		}
	}
	return total;
}

static inline bool
fwmap_empty(const fwmap_t *map) {
	if (map) {
		for (size_t i = 0; i < map->worker_count; i++) {
			if (map->counters[i].total_elements) {
				return false;
			}
		}
	}
	return true;
}

static inline size_t
fwmap_max_chain_length(const fwmap_t *map) {
	size_t chain = 0;
	if (map) {
		for (size_t i = 0; i < map->worker_count; i++) {
			if (chain < map->counters[i].max_chain) {
				chain = map->counters[i].max_chain;
			}
		}
	}
	return chain;
}

static inline uint64_t
fwmap_max_deadline(const fwmap_t *map) {
	uint64_t deadline = 0;
	for (size_t i = 0; i < map->worker_count; i++) {
		if (map->counters[i].max_deadline > deadline) {
			deadline = map->counters[i].max_deadline;
		}
	}
	return deadline;
}

static inline fwmap_stats_t
fwmap_get_stats(const fwmap_t *map) {
	fwmap_stats_t stats = {
		.index_size = map->index_size,
		.extra_bucket_count = map->extra_size,
		.max_chain_length = fwmap_max_chain_length(map),
		.total_elements = fwmap_size(map),
		.max_deadline = fwmap_max_deadline(map),
	};

	stats.memory_used = sizeof(*map) +
			    sizeof(fwmap_counter_t) * map->worker_count +
			    map->buckets.elem_len + map->key_store.elem_len +
			    map->value_store.elem_len;
	return stats;
}

static inline int64_t
fwmap_next_free_key(fwmap_t *map) {
	// A racing reservation can take the last slot. Check the actual
	// index after incrementing and undo an unsuccessful reservation.
	if (__atomic_load_n(&map->key_cursor, __ATOMIC_RELAXED) >=
	    map->index_size) {
		return -1;
	}
	uint32_t curr_key =
		__atomic_fetch_add(&map->key_cursor, 1, __ATOMIC_RELAXED);
	if (curr_key >= map->index_size) {
		__atomic_fetch_sub(&map->key_cursor, 1, __ATOMIC_RELAXED);
		return -1;
	}

	return curr_key;
}

// Utility function to update counters (max_chain, total_elements, and
// max_deadline).
static inline void
fwmap_update_counters(
	fwmap_t *map,
	uint16_t worker_idx,
	size_t chain_length,
	uint64_t increment_total,
	uint64_t deadline
) {
	fwmap_counter_t *counter = &map->counters[worker_idx];
	counter->total_elements += increment_total;
	if (chain_length > counter->max_chain) {
		counter->max_chain = chain_length;
	}
	if (deadline > counter->max_deadline) {
		counter->max_deadline = deadline;
	}
}

// Core Map Operations
// ============================================================================

// What one layer answers for a key it holds at or past its deadline.
//
// Absent to a reader of that layer, and the end of the search to a
// table of layers.
#define FWMAP_KEY_EXPIRED -2

// Find a key in one layer.
//
// Returns the key index on a hit, FWMAP_KEY_EXPIRED when the layer holds
// the key at or past its deadline, and -1 when it does not hold the key.
// The bucket read-lock, when asked for, is left held in every case.
static inline int64_t
fwmap_find_value_and_deadline(
	fwmap_t *map,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	uint64_t *deadline
) {
	fwmap_hash_fn_t hash_fn =
		(fwmap_hash_fn_t)fwmap_func_registry[map->hash_fn_id];
	fwmap_key_equal_fn_t key_equal_fn =
		(fwmap_key_equal_fn_t)fwmap_func_registry[map->key_equal_fn_id];

	uint64_t hash64 = hash_fn(key, map->key_size, map->hash_seed);
	uint32_t hash = (uint32_t)hash64;
	uint16_t sig = hash >> 16;
	sig = sig ? sig : 1;

	fwmap_bucket_t *bucket = fwmap_get_bucket(map, hash);

	if (lock) {
		rwlock_read_lock(&bucket->lock);
		*lock = &bucket->lock;
	}

	while (bucket) {
		for (size_t i = 0; i < FWMAP_BUCKET_ENTRIES; i++) {
			if (bucket->sig[i] == sig) {
				uint32_t key_idx = bucket->idx[i];
				uint8_t *other = fwmap_get_key(map, key_idx);
				if (key_equal_fn(key, other, map->key_size)) {
					if (bucket->deadline[i] <= now) {
						return FWMAP_KEY_EXPIRED;
					}
					if (value != NULL) {
						*value = fwmap_get_value(
							map, key_idx
						);
					}
					if (deadline != NULL) {
						*deadline = bucket->deadline[i];
					}
					return key_idx;
				}
			} else if (!bucket->sig[i]) {
				// Return early on first empty slot; no entries
				// should exist after an empty slot.
				return -1;
			}
		}

		// Index 0 represents a null pointer
		bucket = bucket->next ? fwmap_get_extra(map, bucket->next)
				      : NULL;
	}
	return -1;
}

// Find a live key in one layer: its index, or -1 when the layer does not
// hold it or holds it at or past its deadline.
static inline int64_t
fwmap_get_value_and_deadline(
	fwmap_t *map,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock,
	uint64_t *deadline
) {
	int64_t result = fwmap_find_value_and_deadline(
		map, now, key, value, lock, deadline
	);
	return result == FWMAP_KEY_EXPIRED ? -1 : result;
}

static inline int64_t
fwmap_get(
	fwmap_t *map,
	uint64_t now,
	const void *key,
	void **value,
	rwlock_t **lock
) {
	return fwmap_get_value_and_deadline(map, now, key, value, lock, NULL);
}

// The root write lock or external serialization must span discovery and commit.
struct fwmap_entry_discovery {
	fwmap_bucket_t *bucket;
	fwmap_bucket_t *last_bucket;
	uint8_t *key;
	size_t chain_length;
	uint32_t idx;
	uint32_t slot;
	uint16_t sig;
	bool matched;
};

static inline struct fwmap_entry_discovery
fwmap_entry_discover(
	fwmap_t *map, uint64_t now, const void *key, rwlock_t **lock
) {
	fwmap_hash_fn_t hash_fn =
		(fwmap_hash_fn_t)fwmap_func_registry[map->hash_fn_id];
	fwmap_key_equal_fn_t key_equal_fn =
		(fwmap_key_equal_fn_t)fwmap_func_registry[map->key_equal_fn_id];

	uint64_t hash64 = hash_fn(key, map->key_size, map->hash_seed);
	uint32_t hash = (uint32_t)hash64;
	uint16_t sig = hash >> 16;
	sig = sig ? sig : 1;

	fwmap_bucket_t *bucket = fwmap_get_bucket(map, hash);

	if (lock) {
		rwlock_write_lock(&bucket->lock);
		*lock = &bucket->lock;
	}

	size_t chain_length = 0;
	uint32_t vacant_slot = 0;
	fwmap_bucket_t *bucket_to_insert = NULL;
	fwmap_bucket_t *last_bucket = bucket;

	while (bucket) {
		last_bucket = bucket;
		chain_length += 1;

		for (uint32_t i = 0; i < FWMAP_BUCKET_ENTRIES; i++) {
			if (bucket->deadline[i] < now &&
			    bucket_to_insert == NULL) {
				bucket_to_insert = bucket;
				vacant_slot = i;
			}

			if (bucket->sig[i] == sig) {
				uint32_t idx = bucket->idx[i];
				uint8_t *other = fwmap_get_key(map, idx);
				if (key_equal_fn(key, other, map->key_size)) {
					return (struct fwmap_entry_discovery){
						.bucket = bucket,
						.key = other,
						.chain_length = chain_length,
						.idx = idx,
						.slot = i,
						.sig = sig,
						.matched = true,
					};
				}
			}

			if (bucket->deadline[i] == 0) {
				// The end of the chain
				if (bucket_to_insert == NULL) {
					bucket_to_insert = bucket;
					vacant_slot = i;
				}
				goto stop_lookup;
			}
		}

		// Index 0 represents a null pointer
		bucket = bucket->next ? fwmap_get_extra(map, bucket->next)
				      : NULL;
	}
stop_lookup:
	return (struct fwmap_entry_discovery){
		.bucket = bucket_to_insert,
		.last_bucket = last_bucket,
		.chain_length = chain_length,
		.slot = vacant_slot,
		.sig = sig,
	};
}

static inline fwmap_entry_t
fwmap_entry_commit(
	fwmap_t *map,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	struct fwmap_entry_discovery discovery
) {
	fwmap_bucket_t *bucket_to_insert = discovery.bucket;
	size_t chain_length = discovery.chain_length;
	uint32_t vacant_slot = discovery.slot;
	uint16_t sig = discovery.sig;
	uint64_t deadline = now + ttl;

	if (discovery.matched) {
		uint32_t idx = discovery.idx;
		bool empty = bucket_to_insert->deadline[vacant_slot] <= now;
		bucket_to_insert->deadline[vacant_slot] = deadline;
		fwmap_update_counters(
			map, worker_idx, chain_length, 0, deadline
		);
		return (fwmap_entry_t){
			.idx = idx,
			.key = discovery.key,
			.value = fwmap_get_value(map, idx),
			.empty = empty,
			.expired = empty,
		};
	}

	// key was not found
	if (bucket_to_insert == NULL) {
		/*
		 * There is no space in existing buckets try to allocate an
		 * extra one.
		 */
		if (__atomic_load_n(&map->extra_free_idx, __ATOMIC_RELAXED) >=
		    map->extra_size) {
			return (fwmap_entry_t){0};
		}

		uint32_t new_bucket_idx = __atomic_fetch_add(
			&map->extra_free_idx, 1, __ATOMIC_RELAXED
		);
		if (new_bucket_idx >= map->extra_size) {
			__atomic_fetch_sub(
				&map->extra_free_idx, 1, __ATOMIC_RELAXED
			);
			return (fwmap_entry_t){0};
		}

		discovery.last_bucket->next = new_bucket_idx;

		fwmap_bucket_t *new_bucket =
			fwmap_get_extra(map, new_bucket_idx);
		// Free extra buckets are still zero from map creation: a
		// claimed bucket is never handed back.
		new_bucket->next = 0;

		bucket_to_insert = new_bucket;
		vacant_slot = 0;

		chain_length += 1;
	}

	/*
	 * Check if slot already contains an existing key/value pair and
	 * replace them or allocate a new one.
	 */
	int64_t idx;
	if (bucket_to_insert->deadline[vacant_slot] > 0) {
		idx = (int64_t)bucket_to_insert->idx[vacant_slot];
		fwmap_update_counters(
			map, worker_idx, chain_length, 0, deadline
		);
	} else {
		// No assigned key/value pair - try to allocate a new one
		idx = fwmap_next_free_key(map);
		if (idx == -1) {
			return (fwmap_entry_t){0};
		}
		fwmap_update_counters(
			map, worker_idx, chain_length, 1, deadline
		);
	}

	bucket_to_insert->idx[vacant_slot] = (uint32_t)idx;
	bucket_to_insert->sig[vacant_slot] = sig;
	bucket_to_insert->deadline[vacant_slot] = deadline;

	return (fwmap_entry_t){
		.idx = idx,
		.key = fwmap_get_key(map, (uint32_t)idx),
		.value = fwmap_get_value(map, (uint32_t)idx),
		.empty = true,
	};
}

static inline fwmap_entry_t
fwmap_entry(
	fwmap_t *map,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const void *key,
	rwlock_t **lock
) {
	struct fwmap_entry_discovery discovery =
		fwmap_entry_discover(map, now, key, lock);
	return fwmap_entry_commit(map, worker_idx, now, ttl, discovery);
}

static inline int64_t
fwmap_put(
	fwmap_t *map,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const void *key,
	const void *value,
	rwlock_t **lock
) {
	fwmap_copy_key_fn_t copy_key_fn =
		(fwmap_copy_key_fn_t)fwmap_func_registry[map->copy_key_fn_id];
	fwmap_update_value_fn_t update_value_fn = (fwmap_update_value_fn_t
	)fwmap_func_registry[map->update_value_fn_id];

	fwmap_entry_t entry = fwmap_entry(map, worker_idx, now, ttl, key, lock);
	if (!entry.key) {
		return -1;
	}
	if (entry.empty) {
		copy_key_fn(entry.key, key, map->key_size);
	}
	update_value_fn(entry.value, value, entry.empty, map->value_size);

	return (int64_t)entry.idx;
}

/**
 * Thread-safe wrapper for fwmap_put using a global read-write lock.
 * Simple wrapper that acquires a write lock, calls the unsafe put, then
 * releases the lock.
 */
static inline int64_t
fwmap_put_safe(
	fwmap_t *map,
	uint16_t worker_idx,
	uint64_t now,
	uint64_t ttl,
	const void *key,
	const void *value
) {
	rwlock_t *lock = NULL;
	int64_t result =
		fwmap_put(map, worker_idx, now, ttl, key, value, &lock);
	if (lock) {
		rwlock_write_unlock(lock);
	}
	return result;
}

/*
 * Global function registry, defined once in the statemap library.
 *
 * The registry maps the stable fwmap_func_id_t identifiers stored in shared
 * memory to the callback implementations of this process. The generic
 * entries are installed by the library itself; consumers with domain-specific
 * callbacks (fwstate's fw4/fw6 keys and state values) install theirs at
 * startup through fwmap_func_registry_set, keeping the id space stable across
 * processes without a compile-time dependency between the libraries.
 */
extern void *fwmap_func_registry[FWMAP_FUNC_COUNT];

// Install a callback under its registry id. Startup-time only: entries are
// read without synchronization once traffic flows.
void
fwmap_func_registry_set(fwmap_func_id_t id, void *fn);
