#pragma once

#include <errno.h>
#include <pthread.h>

#include <rte_mbuf.h>
#include <rte_mempool.h>

#include <stdbool.h>
#include <stdlib.h>
#include <string.h>

#include "common/memory_block.h"
#include "yanet_build_config.h" // MBUF_MAX_SIZE

static int
test_pool_alloc(struct rte_mempool *mp) {
	(void)mp;
	rte_panic("unimplemented: pool's internal data alloc");
	return 0;
}

static void
test_pool_free(struct rte_mempool *mp) {
	(void)mp;
	rte_panic("unimplemented: pool's internal data free");
}

// One bit per RX slot. The block, including its unused tail, goes back
// to its allocator as soon as the last live bit clears.
//
// Keep bookkeeping outside the block so every slot starts on the same
// boundary it would have in a populated DPDK pool.
struct test_rx_block {
	struct test_rx_block *next;
	uint8_t *base;
	size_t size;
	uint64_t slots;
	uint64_t live;
};

struct test_pool {
	pthread_mutex_t lock;
	size_t outstanding;
	bool poison;
	struct block_allocator *allocator;
	struct test_rx_block *blocks;
	size_t stride;
	// Heap fixtures keep one allocation per object.
	void **objects;
	size_t count;
	size_t capacity;
};

static inline struct test_pool *
test_pool_of(const struct rte_mempool *mp) {
	return mp->pool_data;
}

static inline void
test_rx_block_free(struct test_pool *pool, struct test_rx_block *block) {
	if (pool->allocator != NULL) {
		block_allocator_bfree(
			pool->allocator, block->base, block->size
		);
	} else {
		free(block->base);
	}
	free(block);
}

static inline struct test_rx_block *
test_rx_block_new(struct test_pool *pool) {
	struct test_rx_block *block = calloc(1, sizeof(*block));
	if (block == NULL) {
		return NULL;
	}

	// Prefer the largest buddy block whose slots fit the bitmap. Smaller
	// arenas and fragmented pools can still supply a partial block.
	size_t size = MEMORY_BLOCK_ALLOCATOR_MAX_SIZE;
	while (size / pool->stride > 64) {
		size >>= 1;
	}
	for (; size >= pool->stride; size >>= 1) {
		block->base =
			pool->allocator != NULL
				? block_allocator_balloc(pool->allocator, size)
				: aligned_alloc(RTE_MEMPOOL_ALIGN, size);
		if (block->base != NULL) {
			break;
		}
	}
	if (block->base == NULL) {
		free(block);
		return NULL;
	}
	block->size = size;
	if ((uintptr_t)block->base % RTE_MEMPOOL_ALIGN != 0 ||
	    (uintptr_t)block->base % _Alignof(struct rte_mbuf) != 0) {
		test_rx_block_free(pool, block);
		return NULL;
	}
	block->slots = UINT64_MAX >> (64 - size / pool->stride);
	asan_poison_memory_region(block->base, size);
	block->next = pool->blocks;
	pool->blocks = block;
	return block;
}

static inline void *
test_rx_take(struct test_pool *pool) {
	struct test_rx_block *block = pool->blocks;
	while (block != NULL && block->live == block->slots) {
		block = block->next;
	}
	if (block == NULL) {
		block = test_rx_block_new(pool);
		if (block == NULL) {
			return NULL;
		}
	}
	unsigned idx = __builtin_ctzll(block->slots & ~block->live);
	block->live |= UINT64_C(1) << idx;
	return block->base + idx * pool->stride;
}

static inline void
test_rx_return(struct test_pool *pool, void *ptr) {
	for (struct test_rx_block **link = &pool->blocks; *link != NULL;
	     link = &(*link)->next) {
		struct test_rx_block *block = *link;
		uintptr_t offset = (uintptr_t)ptr - (uintptr_t)block->base;
		if (offset > block->size - pool->stride) {
			continue;
		}
		uint64_t bit = UINT64_C(1) << (offset / pool->stride);
		if (offset % pool->stride != 0 || !(block->live & bit)) {
			break;
		}
		block->live &= ~bit;
		if (block->live == 0) {
			*link = block->next;
			test_rx_block_free(pool, block);
		} else {
			asan_poison_memory_region(ptr, pool->stride);
		}
		return;
	}
	rte_panic("unexpected RX slot returned to test pool");
}

