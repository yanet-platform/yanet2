#pragma once

#include <stdint.h>

// Consecutive streams partition the prepared frames in request order.
// Both timestamps are offsets from the same monotonic start.
struct dataplane_ut_stream {
	uint64_t worker;
	uint64_t cpu;
	uint64_t frames;
	uint64_t rate;
	// Only the first error is marked: -1 during setup, otherwise the
	// one-based burst number that failed after dispatch.
	int64_t failed_at;
	uint64_t start_ns;
	uint64_t finish_ns;
	uint64_t packets;
	uint64_t bursts;
	uint64_t max_lag_ns;
	uint64_t max_burst_ns;
	uint64_t histogram[65];
};
