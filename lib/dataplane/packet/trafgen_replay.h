#pragma once

#include <stdint.h>

// Each worker owns one slot and advances its replay independently.
struct trafgen_worker_state {
	// The frame index wraps at the end of the capture.
	uint64_t cursor;

	// Credit accrues in packet-nanoseconds at the aggregate rate.
	uint64_t credit;

	// Worker time of the last refill in nanoseconds.
	uint64_t last_time;
};

// Relative pointers refer to arrays in the owning shared-memory context.
struct trafgen_replay {
	// Zero pauses emission without dropping incoming traffic.
	uint64_t rate_pps;
	uint32_t frame_count;
	uint32_t pad;
	uint64_t frames_size;

	// Offsets and lengths index concatenated Ethernet frames in capture
	// order.
	uint8_t *frames;
	uint32_t *frame_offsets;
	uint32_t *frame_lengths;

	struct trafgen_worker_state *worker_states;
	uint64_t worker_count;
};