// The padding before the object header guards the previous mbuf's tail,
// even when both neighbors are live.
static inline struct rte_mempool_objhdr *
test_pool_header(struct rte_mempool *mp, void *slot) {
	uint8_t *object = (uint8_t *)slot + mp->header_size;
	struct rte_mempool_objhdr *header = (void *)(object - sizeof(*header));
	asan_unpoison_memory_region(header, sizeof(*header) + mp->elt_size);
	return header;
}

// RX fills the entire element on every dequeue. A benchmark only needs
// the descriptor and headroom before the client writes the frame.
static inline struct rte_mbuf *
test_pool_init_mbuf(struct rte_mempool *mp, void *slot, size_t fill) {
	struct test_pool *pool = test_pool_of(mp);
	struct rte_mempool_objhdr *header = test_pool_header(mp, slot);
	struct rte_mbuf *mbuf = (void *)(header + 1);
	memset(header, pool->poison ? 0xA5 : 0, sizeof(*header) + fill);
	header->mp = mp;
	header->iova = (rte_iova_t)(uintptr_t)mbuf;
	rte_pktmbuf_init(mp, NULL, mbuf, 0);
	++pool->outstanding;
	return mbuf;
}

// A cross-process allocator shadow refresh only sees whole blocks.
// Restore the boundaries of live objects inside each RX block as well.
static inline void
test_rx_sync_shadow(struct rte_mempool *mp) {
	struct test_pool *pool = test_pool_of(mp);
	for (struct test_rx_block *block = pool->blocks; block != NULL;
	     block = block->next) {
		asan_poison_memory_region(block->base, block->size);
		for (uint64_t live = block->live; live; live &= live - 1) {
			size_t offset = __builtin_ctzll(live) * pool->stride;
			test_pool_header(mp, block->base + offset);
		}
	}
}

static inline void
test_pool_live_add(struct rte_mempool *mp, void *obj) {
	struct test_pool *live = test_pool_of(mp);

	if (live->count == live->capacity) {
		size_t capacity = live->capacity ? live->capacity * 2 : 64;
		void **grown = (void **)realloc(
			live->objects, capacity * sizeof(void *)
		);
		if (grown == NULL) {
			rte_panic("failed to grow the live-object table");
		}
		live->objects = grown;
		live->capacity = capacity;
	}

	live->objects[live->count++] = obj;
}

static inline void
test_pool_live_remove(struct rte_mempool *mp, void *obj) {
	struct test_pool *live = test_pool_of(mp);

	for (size_t idx = live->count; idx-- > 0;) {
		if (live->objects[idx] == obj) {
			live->objects[idx] = live->objects[--live->count];
			return;
		}
	}
}

static int
test_pool_enqueue_locked(
	struct rte_mempool *mp, void *const *obj_table, unsigned n
) {
	struct test_pool *pool = test_pool_of(mp);
	for (unsigned idx = 0; idx < n; idx++) {
		char *ptr = (char *)obj_table[idx] - mp->header_size;
		if (pool->stride != 0) {
			test_rx_return(pool, ptr);
		} else {
			test_pool_live_remove(mp, obj_table[idx]);
			free(ptr);
		}
	}
	pool->outstanding -= n;

	return 0;
}

