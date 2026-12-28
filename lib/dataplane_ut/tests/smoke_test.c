// Harness lifetime, worker rounds and RX pool ownership.
//
// Small, bounded arenas force reuse and physical exhaustion independently
// of the worker's logical allocation budget.

#include "api/agent.h"
#include "common/memory_address.h"
#include "common/test_assert.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane_ut/mempool.h"
#include "lib/dataplane_ut/stages.h"

#include <errno.h>
#include <string.h>
#include <time.h>

#include <rte_mbuf.h>

// Verifies that returning a middle slot restores only that slot, including
// its pool identity, while another pool can use the same allocator.
static int
run_rx_reuse_test(void) {
	struct rte_mempool_objsz layout;
	size_t stride = rte_mempool_calc_obj_size(
		MBUF_MAX_SIZE, MEMPOOL_F_SP_PUT | MEMPOOL_F_SC_GET, &layout
	);
	struct block_allocator allocator;
	block_allocator_init(&allocator);
	size_t size = block_allocator_pool_size(
		&allocator, block_allocator_pool_index(&allocator, 3 * stride)
	);
	void *arena = aligned_alloc(size, 2 * size);
	TEST_ASSERT_NOT_NULL(arena, "RX arena allocation failed");
	block_allocator_put_arena(&allocator, arena, size);
	struct rte_mempool *pool = test_mempool_create_in(3, &allocator);
	TEST_ASSERT_NOT_NULL(pool, "RX pool creation failed");
	TEST_ASSERT_EQUAL(pool->header_size, layout.header_size, "RX header");
	TEST_ASSERT_EQUAL(pool->elt_size, layout.elt_size, "RX element");
	TEST_ASSERT_EQUAL(
		pool->trailer_size, layout.trailer_size, "RX trailer"
	);
	struct rte_mbuf *mbufs[3];
	TEST_ASSERT_SUCCESS(rte_pktmbuf_alloc_bulk(pool, mbufs, 3), "RX bulk");
	for (size_t idx = 0; idx < 3; ++idx) {
		struct rte_mbuf *mbuf = mbufs[idx];
		TEST_ASSERT_EQUAL(
			(uintptr_t)mbuf,
			(uintptr_t)arena + layout.header_size + idx * stride,
			"RX object placement"
		);
		TEST_ASSERT_EQUAL(
			mbuf->buf_len,
			layout.elt_size - sizeof(*mbuf),
			"RX room"
		);
		TEST_ASSERT_EQUAL(
			rte_pktmbuf_tailroom(mbuf),
			layout.elt_size - sizeof(*mbuf) - RTE_PKTMBUF_HEADROOM,
			"RX payload"
		);
		*rte_pktmbuf_mtod(mbuf, uint8_t *) = (uint8_t)(idx + 1);
#if defined(HAVE_ASAN)
		TEST_ASSERT(
			__asan_address_is_poisoned(
				(uint8_t *)mbuf + layout.elt_size
			),
			"live neighbor removed the RX tail guard"
		);
#endif
	}
	TEST_ASSERT(
		(uintptr_t)mbufs[0] % 4096 != (uintptr_t)mbufs[1] % 4096,
		"adjacent mbufs share a page offset"
	);

	block_allocator_put_arena(&allocator, (uint8_t *)arena + size, size);
	struct rte_mempool *other = test_mempool_create_in(1, &allocator);
	TEST_ASSERT_NOT_NULL(other, "second RX pool creation failed");
	struct rte_mbuf *foreign = rte_pktmbuf_alloc(other);
	TEST_ASSERT_NOT_NULL(foreign, "second RX pool allocation failed");
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&allocator), 0, "both blocks in use"
	);

	struct rte_mbuf *middle = mbufs[1];
	for (int poison = 1; poison >= 0; --poison) {
		TEST_ASSERT_NOT_NULL(
			rte_pktmbuf_append(middle, 8), "append before reuse"
		);
		middle->port = 17;
		rte_pktmbuf_free(middle);
#if defined(HAVE_ASAN)
		TEST_ASSERT(
			__asan_address_is_poisoned(middle),
			"returned slot accessible"
		);
		asan_unpoison_memory_region(arena, size);
		test_rx_sync_shadow(pool);
		TEST_ASSERT(
			__asan_address_is_poisoned(middle),
			"shadow lost after sync"
		);
#endif
		test_mempool_poison(pool, poison);
		struct rte_mbuf *again = rte_pktmbuf_alloc(pool);
		TEST_ASSERT(again == middle, "middle slot not reused");
		TEST_ASSERT(
			again->pool == pool &&
				rte_mempool_from_obj(again) == pool,
			"reused slot lost its owner"
		);
		TEST_ASSERT_EQUAL(
			rte_mempool_virt2iova(again),
			(uintptr_t)again,
			"object IOVA"
		);
		TEST_ASSERT_EQUAL(
			again->port, RTE_MBUF_PORT_INVALID, "stale port"
		);
		TEST_ASSERT_EQUAL(again->data_len, 0, "stale length");
		TEST_ASSERT_EQUAL(
			rte_mbuf_refcnt_read(again), 1, "stale refcount"
		);
		TEST_ASSERT_EQUAL(
			*rte_pktmbuf_mtod(again, uint8_t *),
			poison ? 0xA5 : 0,
			"wrong fill on reuse"
		);
		TEST_ASSERT_EQUAL(
			*rte_pktmbuf_mtod(mbufs[0], uint8_t *),
			1,
			"left neighbor"
		);
		TEST_ASSERT_EQUAL(
			*rte_pktmbuf_mtod(mbufs[2], uint8_t *),
			3,
			"right neighbor"
		);
	}
	rte_pktmbuf_free(mbufs[2]);
	rte_pktmbuf_free(mbufs[0]);
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&allocator), 0, "live slot released"
	);
	rte_pktmbuf_free(middle);
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&allocator),
		size,
		"empty block retained"
	);
	test_mempool_free(pool);
	TEST_ASSERT_EQUAL(
		test_mempool_outstanding(other), 1, "foreign count changed"
	);
	TEST_ASSERT(
		rte_mempool_from_obj(foreign) == other, "foreign owner changed"
	);
	test_mempool_free(other);
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&allocator), 2 * size, "teardown leak"
	);
	block_allocator_fini(&allocator);
	free(arena);
	return TEST_SUCCESS;
}

