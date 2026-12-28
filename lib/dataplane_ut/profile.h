#pragma once

#include <stdint.h>
#include <time.h>

struct dataplane_ut_module_profile {
	uint64_t elapsed_ns;
	uint64_t calls;
	uint64_t packets;
};

// Handler times are nested in the pipeline time. The trailing records
// follow the dataplane's module type registry in load order.
struct dataplane_ut_profile {
	uint64_t input_ns;
	uint64_t pipeline_ns;
	uint64_t collect_ns;
	uint64_t restore_ns;
	struct dataplane_ut_module_profile modules[];
};

// Only the thread dispatching a profiled benchmark records samples.
extern _Thread_local struct dataplane_ut_profile *dataplane_ut_active_profile;

static inline uint64_t
dataplane_ut_now_ns(void) {
	struct timespec now;
	clock_gettime(CLOCK_MONOTONIC, &now);
	return (uint64_t)now.tv_sec * 1000000000 + now.tv_nsec;
}