static int
test_pool_dequeue_locked(struct rte_mempool *mp, void **obj_table, unsigned n) {
	// Exhaustion is defined by the outstanding count, whatever the heap or
	// the allocator still holds: refusing here keeps the reported
	// occupancy consistent with the capacity. An allocator's pool also
	// fails when the allocator is full.
	struct test_pool *pool = test_pool_of(mp);
	if (pool->outstanding > mp->size || n > mp->size - pool->outstanding) {
		return -ENOENT;
	}

	for (unsigned idx = 0; idx < n; idx++) {
		void *slot;
		if (pool->stride != 0) {
			slot = test_rx_take(pool);
			if (slot == NULL) {
				test_pool_enqueue_locked(mp, obj_table, idx);
				return -ENOENT;
			}
		} else {
			size_t size = mp->header_size + mp->elt_size;
			slot = aligned_alloc(_Alignof(struct rte_mbuf), size);
			if (slot == NULL) {
				rte_panic("failed to allocate object");
			}
			memset(slot, pool->poison ? 0xA5 : 0, mp->header_size);
		}
		obj_table[idx] = test_pool_init_mbuf(mp, slot, mp->elt_size);
		if (pool->stride == 0) {
			test_pool_live_add(mp, obj_table[idx]);
		}
	}

	return 0;
}

// Both workers share the capacity check, rollback and live-object table.
static int
test_pool_enqueue(struct rte_mempool *mp, void *const *objects, unsigned n) {
	pthread_mutex_t *lock = &test_pool_of(mp)->lock;
	pthread_mutex_lock(lock);
	int status = test_pool_enqueue_locked(mp, objects, n);
	pthread_mutex_unlock(lock);
	return status;
}

static int
test_pool_dequeue(struct rte_mempool *mp, void **objects, unsigned n) {
	pthread_mutex_t *lock = &test_pool_of(mp)->lock;
	pthread_mutex_lock(lock);
	int status = test_pool_dequeue_locked(mp, objects, n);
	pthread_mutex_unlock(lock);
	return status;
}

static unsigned
test_pool_get_count(const struct rte_mempool *mp) {
	struct test_pool *pool = test_pool_of(mp);
	pthread_mutex_lock(&pool->lock);
	unsigned count = mp->size - pool->outstanding;
	pthread_mutex_unlock(&pool->lock);
	return count;
}

static const struct rte_mempool_ops test_pool_ops = {
	.name = "test_pool_ops",
	.alloc = test_pool_alloc,
	.free = test_pool_free,
	.enqueue = test_pool_enqueue,
	.dequeue = test_pool_dequeue,
	.get_count = test_pool_get_count,
};

// Standalone fixtures and the harness include this header in different
// translation units. Register once, before any of them starts threads.
RTE_INIT(test_pool_register) {
	struct rte_mempool mp = {0};
	if (rte_mempool_set_ops_byname(&mp, test_pool_ops.name, NULL) != 0) {
		rte_mempool_register_ops(&test_pool_ops);
	}
}

// The default mock capacity, preserving the occupancy the pool reported
// before sizing became configurable.
#define TEST_MEMPOOL_DEFAULT_SIZE 1024

// Fixture pools backing the tx pipe and staging tests: those tests hold
// several deferred-free ring fills at once, so the default above is far
// too small once the pool enforces its capacity.
#define TEST_MEMPOOL_TX_FIXTURE_SIZE (1u << 14)

static inline struct rte_mempool *
test_mempool_new(uint32_t size) {
	size_t private_data_size = sizeof(struct rte_pktmbuf_pool_private);
	size_t bytes = sizeof(struct rte_mempool) + private_data_size +
		       sizeof(struct test_pool);
	const size_t align = _Alignof(struct rte_mempool);
	struct rte_mempool *mp =
		aligned_alloc(align, RTE_ALIGN_CEIL(bytes, align));
	if (mp == NULL) {
		return NULL;
	}
	memset(mp, 0, bytes);
	if (rte_mempool_set_ops_byname(mp, test_pool_ops.name, NULL) != 0) {
		free(mp);
		return NULL;
	}
	mp->flags |= RTE_MEMPOOL_F_POOL_CREATED;
	mp->socket_id = 0;
	mp->cache_size = 0;
	mp->size = size;
	mp->private_data_size = private_data_size;
	mp->pool_data =
		(char *)mp + sizeof(struct rte_mempool) + private_data_size;
	if (pthread_mutex_init(&test_pool_of(mp)->lock, NULL)) {
		free(mp);
		return NULL;
	}
	return mp;
}