// Verifies that a failed bulk rolls back both slots taken beside a live
// packet and a whole newly acquired block, leaving room for a retry.
static int
run_rx_bulk_rollback_test(void) {
	struct block_allocator allocator;
	block_allocator_init(&allocator);
	size_t stride = rte_mempool_calc_obj_size(
		MBUF_MAX_SIZE, MEMPOOL_F_SP_PUT | MEMPOOL_F_SC_GET, NULL
	);
	size_t size = block_allocator_pool_size(
		&allocator, block_allocator_pool_index(&allocator, 3 * stride)
	);
	unsigned slots = size / stride;
	void *arena = aligned_alloc(size, 2 * size);
	TEST_ASSERT_NOT_NULL(arena, "RX arena allocation failed");
	block_allocator_put_arena(&allocator, arena, size);
	struct rte_mempool *pool =
		test_mempool_create_in(2 * slots + 1, &allocator);
	TEST_ASSERT_NOT_NULL(pool, "RX pool creation failed");
	struct rte_mbuf *held = rte_pktmbuf_alloc(pool);
	TEST_ASSERT_NOT_NULL(held, "initial RX allocation");
	*rte_pktmbuf_mtod(held, uint8_t *) = 42;
	block_allocator_put_arena(&allocator, (uint8_t *)arena + size, size);
	void *objects[2 * slots];
	int status = rte_mempool_get_bulk(pool, objects, 2 * slots);
	TEST_ASSERT_EQUAL(status, -ENOENT, "physical exhaustion");
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&allocator),
		size,
		"bulk stranded a block"
	);
	TEST_ASSERT_EQUAL(
		test_mempool_outstanding(pool), 1, "bulk changed outstanding"
	);
	TEST_ASSERT_EQUAL(
		rte_mempool_avail_count(pool), 2 * slots, "bulk changed budget"
	);
	TEST_ASSERT_SUCCESS(
		rte_mempool_get_bulk(pool, objects, 2 * slots - 1), "bulk retry"
	);
	TEST_ASSERT_EQUAL(
		*rte_pktmbuf_mtod(held, uint8_t *), 42, "bulk reused live slot"
	);
	rte_mempool_put_bulk(pool, objects, 2 * slots - 1);
	rte_pktmbuf_free(held);
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&allocator), 2 * size, "retry leaked"
	);
	test_mempool_free(pool);
	block_allocator_fini(&allocator);
	free(arena);
	return TEST_SUCCESS;
}

