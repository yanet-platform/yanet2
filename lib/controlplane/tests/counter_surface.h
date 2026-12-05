#pragma once

// A pipeline-and-device counter surface for a registry lookup to match.

#include "api/agent.h"

#include "common/test_assert.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_pipeline.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>

static int
install_pipelines(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *name_prefix,
	size_t count
) {
	yanet_error *err = NULL;
	struct cp_pipeline_config **cfgs = calloc(count, sizeof(*cfgs));
	TEST_ASSERT_NOT_NULL(cfgs, "failed to allocate pipeline config array");

	for (size_t idx = 0; idx < count; ++idx) {
		cfgs[idx] = calloc(1, sizeof(struct cp_pipeline_config));
		TEST_ASSERT_NOT_NULL(
			cfgs[idx], "failed to allocate pipeline config %zu", idx
		);
		snprintf(
			cfgs[idx]->name,
			CP_PIPELINE_NAME_LEN,
			"%s-%zu",
			name_prefix,
			idx
		);
		cfgs[idx]->length = 0;
	}

	int rc = cp_config_update_pipelines(
		dp_config, cp_config, count, cfgs, &err
	);

	for (size_t idx = 0; idx < count; ++idx) {
		free(cfgs[idx]);
	}
	free(cfgs);

	TEST_ASSERT_SUCCESS(
		rc,
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	return TEST_SUCCESS;
}

// Install a device with every prefix-and-index pipeline as equal input.
static int
install_device(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *device_name,
	const char *pipeline_prefix,
	size_t pipeline_count
) {
	yanet_error *err = NULL;
	char(*names)[CP_PIPELINE_NAME_LEN] =
		calloc(pipeline_count, sizeof(*names));
	struct bare_device_pipeline *pipelines =
		calloc(pipeline_count, sizeof(*pipelines));
	TEST_ASSERT(
		names != NULL && pipelines != NULL,
		"failed to allocate the device's pipelines"
	);
	for (size_t idx = 0; idx < pipeline_count; ++idx) {
		snprintf(
			names[idx],
			sizeof(names[idx]),
			"%s-%zu",
			pipeline_prefix,
			idx
		);
		pipelines[idx] = (struct bare_device_pipeline){
			.name = names[idx],
			.weight = 1,
		};
	}

	struct bare_device_config config = {
		.type = "plain",
		.name = device_name,
		.input_pipelines = pipelines,
		.input_count = pipeline_count,
	};
	struct cp_device *dev = bare_device_new(agent, &config, &err);
	free(pipelines);
	free(names);
	TEST_ASSERT_NOT_NULL(
		dev,
		"device new failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_device *devs[] = {dev};
	int rc = cp_config_update_devices(dp_config, cp_config, 1, devs, &err);
	TEST_ASSERT_SUCCESS(
		rc,
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	// The installed device is referenced by the live generation, so an
	// owner free attempt is answered with EAGAIN; the handle would be
	// retried once the generations drain. These tests end at teardown,
	// which reclaims the arena wholesale.
	yanet_error *free_err = NULL;
	TEST_ASSERT(
		bare_device_free(dev, &free_err) == -1 && errno == EAGAIN,
		"freeing a generation-referenced device must fail with EAGAIN"
	);
	yanet_error_free(free_err);
	return TEST_SUCCESS;
}

// Install a pipeline set and a device wired to it under one name prefix.
static int
install_counter_surface(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *device_name,
	const char *pipeline_prefix,
	size_t pipeline_count
) {
	TEST_ASSERT_SUCCESS(
		install_pipelines(
			dp_config, cp_config, pipeline_prefix, pipeline_count
		),
		"failed to install pipelines for %s",
		pipeline_prefix
	);
	TEST_ASSERT_SUCCESS(
		install_device(
			agent,
			dp_config,
			cp_config,
			device_name,
			pipeline_prefix,
			pipeline_count
		),
		"failed to install device %s",
		device_name
	);
	return TEST_SUCCESS;
}
