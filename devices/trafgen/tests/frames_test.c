/*
 * Tests of the frame set the trafgen C API accepts.
 *
 * The dataplane copies each frame from its offset with no bounds check of its
 * own, so the setter refuses, as an invalid argument and before it takes any
 * memory, a frame set whose lengths run past the frames buffer, lengths that
 * come with no frames buffer and lengths that run past the range a 32-bit
 * frame offset addresses. A set that fits the buffer exactly is accepted.
 */

#include "api/agent.h"

#include "common/memory_block.h"
#include "common/test_assert.h"

#include "devices/trafgen/api/controlplane.h"

#include "lib/controlplane/agent/agent.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/mman.h>

#define FRAMES_TEST_MEMORY_LIMIT (4u * 1024u * 1024u)

// Builds a trafgen device of the name with no pipelines, or NULL when the
// build fails.
static struct cp_device *
new_generator(struct agent *agent, const char *name) {
	yanet_error *err = NULL;
	struct cp_device_trafgen_config *cfg =
		cp_device_trafgen_config_new(name, 0, 0, &err);
	if (cfg == NULL) {
		yanet_error_free(err);
		return NULL;
	}
	struct cp_device *device = cp_device_trafgen_new(agent, cfg, &err);
	cp_device_trafgen_config_free(cfg);
	yanet_error_free(err);
	return device;
}

// Sets the frames on a fresh generator and requires the refusal to be an
// invalid argument that takes no agent memory.
static int
require_refused(
	struct agent *agent,
	const char *name,
	const uint8_t *frames,
	uint64_t frames_size,
	const uint32_t *lengths,
	uint32_t frame_count
) {
	struct cp_device *device = new_generator(agent, name);
	TEST_ASSERT_NOT_NULL(device, "building generator %s failed", name);
	size_t before = block_allocator_free_size(&agent->block_allocator);

	yanet_error *err = NULL;
	TEST_ASSERT(
		cp_device_trafgen_set_frames(
			device, frames, frames_size, lengths, frame_count, &err
		) == -1,
		"the frame set of %s must be refused",
		name
	);
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err),
		YANET_ERROR_INVALID_ARGUMENT,
		"the refusal of %s must be an invalid argument",
		name
	);
	yanet_error_reset(&err);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&agent->block_allocator),
		(long)before,
		"a refused frame set of %s must take no memory",
		name
	);

	TEST_ASSERT_SUCCESS(
		cp_device_trafgen_free(device, &err),
		"freeing generator %s failed",
		name
	);
	return TEST_SUCCESS;
}

// Frame lengths that run past the frames buffer are refused.
static int
run_lengths_past_frames_buffer_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "trafgen-overrun", FRAMES_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	uint8_t frames[64];
	memset(frames, 0xaa, sizeof(frames));
	const uint32_t lengths[] = {60, 10};
	TEST_ASSERT_SUCCESS(
		require_refused(
			agent, "bad-overrun", frames, sizeof(frames), lengths, 2
		),
		"lengths past the buffer"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Frame lengths that come with no frames buffer are refused.
static int
run_lengths_without_frames_buffer_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "trafgen-no-frames", FRAMES_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	const uint32_t lengths[] = {1};
	TEST_ASSERT_SUCCESS(
		require_refused(agent, "bad-no-frames", NULL, 0, lengths, 1),
		"lengths without a buffer"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Frame lengths that run past the range a 32-bit frame offset addresses are
// refused, though they fit the frames buffer.
//
// The buffer is an untouched anonymous mapping: the refusal comes before
// anything reads it.
static int
run_lengths_past_offset_range_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "trafgen-offset-range", FRAMES_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	const uint64_t size = ((uint64_t)1 << 32) + 1;
	uint8_t *frames =
		mmap(NULL, size, PROT_READ, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	TEST_ASSERT(frames != MAP_FAILED, "mapping the frames failed");
	const uint32_t lengths[] = {UINT32_MAX, 1};
	int res = require_refused(
		agent, "bad-offset-range", frames, size, lengths, 2
	);
	munmap(frames, size);
	TEST_ASSERT_SUCCESS(res, "lengths past the offset range");

	agent_detach(agent);
	return TEST_SUCCESS;
}

// A frame set whose lengths add up to the frames buffer exactly is accepted.
static int
run_lengths_fitting_frames_buffer_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "trafgen-fit", FRAMES_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct cp_device *device = new_generator(agent, "ok");
	TEST_ASSERT_NOT_NULL(device, "building the generator failed");
	uint8_t frames[64];
	memset(frames, 0xaa, sizeof(frames));
	const uint32_t lengths[] = {60, 4};
	TEST_ASSERT_SUCCESS(
		cp_device_trafgen_set_frames(
			device, frames, sizeof(frames), lengths, 2, &err
		),
		"a frame set fitting the buffer must be accepted"
	);
	TEST_ASSERT_SUCCESS(
		cp_device_trafgen_free(device, &err),
		"freeing the generator failed"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const char *port_names[] = {"01:00.0"};
	const char *devs_to_load[] = {"plain", "trafgen"};
	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = NULL,
		.module_count = 0,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 2,
	};
	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}
	struct yanet_shm *shm = dataplane_ut_shm(ut);
	if (shm == NULL) {
		fprintf(stderr, "dataplane_ut_shm returned NULL\n");
		dataplane_ut_free(ut);
		return 1;
	}

	int (*scenarios[])(struct yanet_shm *shm) = {
		run_lengths_past_frames_buffer_test,
		run_lengths_without_frames_buffer_test,
		run_lengths_past_offset_range_test,
		run_lengths_fitting_frames_buffer_test,
	};
	int res = TEST_SUCCESS;
	for (size_t idx = 0; idx < sizeof(scenarios) / sizeof(scenarios[0]) &&
			     res == TEST_SUCCESS;
	     ++idx) {
		res = scenarios[idx](shm);
	}

	dataplane_ut_free(ut);
	return (res == TEST_SUCCESS) ? 0 : 1;
}
