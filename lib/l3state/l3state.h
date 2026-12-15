#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "lib/statemap/fwmap.h"
#include "lib/statemap/fwtable.h"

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
 * Client-to-VIP flow within the owning virtual service.
 *
 * Hash and equality cover every byte. Zero-fill IPv4 tails, reserved bytes
 * and absent ports. Portless flows still distinguish TCP from UDP.
 */
struct __attribute__((aligned(8))) l3s_key {
	uint8_t family;
	uint8_t transport;
	uint16_t src_port;
	uint16_t dst_port;
	uint8_t ports_present;
	uint8_t reserved;
	uint8_t src_addr[16];
	uint8_t dst_addr[16];
};

/*
 * The identity of the real server a flow is pinned to.
 *
 * The port discriminates same-address reals. The incarnation prevents a
 * removed and recreated endpoint from inheriting a live pin.
 */
struct l3s_value {
	// Address family of the pinned real server: 4 or 6. Any other value
	// marks an unoccupied slot.
	uint8_t family;
	uint8_t port_present;
	uint16_t port;
	uint32_t suppressed;
	// Absolute CLOCK_BOOTTIME deadline in milliseconds.
	uint64_t expires_at;
	// Destination address of the pinned real server; IPv4 uses the first
	// 4 bytes, zero-padded.
	uint8_t destination[16];
	uint8_t incarnation[32];
	// Zero until first write. Odd during publication, even afterwards.
	uint64_t sequence;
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

/*
 * Fill a layer configuration for an l3 state table.
 *
 * worker_count must cover every worker that will insert records; index_size
 * and extra_bucket_count size the layer's hash index and bucket store (zero
 * selects the defaults).
 */
static inline void
l3s_config(
	uint16_t worker_count,
	uint32_t index_size,
	uint32_t extra_bucket_count,
	fwmap_config_t *config
) {
	config->key_size = sizeof(struct l3s_key);
	config->value_size = sizeof(struct l3s_value);
	config->hash_fn_id = FWMAP_HASH_FNV1A;
	config->rand_fn_id = FWMAP_RAND_SECURE;
	config->copy_key_fn_id = FWMAP_COPY_KEY_DEFAULT;
	config->update_value_fn_id = FWMAP_UPDATE_VALUE_DEFAULT;
	config->promote_value_fn_id = FWMAP_PROMOTE_VALUE_KEEP_OLD;
	config->worker_count = worker_count;
	config->index_size = index_size != 0 ? index_size : L3S_INDEX_SIZE;
	config->extra_bucket_count = extra_bucket_count != 0
					     ? extra_bucket_count
					     : L3S_EXTRA_BUCKETS;
}

// Default record lifetime in milliseconds, for callers passing a ttl.
static inline uint64_t
l3s_default_ttl(void) {
	return L3S_TTL_SECONDS * 1000ull;
}

// Serialize lookup, preparation and commit for a key at its front root.
//
// All workers take locks from newest to oldest. A frozen back can only
// lose authority; a front slot can then be recycled without reviving it.
struct l3s_write {
	fwmap_t *front;
	fwmap_t *back;
	rwlock_t *front_lock;
	rwlock_t *back_lock;
	const struct l3s_key *key;
	struct fwmap_entry_discovery entry;
	struct l3s_value *previous;
	struct l3s_value *older;
};

static inline void
l3s_release(struct l3s_write *write) {
	if (write->back_lock) {
		rwlock_write_unlock(write->back_lock);
	}
	if (write->front_lock) {
		rwlock_write_unlock(write->front_lock);
	}
}

static inline rwlock_t *
l3s_lock(fwmap_t *layer, const struct l3s_key *key) {
	uint32_t index = fwmap_hash_fnv1a(key, sizeof(*key), layer->hash_seed) &
			 layer->index_mask;
	fwmap_bucket_t **chunks = ADDR_OF(&layer->buckets);
	fwmap_bucket_t *chunk =
		ADDR_OF(&chunks[index >> layer->buckets_chunk_shift]);
	rwlock_t *lock = &chunk[index & FWMAP_CHUNK_INDEX_MASK].lock;
	for (unsigned i = 0; i < 64; ++i) {
		int32_t empty = 0;
		if (atomic_compare_exchange_weak_explicit(
			    &lock->cnt,
			    &empty,
			    YANET_RWLOCK_WRITE,
			    memory_order_acquire,
			    memory_order_relaxed
		    )) {
			return lock;
		}
		cpu_pause();
	}
	return NULL;
}

static inline bool
l3s_begin(
	fwtable_t *table, const struct l3s_key *key, struct l3s_write *write
) {
	write->key = key;
	write->front = ATOMIC_ADDR_OF(&table->head);
	if (!write->front ||
	    !(write->front_lock = l3s_lock(write->front, key))) {
		return false;
	}
	write->back = ATOMIC_ADDR_OF(&write->front->next);
	if (write->back && !(write->back_lock = l3s_lock(write->back, key))) {
		return false;
	}
	return ATOMIC_ADDR_OF(&table->head) == write->front;
}

static inline const struct l3s_value *
l3s_discover(struct l3s_write *write, uint64_t now) {
	write->entry =
		fwmap_entry_discover(write->front, now, write->key, NULL);
	if (write->back) {
		struct fwmap_entry_discovery old = fwmap_entry_discover(
			write->back, now, write->key, NULL
		);
		if (old.matched) {
			write->older = (struct l3s_value *)fwmap_get_value(
				write->back, old.idx
			);
		}
	}
	if (write->entry.matched) {
		write->previous = (struct l3s_value *)fwmap_get_value(
			write->front, write->entry.idx
		);
	} else if (write->older && !write->older->suppressed) {
		write->previous = write->older;
	}
	return write->previous && write->previous->expires_at > now
		       ? write->previous
		       : NULL;
}

// The Go inspector loads the same aligned words without taking a lock.
static inline void
l3s_store_words(void *dst, const void *src, size_t size) {
	typedef uint64_t word_t __attribute__((may_alias));
	for (size_t i = 0; i < size / sizeof(word_t); ++i) {
		__atomic_store_n(
			&((word_t *)dst)[i],
			((const word_t *)src)[i],
			__ATOMIC_RELAXED
		);
	}
}

static inline bool
l3s_commit(
	struct l3s_write *write,
	uint16_t worker,
	uint64_t now,
	uint64_t ttl,
	struct l3s_value *value
) {
	if (ttl > UINT64_MAX - now || worker >= write->front->worker_count) {
		return false;
	}
	struct fwmap_entry_discovery d = write->entry;
	uint64_t seq = 0;
	if (d.bucket && d.bucket->deadline[d.slot]) {
		struct l3s_value *prior = (struct l3s_value *)fwmap_get_value(
			write->front, d.bucket->idx[d.slot]
		);
		seq = __atomic_load_n(&prior->sequence, __ATOMIC_RELAXED);
		if ((seq & 1) || seq >= UINT64_MAX - 1) {
			return false;
		}
	}
	value->expires_at = now + ttl;
	// Zero is the unallocated sentinel in fwmap, even at clock origin.
	if (!value->expires_at) {
		return false;
	}
	fwmap_entry_t entry =
		fwmap_entry_commit(write->front, worker, now, ttl, d);
	if (!entry.key) {
		return false;
	}
	struct l3s_value *slot = entry.value;
	__atomic_store_n(&slot->sequence, seq + 1, __ATOMIC_RELAXED);
	__atomic_thread_fence(__ATOMIC_RELEASE);
	l3s_store_words(entry.key, write->key, sizeof(*write->key));
	l3s_store_words(slot, value, offsetof(struct l3s_value, sequence));
	if (write->older && !write->older->suppressed) {
		// Physical inspection ignores suppression. Keep the first word
		// atomic.
		struct l3s_value old = *write->older;
		old.suppressed = 1;
		l3s_store_words(write->older, &old, sizeof(uint64_t));
	}
	__atomic_store_n(&slot->sequence, seq + 2, __ATOMIC_RELEASE);
	return true;
}
