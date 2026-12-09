#pragma once

#include <errno.h>

#include <rte_mbuf.h>
#include <rte_mempool.h>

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

// Objects a heap pool handed out and not yet returned, so the pool can
// release whatever a test left behind.
//
// Every heap object is a separate allocation, and only a return frees one, so
// a test that deliberately ends holding objects would otherwise leak them
// all. An allocator's pool keeps no such table: its objects go with the
// allocator's memory.
struct test_pool_live {
	void **objects;
	size_t count;
	size_t capacity;
};

static inline struct test_pool_live *
test_pool_live_of(const struct rte_mempool *mp) {
	return (struct test_pool_live *)((size_t *)mp->pool_data + 2);
}

// The allocator a pool takes its objects from, NULL for the heap.
static inline struct block_allocator **
test_pool_allocator_of(const struct rte_mempool *mp) {
	return (struct block_allocator **)(test_pool_live_of(mp) + 1);
}

static inline void
test_pool_live_add(struct rte_mempool *mp, void *obj) {
	struct test_pool_live *live = test_pool_live_of(mp);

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
	struct test_pool_live *live = test_pool_live_of(mp);

	for (size_t idx = live->count; idx-- > 0;) {
		if (live->objects[idx] == obj) {
			live->objects[idx] = live->objects[--live->count];
			return;
		}
	}
}

static int
test_pool_enqueue(struct rte_mempool *mp, void *const *obj_table, unsigned n) {
	struct block_allocator *allocator = *test_pool_allocator_of(mp);
	for (unsigned idx = 0; idx < n; idx++) {
		char *ptr = (char *)obj_table[idx] - mp->header_size;
		if (allocator != NULL) {
			block_allocator_bfree(
				allocator, ptr, mp->header_size + mp->elt_size
			);
			continue;
		}
		test_pool_live_remove(mp, obj_table[idx]);
		free(ptr);
	}
	*(size_t *)mp->pool_data -= n;

	return 0;
}

static int
test_pool_dequeue(struct rte_mempool *mp, void **obj_table, unsigned n) {
	// Exhaustion is defined by the outstanding count, whatever the heap or
	// the allocator still holds: refusing here keeps the reported
	// occupancy consistent with the capacity. An allocator's pool also
	// fails when the allocator is full.
	if (*(size_t *)mp->pool_data + n > mp->size) {
		return -ENOENT;
	}

	const size_t poison = ((const size_t *)mp->pool_data)[1];
	struct block_allocator *allocator = *test_pool_allocator_of(mp);
	for (unsigned idx = 0; idx < n; idx++) {
		size_t size = mp->header_size + mp->elt_size;
		void *ptr = allocator != NULL
				    ? block_allocator_balloc(allocator, size)
				    : aligned_alloc(
					      _Alignof(struct rte_mbuf), size
				      );
		if (ptr == NULL && allocator == NULL) {
			rte_panic("failed to allocate object");
		}
		// A full allocator fails the dequeue as an empty pool does.
		if (ptr == NULL) {
			test_pool_enqueue(mp, obj_table, idx);
			*(size_t *)mp->pool_data += idx;
			return -ENOENT;
		}
		memset(ptr, poison ? 0xA5 : 0, mp->header_size + mp->elt_size);

		struct rte_mempool_objhdr *hdr =
			(struct rte_mempool_objhdr
				 *)((char *)ptr + mp->header_size -
				    sizeof(struct rte_mempool_objhdr));
		hdr->mp = mp;
		hdr->iova =
			(rte_iova_t)(uintptr_t)((char *)ptr + mp->header_size);

		obj_table[idx] = (char *)ptr + mp->header_size;
		if (allocator == NULL) {
			test_pool_live_add(mp, obj_table[idx]);
		}

		rte_pktmbuf_init(mp, NULL, obj_table[idx], 0);
	}
	*(size_t *)mp->pool_data += n;

	return 0;
}

