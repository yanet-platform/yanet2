// A worker clone must fit in one fresh mbuf.
//
// A prepend can grow a single-segment source beyond that limit. A failed
// copy must leave its credits available for a later, shorter prefix.

#include <stdbool.h>
#include <stdint.h>
#include <string.h>

#include <rte_mbuf.h>

#include "common/test_assert.h"

#include "lib/controlplane/config/econtext.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/schedule.h"
#include "lib/dataplane/worker/worker.h"
#include "lib/dataplane_ut/mempool.h"
#include "lib/logging/log.h"

// Compare the requested prefix and metadata of two independent packets.
static int
assert_clone_correct(
	const struct packet *src, const struct packet *clone, uint32_t pkt_len
) {
	TEST_ASSERT_NOT_NULL(clone, "clone must be non-NULL");
	TEST_ASSERT_EQUAL(clone->mbuf->nb_segs, 1, "single segment");
	TEST_ASSERT_NULL(clone->mbuf->next, "no chained mbuf");
	TEST_ASSERT_EQUAL(clone->mbuf->pkt_len, pkt_len, "pkt_len must match");
	TEST_ASSERT_EQUAL(clone->mbuf->data_len, pkt_len, "segment length");
	TEST_ASSERT_EQUAL(clone->data_len, pkt_len, "cached length");
	TEST_ASSERT(src->mbuf->data_len >= pkt_len, "short source");
	const void *payload = rte_pktmbuf_mtod(src->mbuf, const void *);
	const void *copy = rte_pktmbuf_mtod(clone->mbuf, const void *);
	TEST_ASSERT(
		memcmp(payload, copy, pkt_len) == 0,
		"payload must match byte-for-byte"
	);
	TEST_ASSERT_EQUAL(clone->mbuf->port, src->mbuf->port, "port preserved");
	TEST_ASSERT_EQUAL(clone->hash, src->hash, "hash preserved");
	TEST_ASSERT_EQUAL(clone->flags, src->flags, "flags preserved");
	TEST_ASSERT_EQUAL(clone->vlan, src->vlan, "vlan preserved");
	TEST_ASSERT(src->recirc_initialized, "source budget uninitialized");
	TEST_ASSERT(clone->recirc_initialized, "clone budget uninitialized");
	TEST_ASSERT_EQUAL(
		clone->fragment_offset,
		src->fragment_offset,
		"fragment_offset preserved"
	);
	TEST_ASSERT_NULL(clone->next, "clone chain pointer must be NULL");
	TEST_ASSERT(
		clone->mbuf->buf_addr != src->mbuf->buf_addr,
		"clone must be a distinct mbuf"
	);
	return TEST_SUCCESS;
}

// Verifies that a clone splits only the unspent budget, not the limit.
static int
test_remaining_credits(struct rte_mempool *pool) {
	struct dp_worker worker = {.rx_mempool = pool};
	struct packet *src = worker_packet_alloc(&worker);
	TEST_ASSERT_NOT_NULL(src, "source allocation");
	char *data = rte_pktmbuf_append(src->mbuf, 64);
	TEST_ASSERT_NOT_NULL(data, "source payload");
	memset(data, 0xAB, 64);
	packet_refresh_data_len(src);
	src->mbuf->port = 7;
	src->hash = 0xDEADBEEF;
	src->flags = 1;
	src->vlan = 200;
	src->fragment_offset = 42;
	packet_recirc_init(src, 5);

	struct packet *clone = worker_clone_packet(&worker, src, 64);
	TEST_ASSERT_SUCCESS(assert_clone_correct(src, clone, 64), "full copy");
	TEST_ASSERT_EQUAL(src->recirc_remaining, 3, "source keeps odd credit");
	TEST_ASSERT_EQUAL(clone->recirc_remaining, 2, "clone gets half");
	TEST_ASSERT(
		packet_recirc_try_redirect(clone, PACKET_RECIRC_LIMIT_DEFAULT),
		"clone must spend its assigned budget"
	);
	TEST_ASSERT_EQUAL(src->recirc_remaining, 3, "source share unchanged");
	TEST_ASSERT_EQUAL(clone->recirc_remaining, 1, "one credit spent");
	worker_packet_free(clone);

	clone = worker_clone_packet_prefix(&worker, src, 64, UINT32_MAX);
	TEST_ASSERT_SUCCESS(assert_clone_correct(src, clone, 64), "past end");
	worker_packet_free(clone);
	worker_packet_free(src);
	return TEST_SUCCESS;
}