// Verifies that a changing worker budget counts live objects, not blocks.
static int
run_rx_budget_test(struct dataplane_ut *ut) {
	struct rte_mbuf *held = dataplane_ut_alloc_mbuf(ut);
	TEST_ASSERT_NOT_NULL(held, "initial worker allocation");
	struct rte_mempool *pool = held->pool;
	TEST_ASSERT_SUCCESS(
		dataplane_ut_set_allocation_budget(ut, 1), "set budget"
	);
	TEST_ASSERT_EQUAL(pool->size, 2, "capacity must include live packet");
	void *objects[2];
	int status = rte_mempool_get_bulk(pool, objects, 2);
	TEST_ASSERT_EQUAL(status, -ENOENT, "logical exhaustion");
	TEST_ASSERT_EQUAL(rte_mempool_avail_count(pool), 1, "bulk took a slot");
	struct rte_mbuf *second = dataplane_ut_alloc_mbuf(ut);
	TEST_ASSERT_NOT_NULL(second, "remaining allocation");
	TEST_ASSERT_SUCCESS(
		dataplane_ut_set_allocation_budget(ut, 0), "close budget"
	);
	TEST_ASSERT_NULL(
		dataplane_ut_alloc_mbuf(ut), "closed budget accepted a packet"
	);
	rte_pktmbuf_free(held);
	TEST_ASSERT_EQUAL(
		rte_mempool_avail_count(pool), 1, "return did not reopen slot"
	);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_set_allocation_budget(ut, -1), "reset budget"
	);
	TEST_ASSERT_EQUAL(
		pool->size, TEST_MEMPOOL_DEFAULT_SIZE, "reset capacity"
	);
	TEST_ASSERT_EQUAL(
		rte_mempool_avail_count(pool),
		TEST_MEMPOOL_DEFAULT_SIZE - 1,
		"reset lost outstanding packet"
	);
	rte_pktmbuf_free(second);
	return TEST_SUCCESS;
}

// Verifies that result cleanup returns packets to their owning DPDK pool.
static int
run_round_result_foreign_pool_test(struct dataplane_ut *ut) {
	struct rte_mempool *pool = test_mempool_create();
	struct rte_mbuf *mbuf = rte_pktmbuf_alloc(pool);
	TEST_ASSERT_NOT_NULL(mbuf, "foreign-pool mbuf allocation failed");

	struct packet *packet = mbuf_to_packet(mbuf);
	*packet = (struct packet){.mbuf = mbuf};

	struct dataplane_ut_round_result result;
	packet_list_init(&result.output);
	packet_list_init(&result.drop);
	packet_list_add(&result.output, packet);
	dataplane_ut_round_result_free(ut, &result);

	size_t outstanding = test_mempool_outstanding(pool);
	test_mempool_free(pool);
	TEST_ASSERT_EQUAL(
		(long)outstanding,
		0L,
		"result cleanup must return a packet to its owning pool"
	);
	return TEST_SUCCESS;
}

// Verifies that the harness lays its storage out in memory its caller owns
// and leaves that memory, laid out, to the caller when it is freed.
static int
run_caller_storage_test(void) {
	const size_t cp_memory = 1u << 25;
	const size_t dp_memory = 1u << 20;
	void *storage = aligned_alloc(64, cp_memory + dp_memory);
	TEST_ASSERT_NOT_NULL(storage, "storage allocation failed");
	memset(storage, 0, cp_memory + dp_memory);

	struct dataplane_ut_config cfg = {
		.cp_memory = cp_memory,
		.dp_memory = dp_memory,
		.worker_count = 1,
		.storage = storage,
	};
	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	TEST_ASSERT_NOT_NULL(ut, "dataplane_ut_new returned NULL");

	// The instance starts with its dataplane zone.
	const struct dp_config *dp_config = storage;
	TEST_ASSERT_EQUAL(
		(long)dp_config->storage_size,
		(long)(cp_memory + dp_memory),
		"the harness must lay its storage out in the caller's memory"
	);
	dataplane_ut_free(ut);
	TEST_ASSERT_EQUAL(
		(long)dp_config->storage_size,
		(long)(cp_memory + dp_memory),
		"freeing the harness must leave the caller's memory as it is"
	);

	// The caller's free is the only one, which AddressSanitizer checks.
	free(storage);
	return TEST_SUCCESS;
}

