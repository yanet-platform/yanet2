#include "api/agent.h"
#include "common/asan.h"
#include "common/memory_address.h"
#include "common/test_assert.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane_ut/mempool.h"
#include "lib/utils/packet.h"

#include <errno.h>
#include <string.h>

#include <rte_mbuf.h>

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

static const uint8_t frame[] = {
	0x02, 0, 0,   0,  0,   0x01, 0x02, 0,	 0,  0,	 0, 0x02, 0x08, 0x00,
	0x45, 0, 0,   28, 0,   0,    0,	   0,	 64, 17, 0, 0,	  192,	0,
	2,    1, 198, 51, 100, 1,    0x30, 0x39, 0,  53, 0, 8,	  0,	0,
};

// A refused append leaves the slot available; a full batch takes no more.
static int
run_batch_registration_test(struct dataplane_ut *ut) {
	struct mapped_packet_slot slot = mapped_packet_slot(sizeof(frame));
	TEST_ASSERT(slot.size != 0, "no room for seed");
	_Alignas(struct rte_mbuf) uint8_t bytes[2 * slot.size];
	uint8_t *seed = bytes + slot.frame_offset;
	memcpy(seed, frame, sizeof(frame));
	struct packet *packet = init_mapped_packet(seed, sizeof(frame));
	TEST_ASSERT_NOT_NULL(packet, "seed did not parse");
	uint8_t *next_seed = seed + slot.size;
	memcpy(next_seed, frame, sizeof(frame));
	struct packet *tail = init_mapped_packet(next_seed, sizeof(frame));
	TEST_ASSERT_NOT_NULL(tail, "tail did not parse");
#ifdef HAVE_ASAN
	uint8_t *mbuf = (void *)packet_to_mbuf(packet);
	TEST_ASSERT(
		__asan_address_is_poisoned(mbuf - 1), "unguarded descriptor"
	);
	TEST_ASSERT(!__asan_address_is_poisoned(mbuf), "poisoned descriptor");
	uint8_t *end = (uint8_t *)packet + slot.room;
	TEST_ASSERT(!__asan_address_is_poisoned(end - 1), "poisoned tailroom");
	TEST_ASSERT(__asan_address_is_poisoned(end), "unguarded data room");
#endif
	for (int reset = 0; reset <= DATAPLANE_UT_RESET_PAYLOAD; ++reset) {
		struct dataplane_ut_batch *batch =
			dataplane_ut_batch_new(1, reset);
		TEST_ASSERT_NOT_NULL(batch, "batch allocation");
		TEST_ASSERT_EQUAL(
			dataplane_ut_batch_add(batch, NULL),
			-EINVAL,
			"missing packet"
		);
		TEST_ASSERT_EQUAL(
			dataplane_ut_batch_run(ut, batch, 0, NULL, 1),
			-EINVAL,
			"unfinished batch"
		);
		packet->next = tail;
		TEST_ASSERT_SUCCESS(
			dataplane_ut_batch_add(batch, packet),
			"first registration after refusal"
		);
		TEST_ASSERT(
			packet->next == NULL, "dispatched an unregistered tail"
		);
		uint16_t device = 0;
		TEST_ASSERT_SUCCESS(
			dataplane_ut_batch_run(ut, batch, 0, &device, 1),
			"run registered packet"
		);
		TEST_ASSERT(
			packet->next == NULL, "restored an unregistered tail"
		);
		TEST_ASSERT_EQUAL(
			dataplane_ut_batch_add(batch, packet),
			-EINVAL,
			"batch capacity exceeded"
		);
		dataplane_ut_batch_free(batch);
	}
	struct packet_list list;
	packet_list_init(&list);
	packet_list_add(&list, packet);
	packet_list_add(&list, tail);
	struct dataplane_ut_batch *batch =
		dataplane_ut_batch_new(1, DATAPLANE_UT_RESET_PAYLOAD);
	TEST_ASSERT_NOT_NULL(batch, "batch allocation");
	TEST_ASSERT_EQUAL(
		dataplane_ut_batch_add_list(batch, &list),
		-EINVAL,
		"over-capacity list"
	);
	TEST_ASSERT_EQUAL(
		dataplane_ut_batch_run(ut, batch, 0, NULL, 0),
		-EINVAL,
		"partial list is not runnable"
	);
	dataplane_ut_batch_free(batch);
	TEST_ASSERT(
		list.first == packet && packet->next == tail &&
			tail->next == NULL,
		"caller lost its list"
	);
	asan_unpoison_memory_region(bytes, sizeof(bytes));
	return TEST_SUCCESS;
}

