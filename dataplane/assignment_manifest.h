#pragma once

#include <stdint.h>

struct dataplane_config;

// Matches one sealed manifest against the effective parsed configuration.
int
dataplane_worker_assignment_manifest_match(
	const struct dataplane_config *config,
	int descriptor,
	uint8_t digest[static 32]
);

// Writes the fixed lowercase digest acknowledgement and trailing newline.
int
dataplane_worker_assignment_manifest_acknowledge(
	int descriptor, const uint8_t digest[static 32]
);