// RX uses the worker's element size, which includes the mbuf itself.
static inline struct rte_mempool *
test_mempool_create_in(uint32_t size, struct block_allocator *allocator) {
	const uint32_t flags = MEMPOOL_F_SP_PUT | MEMPOOL_F_SC_GET;
	struct rte_mempool_objsz layout;
	if (MBUF_MAX_SIZE < sizeof(struct rte_mbuf) + RTE_PKTMBUF_HEADROOM ||
	    MBUF_MAX_SIZE > sizeof(struct rte_mbuf) + UINT16_MAX ||
	    !rte_mempool_calc_obj_size(MBUF_MAX_SIZE, flags, &layout) ||
	    layout.elt_size > sizeof(struct rte_mbuf) + UINT16_MAX ||
	    layout.header_size < sizeof(struct rte_mempool_objhdr) ||
	    layout.total_size != (size_t)layout.header_size + layout.elt_size +
					 layout.trailer_size ||
	    layout.total_size > MEMORY_BLOCK_ALLOCATOR_MAX_SIZE ||
	    layout.header_size % _Alignof(struct rte_mbuf) != 0 ||
	    layout.total_size % _Alignof(struct rte_mbuf) != 0) {
		return NULL;
	}
	struct rte_mempool *mp = test_mempool_new(size);
	if (mp == NULL) {
		return NULL;
	}
	mp->flags |= flags;
	mp->elt_size = layout.elt_size;
	mp->header_size = layout.header_size;
	mp->trailer_size = layout.trailer_size;
	test_pool_of(mp)->allocator = allocator;
	test_pool_of(mp)->stride = layout.total_size;
	rte_pktmbuf_pool_init(mp, NULL);
	return mp;
}

static inline struct rte_mempool *
test_mempool_create_sized(uint32_t size) {
	struct rte_mempool *mp = test_mempool_new(size);
	if (mp == NULL) {
		return NULL;
	}
	mp->elt_size = sizeof(struct rte_mbuf) + MBUF_MAX_SIZE;
	mp->header_size = RTE_ALIGN_CEIL(
		sizeof(struct rte_mempool_objhdr), _Alignof(struct rte_mbuf)
	);
	rte_pktmbuf_pool_init(mp, NULL);
	return mp;
}

static inline struct rte_mempool *
test_mempool_create(void) {
	return test_mempool_create_sized(TEST_MEMPOOL_DEFAULT_SIZE);
}

// Release resources allocated by test_mempool_create().
static inline void
test_mempool_free(struct rte_mempool *mp) {
	// Return whatever a test finished holding: only a return frees an
	// object, so anything still live here would otherwise leak.
	struct test_pool *live = test_pool_of(mp);
	while (live->blocks != NULL) {
		struct test_rx_block *block = live->blocks;
		live->blocks = block->next;
		test_rx_block_free(live, block);
	}
	while (live->count > 0) {
		test_pool_enqueue(mp, &live->objects[live->count - 1], 1);
	}
	free(live->objects);
	pthread_mutex_destroy(&live->lock);

	// Do NOT call rte_mempool_free — the test pool is not a real DPDK
	// pool and has no backing memory to tear down that way.
	free(mp);
}

// Number of mock-pool objects currently dequeued but not yet enqueued back.
static inline size_t
test_mempool_outstanding(const struct rte_mempool *mp) {
	struct test_pool *pool = test_pool_of(mp);
	pthread_mutex_lock(&pool->lock);
	size_t count = pool->outstanding;
	pthread_mutex_unlock(&pool->lock);
	return count;
}

// Fill newly dequeued objects with a poison pattern for allocator tests.
static inline void
test_mempool_poison(struct rte_mempool *mp, int enabled) {
	test_pool_of(mp)->poison = enabled != 0;
}
