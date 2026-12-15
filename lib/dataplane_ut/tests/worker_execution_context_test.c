/*
 * Workers hold the execution context of the published generation.
 *
 * A generation switch assigns every worker the context of the newly
 * published generation before the install returns, and only a round moves
 * a worker's acknowledgement. An install after a round must not wait for
 * an acknowledgement no later round brings (#1881), and an install while a
 * round holds the round lock waits for the round to release it, so no
 * round still reads the context the install retires.
 */

#include "common/test_assert.h"

#include "lib/dataplane_ut/dataplane_ut.h"

#include "lib/logging/log.h"

#include <errno.h>
#include <pthread.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <time.h>

// Two workers are the fewest that tell the worker that ran a round from
// one that never ran.
#define WORKER_ECTX_TEST_WORKERS 2

// How long an install is given to complete on its own: one that waits for
// an acknowledgement never completes.
#define WORKER_ECTX_TEST_INSTALL_TIMEOUT_S 10

// How long an install held off by the round lock is watched before the
// release: one the lock did not hold off completes well within it.
#define WORKER_ECTX_TEST_WATCH_NS (50 * 1000 * 1000)

// An Ethernet frame of an IPv4 UDP datagram without payload, which the
// dataplane parses.
static const uint8_t worker_ectx_test_frame[] = {
	0x02, 0, 0,   0,  0,   0x01, 0x02, 0,	 0,  0,	 0, 0x02, 0x08, 0x00,
	0x45, 0, 0,   28, 0,   0,    0,	   0,	 64, 17, 0, 0,	  192,	0,
	2,    1, 198, 51, 100, 1,    0x30, 0x39, 0,  53, 0, 8,	  0,	0,
};

// Set when an install never completed: the harness it runs on must then
// outlive the test rather than be freed under it.
static bool worker_ectx_test_install_running;

// An install started on a thread of its own and what it returned.
struct worker_ectx_install {
	struct dataplane_ut *ut;
	const char *pipeline;
	int rc;
	bool done;
};

// Publishes one empty pipeline, as a control plane's update does.
static void *
worker_ectx_install(void *arg) {
	struct worker_ectx_install *install = arg;
	install->rc = dataplane_ut_install_empty_pipeline(
		install->ut, install->pipeline
	);
	__atomic_store_n(&install->done, true, __ATOMIC_SEQ_CST);
	return NULL;
}