static int
test_packet_alloc_resets_metadata(struct rte_mempool *pool) {
	struct dp_worker dp_worker = {0};
	dp_worker.rx_mempool = pool;

	test_mempool_poison(pool, 1);
	struct packet *packet = worker_packet_alloc(&dp_worker);
	test_mempool_poison(pool, 0);
	TEST_ASSERT_NOT_NULL(packet, "packet allocation must succeed");
	TEST_ASSERT_NULL(packet->next, "new packet chain pointer must be NULL");
	TEST_ASSERT_EQUAL(packet->hash, 0, "new packet hash must be zero");
	TEST_ASSERT_EQUAL(packet->flags, 0, "new packet flags must be zero");
	TEST_ASSERT_EQUAL(packet->vlan, 0, "new packet vlan must be zero");
	TEST_ASSERT_EQUAL(
		packet->recirc_remaining,
		0,
		"new packet recirculation remaining budget must be zero"
	);
	TEST_ASSERT_EQUAL(
		packet->recirc_initialized,
		0,
		"new packet recirculation state must be uninitialized"
	);
	TEST_ASSERT_EQUAL(
		packet->fragment_offset,
		0,
		"new packet fragment offset must be zero"
	);
	TEST_ASSERT_EQUAL(
		packet->data_len, 0, "new packet data length must be zero"
	);
	worker_packet_free(packet);
	return TEST_SUCCESS;
}

static int
test_recirc_drop_counts_full_packet(struct rte_mempool *pool) {
	struct dp_worker worker = {.rx_mempool = pool};
	struct packet *packet = worker_packet_alloc(&worker);
	TEST_ASSERT_NOT_NULL(packet, "packet allocation");

	const uint16_t len = 40;
	if (rte_pktmbuf_append(packet->mbuf, len) == NULL) {
		worker_packet_free(packet);
		return TEST_FAILED;
	}
	packet_refresh_data_len(packet);

	// The row of the entry's counters, six of two values; the
	// recirculation drops are the fifth, behind four.
	struct device_entry_ectx entry = {0};
	uint64_t counters[12] = {0};
	entry.counter_packet = (struct counter_value_handle *)counters;

	device_entry_ectx_count_recirc_drop(&entry, packet);
	worker_packet_free(packet);

	TEST_ASSERT_EQUAL(counters[8], 1, "recirc drop packet count");
	TEST_ASSERT_EQUAL(counters[9], len, "recirc drop byte count");
	return TEST_SUCCESS;
}

// Verifies that a refused full copy leaves the exact-fit prefix available.
static int
test_jumbo(struct rte_mempool *pool) {
	struct dp_worker worker = {.rx_mempool = pool};
	struct packet *src = worker_packet_alloc(&worker);
	TEST_ASSERT_NOT_NULL(src, "source allocation");
	const uint16_t cap = rte_pktmbuf_tailroom(src->mbuf);
	char *data = rte_pktmbuf_append(src->mbuf, cap);
	TEST_ASSERT_NOT_NULL(data, "fill source");
	memset(data, 0xA0, cap);
	char *first = packet_headroom_prepend(src->mbuf, 1);
	TEST_ASSERT_NOT_NULL(first, "prepend one byte");
	*first = 1;
	packet_refresh_data_len(src);

	size_t live = test_mempool_outstanding(pool);
	struct packet *clone = worker_clone_packet(&worker, src, 5);
	TEST_ASSERT_NULL(clone, "full copy exceeds capacity by one byte");
	TEST_ASSERT_EQUAL(test_mempool_outstanding(pool), live, "copy leaked");
	TEST_ASSERT_EQUAL(src->recirc_initialized, 0, "budget initialized");
	TEST_ASSERT_EQUAL(src->recirc_remaining, 0, "budget changed");
	TEST_ASSERT_EQUAL(src->mbuf->pkt_len, cap + 1u, "source truncated");

	clone = worker_clone_packet_prefix(&worker, src, 5, cap);
	TEST_ASSERT_SUCCESS(assert_clone_correct(src, clone, cap), "exact fit");
	TEST_ASSERT_EQUAL(src->recirc_remaining, 3, "source keeps odd credit");
	TEST_ASSERT_EQUAL(clone->recirc_remaining, 2, "clone gets half");
	worker_packet_free(clone);

	const uint16_t other = 1u << PACKET_FLAG_FWSTATE_SYNC_INTERNAL;
	const uint16_t marked = other | (1u << PACKET_FLAG_REVERSE_TCP);
	src->flags = marked;
	clone = worker_clone_packet_prefix(&worker, src, 5, cap + 1);
	TEST_ASSERT_NULL(clone, "oversized prefix must fail");
	TEST_ASSERT_EQUAL(src->flags, marked, "lost handoff on failure");
	TEST_ASSERT_EQUAL(src->recirc_remaining, 3, "spent credits on failure");

	// Verifies that only the original retains a handoff, even with no
	// credits.
	src->recirc_remaining = 0;
	clone = worker_clone_packet_prefix(&worker, src, 5, cap);
	TEST_ASSERT_NOT_NULL(clone, "marked prefix");
	TEST_ASSERT_EQUAL(src->flags, marked, "original handoff");
	TEST_ASSERT_EQUAL(
		clone->flags, other | PACKET_REVERSE_FLAGS, "invalid copy"
	);
	worker_packet_free(clone);
	worker_packet_free(src);
	return TEST_SUCCESS;
}

