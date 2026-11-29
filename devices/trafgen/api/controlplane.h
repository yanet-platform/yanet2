#pragma once

#include <stdint.h>

#include "lib/controlplane/config/cp_device.h"

struct agent;
struct cp_device;
struct yanet_error;

struct cp_device_trafgen_config {
	struct cp_device_config cp_device_config;
};

struct cp_device *
cp_device_trafgen_new(
	struct agent *agent,
	const struct cp_device_trafgen_config *config,
	yanet_error **err
);

// Destroy the device when it is dangling, per cp_device_try_destroy.
//
// Returns -1 with errno EAGAIN while a live generation still references
// the device; the caller must keep its handle and retry later.
int
cp_device_trafgen_free(struct cp_device *cp_device, yanet_error **err);

struct cp_device_trafgen_config *
cp_device_trafgen_config_new(
	const char *name,
	uint64_t input_count,
	uint64_t output_count,
	yanet_error **err
);

int
cp_device_trafgen_config_set_input_pipeline(
	struct cp_device_trafgen_config *cp_device_trafgen_config,
	uint64_t index,
	const char *name,
	uint64_t weight
);

int
cp_device_trafgen_config_set_output_pipeline(
	struct cp_device_trafgen_config *cp_device_trafgen_config,
	uint64_t index,
	const char *name,
	uint64_t weight
);

void
cp_device_trafgen_config_free(
	struct cp_device_trafgen_config *cp_device_trafgen_config
);

// Set the target aggregate packet rate in packets per second.
int
cp_device_trafgen_set_rate(struct cp_device *cp_device, uint64_t rate_pps);

// Replace the frame set replayed by the generator.
//
// The frames buffer holds the raw L2 frames to replay back to back, and the
// lengths array their byte counts. Every frame must end inside the frames
// buffer and within the range a frame offset can address: a frame set whose
// lengths run past the buffer, or past that range, is refused with an error
// and leaves the device unchanged. The data is copied into shared memory, so
// the caller keeps ownership of the frames and the lengths.
int
cp_device_trafgen_set_frames(
	struct cp_device *cp_device,
	const uint8_t *frames,
	uint64_t frames_size,
	const uint32_t *lengths,
	uint32_t frame_count,
	yanet_error **err
);