// Checks that every worker holds the context of the published generation.
static int
worker_ectx_require_published(struct dataplane_ut *ut) {
	for (size_t idx = 0; idx < WORKER_ECTX_TEST_WORKERS; ++idx) {
		uintptr_t published = dataplane_ut_published_ectx(ut, idx);
		TEST_ASSERT(
			published != 0,
			"worker %zu has no published context",
			idx
		);
		TEST_ASSERT(
			dataplane_ut_worker_ectx(ut, idx) == published,
			"worker %zu does not hold the published context",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Runs a round of one frame on worker zero, which drops it: the topology
// wires no device.
static int
worker_ectx_round(struct dataplane_ut *ut) {
	struct packet *packet;
	TEST_ASSERT_SUCCESS(
		dataplane_ut_frame_packet(
			ut,
			worker_ectx_test_frame,
			sizeof(worker_ectx_test_frame),
			&packet
		),
		"the frame did not become a packet"
	);
	struct packet_list input;
	packet_list_init(&input);
	packet_list_add(&input, packet);
	const uint16_t devices[] = {0};
	struct dataplane_ut_round_result result;
	int rc = dataplane_ut_run(ut, 0, devices, &input, &result);
	size_t output = packet_list_count(&result.output);
	size_t dropped = packet_list_count(&result.drop);
	dataplane_ut_round_result_free(ut, &result);
	TEST_ASSERT_SUCCESS(rc, "worker round failed");
	TEST_ASSERT_EQUAL((long)output, 0L, "the round puts the frame out");
	TEST_ASSERT_EQUAL((long)dropped, 1L, "the round drops the frame");
	return TEST_SUCCESS;
}

// Verifies that a harness without installs publishes no generation, and
// its workers hold no context and acknowledge none.
static int
run_bootstrap_test(struct dataplane_ut *ut) {
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_published_gen(ut),
		0L,
		"a generation is published"
	);
	for (size_t idx = 0; idx < WORKER_ECTX_TEST_WORKERS; ++idx) {
		TEST_ASSERT(
			dataplane_ut_published_ectx(ut, idx) == 0,
			"worker %zu has a published context",
			idx
		);
		TEST_ASSERT(
			dataplane_ut_worker_ectx(ut, idx) == 0,
			"worker %zu holds a context",
			idx
		);
		TEST_ASSERT_EQUAL(
			(long)dataplane_ut_worker_gen(ut, idx),
			0L,
			"worker %zu acknowledges a generation",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Verifies that an install assigns every worker the context of the newly
// published generation on return, while no worker acknowledges it without
// a round.
static int
run_install_assigns_every_worker_test(struct dataplane_ut *ut) {
	TEST_ASSERT_SUCCESS(
		dataplane_ut_install_empty_pipeline(ut, "assigned"),
		"the install failed"
	);
	TEST_ASSERT(
		dataplane_ut_published_gen(ut) != 0,
		"no generation is published"
	);
	if (worker_ectx_require_published(ut) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	for (size_t idx = 0; idx < WORKER_ECTX_TEST_WORKERS; ++idx) {
		TEST_ASSERT_EQUAL(
			(long)dataplane_ut_worker_gen(ut, idx),
			0L,
			"worker %zu acknowledges without a round",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Verifies that every install, not only the first, assigns every worker
// the fresh context of the generation it publishes.
static int
run_reinstall_reassigns_every_worker_test(struct dataplane_ut *ut) {
	TEST_ASSERT_SUCCESS(
		dataplane_ut_install_empty_pipeline(ut, "first"),
		"the first install failed"
	);
	uint64_t first_gen = dataplane_ut_published_gen(ut);
	uintptr_t first[WORKER_ECTX_TEST_WORKERS];
	for (size_t idx = 0; idx < WORKER_ECTX_TEST_WORKERS; ++idx) {
		first[idx] = dataplane_ut_published_ectx(ut, idx);
	}

	TEST_ASSERT_SUCCESS(
		dataplane_ut_install_empty_pipeline(ut, "second"),
		"the second install failed"
	);
	TEST_ASSERT(
		dataplane_ut_published_gen(ut) > first_gen,
		"the second install publishes no newer generation"
	);
	for (size_t idx = 0; idx < WORKER_ECTX_TEST_WORKERS; ++idx) {
		TEST_ASSERT(
			dataplane_ut_published_ectx(ut, idx) != first[idx],
			"worker %zu's second generation reuses the first "
			"context",
			idx
		);
	}
	return worker_ectx_require_published(ut);
}

// Verifies that a round acknowledges the published generation on the
// worker that ran it alone.
static int
run_round_acknowledges_its_worker_test(struct dataplane_ut *ut) {
	TEST_ASSERT_SUCCESS(
		dataplane_ut_install_empty_pipeline(ut, "round"),
		"the install failed"
	);
	if (worker_ectx_round(ut) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_worker_gen(ut, 0),
		(long)dataplane_ut_published_gen(ut),
		"worker 0 does not acknowledge the generation of its round"
	);
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_worker_gen(ut, 1),
		0L,
		"worker 1 acknowledges without a round"
	);
	return TEST_SUCCESS;
}

// Verifies that an install after a round completes although the round left
// its worker acknowledging the generation it ran, and forges no
// acknowledgement (#1881).
static int
run_install_after_round_completes_test(struct dataplane_ut *ut) {
	TEST_ASSERT_SUCCESS(
		dataplane_ut_install_empty_pipeline(ut, "first"),
		"the first install failed"
	);
	if (worker_ectx_round(ut) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	uint64_t round_gen = dataplane_ut_published_gen(ut);

	// An install that never returns still writes its result here, so the
	// state outlives this frame.
	static struct worker_ectx_install install;
	install = (struct worker_ectx_install){.ut = ut, .pipeline = "second"};
	pthread_t thread;
	TEST_ASSERT_SUCCESS(
		pthread_create(&thread, NULL, worker_ectx_install, &install),
		"the install thread did not start"
	);
	struct timespec deadline;
	clock_gettime(CLOCK_REALTIME, &deadline);
	deadline.tv_sec += WORKER_ECTX_TEST_INSTALL_TIMEOUT_S;
	if (pthread_timedjoin_np(thread, NULL, &deadline) != 0) {
		worker_ectx_test_install_running = true;
		TEST_ASSERT(false, "the install after a round never returned");
	}
	TEST_ASSERT_SUCCESS(install.rc, "the install after a round failed");

	TEST_ASSERT(
		dataplane_ut_published_gen(ut) > round_gen,
		"the install publishes no newer generation"
	);
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_worker_gen(ut, 0),
		(long)round_gen,
		"worker 0's acknowledgement moved without a round"
	);
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_worker_gen(ut, 1),
		0L,
		"worker 1 acknowledges without a round"
	);
	return worker_ectx_require_published(ut);
}

// Verifies that an install while a round holds the round lock completes
// only after the release, and every worker then holds the new context.
static int
run_install_waits_for_round_test(struct dataplane_ut *ut) {
	TEST_ASSERT_SUCCESS(
		dataplane_ut_install_empty_pipeline(ut, "before"),
		"the first install failed"
	);

	// Held as a round holds it across every read of its context.
	dataplane_ut_round_lock_acquire(ut);
	struct worker_ectx_install install = {.ut = ut, .pipeline = "during"};
	pthread_t thread;
	if (pthread_create(&thread, NULL, worker_ectx_install, &install) != 0) {
		dataplane_ut_round_lock_release(ut);
		TEST_ASSERT(false, "the install thread did not start");
	}
	struct timespec watch = {.tv_nsec = WORKER_ECTX_TEST_WATCH_NS};
	nanosleep(&watch, NULL);
	bool early = __atomic_load_n(&install.done, __ATOMIC_SEQ_CST);
	dataplane_ut_round_lock_release(ut);
	TEST_ASSERT_SUCCESS(
		pthread_join(thread, NULL), "the install thread did not end"
	);

	TEST_ASSERT(!early, "the install completed while the lock was held");
	TEST_ASSERT_SUCCESS(
		install.rc, "the install held off by the lock failed"
	);
	return worker_ectx_require_published(ut);
}

int
main(void) {
	log_enable_name("warn");

	int (*const scenarios[])(struct dataplane_ut *) = {
		run_bootstrap_test,
		run_install_assigns_every_worker_test,
		run_reinstall_reassigns_every_worker_test,
		run_round_acknowledges_its_worker_test,
		run_install_after_round_completes_test,
		run_install_waits_for_round_test,
	};
	struct dataplane_ut_config config = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 22,
		.worker_count = WORKER_ECTX_TEST_WORKERS,
	};
	for (size_t idx = 0; idx < sizeof(scenarios) / sizeof(scenarios[0]);
	     ++idx) {
		struct dataplane_ut *ut = dataplane_ut_new(&config);
		if (ut == NULL) {
			fprintf(stderr, "dataplane_ut_new failed\n");
			return 1;
		}
		int res = scenarios[idx](ut);
		if (!worker_ectx_test_install_running) {
			dataplane_ut_free(ut);
		}
		if (res != TEST_SUCCESS) {
			return 1;
		}
	}
	return 0;
}