// Verifies the frame length boundary after native room alignment.
static int
run_mapped_room_limit_test(void) {
	uint16_t limit =
		RTE_ALIGN_FLOOR(UINT16_MAX, _Alignof(struct rte_mbuf)) -
		RTE_PKTMBUF_HEADROOM;
	struct mapped_packet_slot slot = mapped_packet_slot(limit);
	TEST_ASSERT(slot.size != 0, "last aligned room refused");
	TEST_ASSERT(mapped_packet_slot(limit + 1).size == 0, "oversize room");
	_Alignas(struct rte_mbuf) uint8_t bytes[slot.size];
	uint8_t *seed = bytes + slot.frame_offset;
	memcpy(seed, frame, sizeof(frame));
	TEST_ASSERT_NOT_NULL(
		init_mapped_packet(seed, limit), "last frame refused"
	);
	TEST_ASSERT(
		init_mapped_packet(seed, limit + 1) == NULL, "oversize frame"
	);
	asan_unpoison_memory_region(bytes, slot.size);
	return TEST_SUCCESS;
}

// Verifies that a frame becomes a parsed packet in an mbuf of the harness
// pool whose bytes copy back whole, and that a frame the harness cannot
// take is refused without holding an mbuf.
static int
run_frame_packet_test(struct dataplane_ut *ut) {
	size_t outstanding = dataplane_ut_mempool_outstanding(ut);

	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		dataplane_ut_frame_packet(ut, frame, sizeof(frame), &packet),
		"a UDP frame must become a packet"
	);
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_packet_copy(packet, NULL, 0),
		(long)sizeof(frame),
		"the copy must report the frame's length"
	);
	uint8_t copied[sizeof(frame)];
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_packet_copy(packet, copied, sizeof(copied)),
		(long)sizeof(frame),
		"the copy must take the whole frame"
	);
	TEST_ASSERT_EQUAL(
		memcmp(copied, frame, sizeof(frame)),
		0,
		"the copy must hold the frame's bytes"
	);
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_mempool_outstanding(ut),
		(long)(outstanding + 1),
		"the packet must hold an mbuf of the harness pool"
	);
	rte_pktmbuf_free(packet_to_mbuf(packet));

	TEST_ASSERT_EQUAL(
		dataplane_ut_frame_packet(ut, frame, 3, &packet),
		-EINVAL,
		"a frame that does not parse must be refused"
	);
	static uint8_t oversized[1 << 16];
	TEST_ASSERT_EQUAL(
		dataplane_ut_frame_packet(
			ut, oversized, sizeof(oversized), &packet
		),
		-EMSGSIZE,
		"a frame larger than an mbuf must be refused"
	);
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_mempool_outstanding(ut),
		(long)outstanding,
		"a refused frame must hold no mbuf"
	);
	return TEST_SUCCESS;
}