static unsigned
test_pool_get_count(const struct rte_mempool *mp) {
	return (unsigned)(mp->size - *(const size_t *)mp->pool_data);
}

static const struct rte_mempool_ops test_pool_ops = {
	.name = "test_pool_ops",
	.alloc = test_pool_alloc,
	.free = test_pool_free,
	.enqueue = test_pool_enqueue,
	.dequeue = test_pool_dequeue,
	.get_count = test_pool_get_count,
};

// The default mock capacity, preserving the occupancy the pool reported
// before sizing became configurable.
#define TEST_MEMPOOL_DEFAULT_SIZE 1024

// Fixture pools backing the tx pipe and staging tests: those tests hold
// several deferred-free ring fills at once, so the default above is far
// too small once the pool enforces its capacity.
#define TEST_MEMPOOL_TX_FIXTURE_SIZE (1u << 14)

// Create a pool of size mbufs taken from the allocator, or from the heap
// when it is NULL.
//
// The allocator's objects are never tracked: whatever a test ends holding
// goes with the allocator's memory.
static inline struct rte_mempool *
test_mempool_create_in(uint32_t size, struct block_allocator *allocator) {
	rte_mempool_ops_table.num_ops = 0;
	rte_mempool_register_ops(&test_pool_ops);

	// The outstanding-object counter, the poison flag, the live-object
	// table and the allocator live right after the private data.
	//
	// The table's entries are allocated separately because their number is
	// not known in advance, so the pool must be released through its own
	// teardown rather than a plain free.
	size_t private_data_size = sizeof(struct rte_pktmbuf_pool_private);
	struct rte_mempool *mp =
		calloc(1,
		       sizeof(struct rte_mempool) + private_data_size +
			       2 * sizeof(size_t) +
			       sizeof(struct test_pool_live) +
			       sizeof(struct block_allocator *));
	mp->flags |= RTE_MEMPOOL_F_POOL_CREATED;
	mp->socket_id = 0;
	mp->cache_size = 0;
	mp->size = size;
	mp->elt_size = sizeof(struct rte_mbuf) + MBUF_MAX_SIZE;
	mp->header_size = sizeof(struct rte_mempool_objhdr);
	// The mbuf after the header keeps its own alignment.
	size_t align = _Alignof(struct rte_mbuf);
	if (mp->header_size % align != 0) {
		mp->header_size += align - (mp->header_size % align);
	}
	mp->private_data_size = private_data_size;
	mp->pool_data =
		(char *)mp + sizeof(struct rte_mempool) + private_data_size;
	*test_pool_allocator_of(mp) = allocator;
	rte_pktmbuf_pool_init(mp, NULL);
	return mp;
}

static inline struct rte_mempool *
test_mempool_create_sized(uint32_t size) {
	return test_mempool_create_in(size, NULL);
}

static inline struct rte_mempool *
test_mempool_create(void) {
	return test_mempool_create_sized(TEST_MEMPOOL_DEFAULT_SIZE);
}

// Release resources allocated by test_mempool_create().
static inline void
test_mempool_free(struct rte_mempool *mp) {
	// Release whatever a test finished holding on the heap. Only a return
	// frees a heap object, so anything still live here would otherwise
	// leak.
	struct test_pool_live *live = test_pool_live_of(mp);
	for (size_t idx = 0; idx < live->count; ++idx) {
		free((char *)live->objects[idx] - mp->header_size);
	}
	free(live->objects);

	// Do NOT call rte_mempool_free — the test pool is not a real DPDK
	// pool and has no backing memory to tear down that way.
	free(mp);
}

// Number of mock-pool objects currently dequeued but not yet enqueued back.
static inline size_t
test_mempool_outstanding(const struct rte_mempool *mp) {
	return *(const size_t *)mp->pool_data;
}

// Fill newly dequeued objects with a poison pattern for allocator tests.
static inline void
test_mempool_poison(struct rte_mempool *mp, int enabled) {
	((size_t *)mp->pool_data)[1] = (size_t)enabled;
}