// Verifies that even an empty prefix needs space for the packet metadata.
static int
test_short_headroom(struct rte_mempool *pool) {
	struct packet src = {.mbuf = rte_pktmbuf_alloc(pool)};
	TEST_ASSERT_NOT_NULL(src.mbuf, "source allocation");
	TEST_ASSERT_NOT_NULL(rte_pktmbuf_append(src.mbuf, 1), "source byte");
	packet_refresh_data_len(&src);

	struct rte_mempool *small = test_mempool_create_sized(1);
	TEST_ASSERT_NOT_NULL(small, "destination pool");
	struct rte_pktmbuf_pool_private config = {
		.mbuf_data_room_size = sizeof(struct packet) - 1,
	};
	rte_pktmbuf_pool_init(small, &config);
	struct dp_worker worker = {.rx_mempool = small};
	bool rejected = worker_clone_packet_prefix(&worker, &src, 5, 0) == NULL;
	size_t live = test_mempool_outstanding(small);
	test_mempool_free(small);
	rte_pktmbuf_free(src.mbuf);

	TEST_ASSERT(rejected, "descriptor does not fit");
	TEST_ASSERT_EQUAL(live, 0, "destination leaked");
	TEST_ASSERT_EQUAL(src.recirc_initialized, 0, "budget initialized");
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");

	struct rte_mempool *pool = test_mempool_create();
	if (pool == NULL) {
		LOG(ERROR, "test_mempool_create failed");
		return TEST_FAILED;
	}

	struct {
		const char *name;
		int (*fn)(struct rte_mempool *);
	} tests[] = {
		{"packet_alloc_resets_metadata",
		 test_packet_alloc_resets_metadata},
		{"recirc_drop_counts_full_packet",
		 test_recirc_drop_counts_full_packet},
		{"remaining_credits", test_remaining_credits},
		{"jumbo_exact_fit_after_refusal", test_jumbo},
		{"short_headroom", test_short_headroom},
	};

	size_t total = sizeof(tests) / sizeof(tests[0]);
	size_t failed = 0;

	for (size_t idx = 0; idx < total; idx++) {
		LOG(INFO,
		    "[%zu/%zu] running %s...",
		    idx + 1,
		    total,
		    tests[idx].name);
		size_t live = test_mempool_outstanding(pool);
		if (tests[idx].fn(pool) != TEST_SUCCESS) {
			LOG(ERROR, "%s FAILED", tests[idx].name);
			failed++;
		} else if (test_mempool_outstanding(pool) != live) {
			LOG(ERROR, "%s leaked mbufs", tests[idx].name);
			failed++;
		} else {
			LOG(INFO, "%s passed", tests[idx].name);
		}
	}

	test_mempool_free(pool);

	if (failed == 0) {
		LOG(INFO, "all %zu worker_clone tests passed", total);
	} else {
		LOG(ERROR, "%zu/%zu worker_clone tests failed", failed, total);
	}

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