// A headroom limit moves only the selected frames and preserves their bytes.
static int
run_limit_headroom_test(struct dataplane_ut *ut) {
	struct dataplane_ut_round_result result;
	packet_list_init(&result.output);
	packet_list_init(&result.drop);
	struct packet *packets[3];
	for (size_t idx = 0; idx < 3; ++idx) {
		TEST_ASSERT_SUCCESS(
			dataplane_ut_frame_packet(
				ut, frame, sizeof(frame), &packets[idx]
			),
			"build frame"
		);
		packet_list_add(&result.output, packets[idx]);
	}
	uint16_t original = dataplane_ut_headroom(packets[2]);
	uint16_t limits[] = {0, 40, UINT16_MAX};
	TEST_ASSERT_EQUAL(
		dataplane_ut_limit_headroom(&result.output, limits, 3),
		-EINVAL,
		"unavailable headroom"
	);
	TEST_ASSERT_EQUAL(
		dataplane_ut_headroom(packets[0]), original, "partial change"
	);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_limit_headroom(&result.output, limits, 2),
		"limit two of three frames"
	);
	limits[2] = original;
	for (size_t idx = 0; idx < 3; ++idx) {
		uint8_t copied[sizeof(frame)];
		TEST_ASSERT_EQUAL(
			dataplane_ut_headroom(packets[idx]),
			limits[idx],
			"headroom"
		);
		TEST_ASSERT_EQUAL(
			dataplane_ut_packet_copy(
				packets[idx], copied, sizeof(copied)
			),
			sizeof(frame),
			"length"
		);
		TEST_ASSERT_EQUAL(
			memcmp(copied, frame, sizeof(frame)), 0, "frame bytes"
		);
	}
	dataplane_ut_round_result_free(ut, &result);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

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
	TEST_ASSERT_SUCCESS(
		run_round_result_foreign_pool_test(ut),
		"foreign-pool result cleanup test failed"
	);
	TEST_ASSERT_SUCCESS(
		run_frame_packet_test(ut), "frame packet test failed"
	);
	TEST_ASSERT_SUCCESS(run_limit_headroom_test(ut), "headroom limits");
	TEST_ASSERT_SUCCESS(
		run_batch_registration_test(ut), "batch registration failed"
	);
	TEST_ASSERT_SUCCESS(run_mapped_room_limit_test(), "mapped room limit");

	struct yanet_shm *shm = dataplane_ut_shm(ut);
	TEST_ASSERT_NOT_NULL(shm, "dataplane_ut_shm returned NULL");

	dataplane_ut_free(ut);

	{
		struct dataplane_ut *ut = dataplane_ut_new(&cfg);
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

		// The harness round uses shared preparation for mock time,
		// generation publication and iteration count.
		struct packet_list empty;
		packet_list_init(&empty);
		struct dataplane_ut_round_result result;
		uint16_t no_devices[1] = {0};
		dataplane_ut_run(ut, 0, no_devices, &empty, &result);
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
		dataplane_ut_run(ut, 0, no_devices, &empty, &result);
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

		uint16_t no_devices[1] = {0};
		struct dataplane_ut_round_result result;
		dataplane_ut_run(
			ut, cfg.worker_count + 1, no_devices, &input, &result
		);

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

		// Recycled rounds must restore packet routing state after every
		// run.
		struct rte_mbuf *round_mbuf = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(
			round_mbuf, "dataplane_ut_alloc_mbuf returned NULL"
		);
		struct packet *round_packet = mbuf_to_packet(round_mbuf);
		memset(round_packet, 0, sizeof(*round_packet));
		round_packet->mbuf = round_mbuf;
		round_packet->recirc_remaining = 61;
		round_packet->recirc_initialized = 1;

		struct packet_list rounds_input;
		packet_list_init(&rounds_input);
		packet_list_add(&rounds_input, round_packet);
		TEST_ASSERT_SUCCESS(
			dataplane_ut_run_rounds(
				ut, 0, no_devices, &rounds_input, 5, 0
			),
			"run_rounds failed"
		);
		TEST_ASSERT_EQUAL(
			(long)packet_list_count(&rounds_input),
			1L,
			"run_rounds must restore the fixed packet set"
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
		round_packet = packet_list_pop(&rounds_input);
		rte_pktmbuf_free(packet_to_mbuf(round_packet));

		dataplane_ut_free(ut);
	}

	return 0;
}
