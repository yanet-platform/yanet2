#pragma once

// Bare devices of loaded types for the control-plane tests.
//
// A bare device is the device header alone with the pipelines a test
// names, built as the dataplane bootstrap builds the topology's devices.
// A plain device is its header alone, so a bare plain device may carry
// packets; one of another type serves only tests that run no packet
// through it, as its own configuration is never written.

#include <stdint.h>

#include "common/memory.h"
#include "common/memory_address.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_device.h"
#include "lib/errors/errors.h"

// A pipeline a bare device's input or output runs, with its weight.
struct bare_device_pipeline {
	const char *name;
	uint64_t weight;
};

// The type, name and pipelines of a bare device.
struct bare_device_config {
	const char *type;
	const char *name;
	const struct bare_device_pipeline *input_pipelines;
	uint64_t input_count;
	const struct bare_device_pipeline *output_pipelines;
	uint64_t output_count;
};

// Builds a bare device of a loaded type in the agent's memory.
//
// The device starts dangling, as every built device does. A pipeline the
// setter refuses fails the build before the agent is touched; a header
// that cannot be prepared returns the block.
static inline struct cp_device *
bare_device_new(
	struct agent *agent,
	const struct bare_device_config *config,
	yanet_error **err
) {
	struct cp_device_config device_config;
	if (cp_device_config_init(
		    &device_config,
		    config->type,
		    config->name,
		    config->input_count,
		    config->output_count,
		    err
	    )) {
		return NULL;
	}
	for (uint64_t idx = 0; idx < config->input_count; ++idx) {
		const struct bare_device_pipeline *pipeline =
			config->input_pipelines + idx;
		if (cp_device_config_set_input_pipeline(
			    &device_config,
			    idx,
			    pipeline->name,
			    pipeline->weight
		    )) {
			goto error_pipelines;
		}
	}
	for (uint64_t idx = 0; idx < config->output_count; ++idx) {
		const struct bare_device_pipeline *pipeline =
			config->output_pipelines + idx;
		if (cp_device_config_set_output_pipeline(
			    &device_config,
			    idx,
			    pipeline->name,
			    pipeline->weight
		    )) {
			goto error_pipelines;
		}
	}

	struct cp_device *device = cp_device_new(&agent->memory_context);
	if (device == NULL) {
		yanet_error_add(err, "failed to allocate device");
		cp_device_config_fini(&device_config);
		return NULL;
	}
	if (cp_device_init(device, agent, &device_config, err)) {
		memory_bfree(
			&agent->memory_context, device, sizeof(struct cp_device)
		);
		device = NULL;
	}
	cp_device_config_fini(&device_config);
	return device;

error_pipelines:
	yanet_error_add(err, "failed to set the pipelines of the device");
	cp_device_config_fini(&device_config);
	return NULL;
}

// Frees a bare device once it dangles, as a typed owner's free does.
//
// Returns -1 with errno EAGAIN while a live generation still references
// the device.
static inline int
bare_device_free(struct cp_device *device, yanet_error **err) {
	if (cp_device_try_destroy(device, err)) {
		return -1;
	}
	struct agent *owner = ADDR_OF(&device->entity.agent);
	cp_device_fini(device);
	memory_bfree(&owner->memory_context, device, sizeof(struct cp_device));
	agent_destroy_released(owner);
	return 0;
}