// Verifies that a chain in the middle prevents parsing and dispatch of
// the whole list without advancing the worker.
static int
run_rx_admission_test(
	struct dataplane_ut *ut, struct dp_worker **workers, bool timed
) {
	struct dp_worker *first = ADDR_OF(&workers[0]);
	const uint64_t *iterations = first->iterations;
	uint64_t before = *iterations;
	struct packet_list input;
	packet_list_init(&input);
	uint8_t verdicts[] = {1, 1, 1};
	struct packet *packets[sizeof(verdicts)];
	for (size_t idx = 0; idx < sizeof(verdicts); ++idx) {
		struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(mbuf, "RX allocation");
		char *frame = rte_pktmbuf_append(mbuf, 14);
		TEST_ASSERT_NOT_NULL(frame, "Ethernet header");
		memset(frame, 0, 14);
		if (idx == 1) {
			struct rte_mbuf *tail = dataplane_ut_alloc_mbuf(ut);
			TEST_ASSERT_NOT_NULL(tail, "tail allocation");
			TEST_ASSERT_NOT_NULL(
				rte_pktmbuf_append(tail, 1), "tail byte"
			);
			TEST_ASSERT_SUCCESS(
				rte_pktmbuf_chain(mbuf, tail), "RX chain"
			);
		}
		struct packet *packet = mbuf_to_packet(mbuf);
		*packet = (struct packet){.mbuf = mbuf};
		packets[idx] = packet;
	}
	if (timed) {
		struct dp_worker *second = ADDR_OF(&workers[1]);
		uint64_t second_before = *second->iterations;
		const uint64_t script[] = {1, 42};
		struct dataplane_ut_lane lanes[2] = {
			{.script = script, .gate = 1},
			{.script = script, .gate = 1},
		};
		for (size_t idx = 0; idx < 2; ++idx) {
			packet_list_init(&lanes[idx].input);
			packet_list_add(&lanes[idx].input, packets[idx]);
		}
		int rc = dataplane_ut_run_pair(ut, 0, lanes, NULL);
		TEST_ASSERT_EQUAL(rc, -EINVAL, "paired RX accepted a chain");
		TEST_ASSERT_EQUAL(*iterations, before, "worker zero advanced");
		TEST_ASSERT_EQUAL(
			*second->iterations,
			second_before,
			"worker one advanced"
		);
		for (size_t idx = 0; idx < 2; ++idx) {
			TEST_ASSERT(
				lanes[idx].input.first == packets[idx],
				"paired refusal consumed input"
			);
		}
	}
	for (size_t idx = 0; idx < sizeof(verdicts); ++idx) {
		packet_list_add(&input, packets[idx]);
	}
	size_t accepted = dataplane_ut_parse(&input, NULL);
	TEST_ASSERT_EQUAL(accepted, 0, "accepted a chain without verdicts");
	TEST_ASSERT_EQUAL(packets[0]->data_len, 0, "parsed before refusal");
	accepted = dataplane_ut_parse(&input, verdicts);
	TEST_ASSERT_EQUAL(accepted, 0, "accepted a chained batch");
	const uint16_t devices[] = {0, 0, 0};
	TEST_ASSERT_SUCCESS(
		dataplane_ut_run_rounds(ut, 0, devices, &input, 0, 0),
		"zero rounds must ignore the input"
	);
	int rc = dataplane_ut_run_rounds(ut, 0, devices, &input, 1, 0);
	TEST_ASSERT_EQUAL(rc, -EINVAL, "registered a chained batch");
	struct packet *packet = input.first;
	for (size_t idx = 0; idx < sizeof(verdicts); ++idx) {
		TEST_ASSERT(packet == packets[idx], "changed input order");
		TEST_ASSERT_EQUAL(verdicts[idx], 0, "stale verdict");
		TEST_ASSERT_EQUAL(packet->data_len, 0, "parsed refused input");
		packet = packet->next;
	}
	TEST_ASSERT_NULL(packet, "unexpected packet after the batch");
	struct dataplane_ut_round_result result;
	if (timed) {
		const uint64_t script[] = {0};
		uint64_t reads = UINT64_MAX;
		rc = dataplane_ut_run_timed(
			ut, 0, devices, &input, &result, script, &reads
		);
		TEST_ASSERT_EQUAL(reads, 0, "refusal read the clock");
		struct timespec instant;
		TEST_ASSERT_SUCCESS(
			clock_gettime(CLOCK_BOOTTIME, &instant),
			"refusal left the empty clock script active"
		);
	} else {
		rc = dataplane_ut_run(ut, 0, devices, &input, &result);
	}
	TEST_ASSERT_EQUAL(rc, -EINVAL, "dispatched a chained batch");
	TEST_ASSERT_NULL(input.first, "did not drain input");
	TEST_ASSERT_NULL(result.output.first, "output on refusal");
	TEST_ASSERT_NULL(result.drop.first, "drop on refusal");
	TEST_ASSERT_EQUAL(*iterations, before, "refusal advanced the worker");
	TEST_ASSERT_EQUAL(dataplane_ut_mempool_outstanding(ut), 0, "RX leak");
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	TEST_ASSERT_SUCCESS(run_rx_reuse_test(), "RX reuse test failed");
	TEST_ASSERT_SUCCESS(
		run_rx_bulk_rollback_test(), "RX rollback test failed"
	);
	TEST_ASSERT_SUCCESS(
		run_caller_storage_test(), "caller storage test failed"
	);

	const char *port_names[] = {"01:00.0"};
	const char *devs_to_load[] = {"plain"};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = NULL,
		.module_count = 0,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
	};

	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	TEST_ASSERT_NOT_NULL(ut, "dataplane_ut_new returned NULL");
	TEST_ASSERT_SUCCESS(run_rx_budget_test(ut), "RX budget test failed");
	TEST_ASSERT_SUCCESS(
		run_round_result_foreign_pool_test(ut),
		"foreign-pool result cleanup test failed"
	);

	struct yanet_shm *shm = dataplane_ut_shm(ut);
	TEST_ASSERT_NOT_NULL(shm, "dataplane_ut_shm returned NULL");

	dataplane_ut_free(ut);

	{
		struct dataplane_ut_config pair_cfg = cfg;
		pair_cfg.worker_count = 2;
		struct dataplane_ut *ut = dataplane_ut_new(&pair_cfg);
		TEST_ASSERT_NOT_NULL(ut, "dataplane_ut_new returned NULL");
		shm = dataplane_ut_shm(ut);
		TEST_ASSERT_NOT_NULL(shm, "dataplane_ut_shm returned NULL");

		// Time setter / getter round-trip.
		dataplane_ut_set_time_ns(ut, 12345ULL);
		TEST_ASSERT_EQUAL(
			(long)dataplane_ut_get_time_ns(ut),
			(long)12345ULL,
			"get_time_ns must echo set_time_ns"
		);

		struct dp_config *dp_config = yanet_shm_dp_config(shm, 0);
		TEST_ASSERT_EQUAL(
			dp_config->packet_recirc_limit,
			PACKET_RECIRC_LIMIT_DEFAULT,
			"test storage must use the default recirculation limit"
		);
		struct dp_worker **workers = ADDR_OF(&dp_config->workers);
		struct dp_worker *dp_worker = ADDR_OF(workers);
		struct cp_config *cp_config = ADDR_OF(&dp_config->cp_config);
		struct cp_config_gen *cp_config_gen =
			cp_config_current_gen(cp_config);
		uint64_t iterations = *dp_worker->iterations;

		TEST_ASSERT_SUCCESS(
			run_rx_admission_test(ut, workers, false),
			"RX admission failed"
		);
		TEST_ASSERT_SUCCESS(
			run_rx_admission_test(ut, workers, true),
			"timed RX admission failed"
		);

		// The harness round uses shared preparation for mock time,
		// generation publication and iteration count.
		struct packet_list empty;
		packet_list_init(&empty);
		struct dataplane_ut_round_result result;
		uint16_t no_devices[1] = {0};
		TEST_ASSERT_SUCCESS(
			dataplane_ut_run(ut, 0, no_devices, &empty, &result),
			"worker round failed"
		);
		TEST_ASSERT_EQUAL(
			(long)dp_worker->current_time,
			(long)12345ULL,
			"mock time must reach the worker round"
		);
		TEST_ASSERT_EQUAL(
			(long)*dp_worker->iterations,
			(long)(iterations + 1),
			"one valid harness round must increment iterations once"
		);
		uint64_t published_gen =
			__atomic_load_n(&dp_worker->gen, __ATOMIC_ACQUIRE);
		TEST_ASSERT_EQUAL(
			(long)published_gen,
			(long)cp_config_gen->gen,
			"harness round must publish its generation"
		);
		for (int reset = 0; reset <= DATAPLANE_UT_RESET_PAYLOAD;
		     ++reset) {
			struct dataplane_ut_batch *batch =
				dataplane_ut_batch_new(0, reset);
			TEST_ASSERT_NOT_NULL(batch, "empty benchmark batch");
			uint64_t before = *dp_worker->iterations;
			TEST_ASSERT_SUCCESS(
				dataplane_ut_batch_run(ut, batch, 0, NULL, 3),
				"run empty prepared batch"
			);
			dataplane_ut_batch_free(batch);
			TEST_ASSERT_EQUAL(
				(long)*dp_worker->iterations,
				(long)(before + 3),
				"each empty benchmark round must run the worker"
			);
		}

		// Mbuf factory yields a usable mbuf.
		struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(
			mbuf, "dataplane_ut_alloc_mbuf returned NULL"
		);
		rte_pktmbuf_free(mbuf);

		// Empty-input round must complete cleanly and yield empty
		// output and drop lists.
		TEST_ASSERT_SUCCESS(
			dataplane_ut_run(ut, 0, no_devices, &empty, &result),
			"empty round failed"
		);
		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&result.output),
			0L,
			"empty input must yield empty output"
		);
		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&result.drop),
			0L,
			"empty input must yield empty drop"
		);

		dataplane_ut_free(ut);
	}

	// NULL-safe free must not crash.
	dataplane_ut_free(NULL);

	// Input validation: NULL cfg must return NULL, not crash.
	struct dataplane_ut *bad = dataplane_ut_new(NULL);
	TEST_ASSERT_NULL(bad, "dataplane_ut_new(NULL) should return NULL");

	// Optional recirculation limits accept the production range and reject
	// invalid values before a harness is published.
	{
		struct dataplane_ut_config custom_cfg = cfg;
		custom_cfg.packet_recirc_limit = 37;
		struct dataplane_ut *custom = dataplane_ut_new(&custom_cfg);
		TEST_ASSERT_NOT_NULL(
			custom, "custom recirculation limit rejected"
		);
		struct dp_config *custom_dp_config =
			yanet_shm_dp_config(dataplane_ut_shm(custom), 0);
		TEST_ASSERT_EQUAL(
			custom_dp_config->packet_recirc_limit,
			37,
			"custom recirculation limit must reach runtime config"
		);
		dataplane_ut_free(custom);

		custom_cfg.packet_recirc_limit = 3;
		TEST_ASSERT_NULL(
			dataplane_ut_new(&custom_cfg),
			"recirculation limit below the accepted range must fail"
		);
		custom_cfg.packet_recirc_limit = 257;
		TEST_ASSERT_NULL(
			dataplane_ut_new(&custom_cfg),
			"recirculation limit above the accepted range must fail"
		);
	}

	// Input validation: a worker bound to a device_id outside the
	// configured topology must return NULL, not crash.
	{
		struct dataplane_ut_worker_spec out_of_range_workers[] = {
			{.device_id = 1, .queue_id = 0},
		};
		struct dataplane_ut_config bad_cfg = cfg;
		bad_cfg.workers = out_of_range_workers;

		struct dataplane_ut *bad_worker = dataplane_ut_new(&bad_cfg);
		TEST_ASSERT_NULL(
			bad_worker,
			"dataplane_ut_new with an out-of-range worker "
			"device_id should return NULL"
		);
	}

	// dataplane_ut_run with an out-of-range worker_idx must still leave
	// input drained and result well-formed, so a caller can inspect and
	// free result->output/result->drop exactly as on any other path.
	{
		struct dataplane_ut *ut = dataplane_ut_new(&cfg);
		TEST_ASSERT_NOT_NULL(ut, "dataplane_ut_new returned NULL");
		struct dp_config *dp_config =
			yanet_shm_dp_config(dataplane_ut_shm(ut), 0);
		struct dp_worker **workers = ADDR_OF(&dp_config->workers);
		struct dp_worker *dp_worker = ADDR_OF(workers);
		uint64_t iterations = *dp_worker->iterations;

		struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(
			mbuf, "dataplane_ut_alloc_mbuf returned NULL"
		);

		struct packet *packet = mbuf_to_packet(mbuf);
		memset(packet, 0, sizeof(*packet));
		packet->mbuf = mbuf;

		struct packet_list input;
		packet_list_init(&input);
		packet_list_add(&input, packet);

		uint16_t no_devices[2] = {0};
		struct dataplane_ut_round_result result;
		int rc = dataplane_ut_run(
			ut, cfg.worker_count + 1, no_devices, &input, &result
		);
		TEST_ASSERT_SUCCESS(rc, "out-of-range worker must still drop");

		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&input),
			0L,
			"an out-of-range worker_idx must still drain input"
		);
		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&result.output),
			0L,
			"an out-of-range worker_idx must yield empty output"
		);
		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&result.drop),
			1L,
			"an out-of-range worker_idx must drop the input packet"
		);
		TEST_ASSERT_EQUAL(
			(long)*dp_worker->iterations,
			(long)iterations,
			"an out-of-range worker_idx must not prepare a round"
		);

		struct packet *dropped;
		while ((dropped = packet_list_pop(&result.drop)) != NULL) {
			rte_pktmbuf_free(packet_to_mbuf(dropped));
		}

		// Recycled rounds borrow the list and restore its links and
		// routing state after every run.
		struct rte_mbuf *round_mbuf = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(
			round_mbuf, "dataplane_ut_alloc_mbuf returned NULL"
		);
		struct packet *round_packet = mbuf_to_packet(round_mbuf);
		memset(round_packet, 0, sizeof(*round_packet));
		round_packet->mbuf = round_mbuf;
		round_packet->recirc_remaining = 61;
		round_packet->recirc_initialized = 1;
		struct rte_mbuf *tail_mbuf = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(
			tail_mbuf, "dataplane_ut_alloc_mbuf returned NULL"
		);
		struct packet *tail = mbuf_to_packet(tail_mbuf);
		*tail = (struct packet){.mbuf = tail_mbuf};

		struct packet_list rounds_input;
		packet_list_init(&rounds_input);
		packet_list_add(&rounds_input, round_packet);
		packet_list_add(&rounds_input, tail);
		TEST_ASSERT_SUCCESS(
			dataplane_ut_run_rounds(
				ut, 0, no_devices, &rounds_input, 5, 0
			),
			"run_rounds failed"
		);
		TEST_ASSERT(
			rounds_input.first == round_packet &&
				round_packet->next == tail &&
				tail->next == NULL &&
				rounds_input.last == &tail->next,
			"run_rounds must restore the original list"
		);
		TEST_ASSERT_EQUAL(
			(long)rounds_input.first->recirc_remaining,
			61L,
			"run_rounds must restore recirculation remaining budget"
		);
		TEST_ASSERT_EQUAL(
			(long)rounds_input.first->recirc_initialized,
			1L,
			"run_rounds must restore recirculation initialization "
			"state"
		);
		rte_pktmbuf_free(round_mbuf);
		rte_pktmbuf_free(tail_mbuf);

		dataplane_ut_free(ut);
	}

	return 0;
}
