/*
 * Tests of the C device update API: what the device config setters and the
 * agent's device update refuse, and that a refused update publishes nothing.
 *
 * A pipeline weight past the bound is refused by the setter, a weight sum
 * past the bound when the update sizes its contexts, a pipeline the
 * generation does not publish as a failed precondition, and two devices of
 * one name in one update whatever their types.
 */

#include "api/agent.h"
#include "api/config.h"
#include "api/info.h"

#include "common/test_assert.h"

#include "devices/plain/api/controlplane.h"
#include "devices/vlan/api/controlplane.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/defines.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define DEVICE_UPDATE_TEST_MEMORY_LIMIT (4u * 1024u * 1024u)

// Builds a plain device of the name whose input runs the pipelines with the
// weights, or NULL when the build fails.
static struct cp_device *
new_plain_device(
	struct agent *agent,
	const char *name,
	uint64_t count,
	const char *const pipelines[],
	const uint64_t weights[]
) {
	yanet_error *err = NULL;
	struct cp_device_plain_config *cfg =
		cp_device_plain_config_new(name, count, 0, &err);
	if (cfg == NULL) {
		yanet_error_free(err);
		return NULL;
	}
	for (uint64_t idx = 0; idx < count; ++idx) {
		if (cp_device_plain_config_set_input_pipeline(
			    cfg, idx, pipelines[idx], weights[idx]
		    ) != 0) {
			cp_device_plain_config_free(cfg);
			return NULL;
		}
	}
	struct cp_device *device = cp_device_plain_new(agent, cfg, &err);
	cp_device_plain_config_free(cfg);
	yanet_error_free(err);
	return device;
}

// Returns the published device count, or -1 when the reader fails.
static int64_t
device_count(struct agent *agent) {
	struct cp_device_list_info *list =
		yanet_get_cp_device_list_info(agent_dp_config(agent));
	if (list == NULL) {
		return -1;
	}
	int64_t count = (int64_t)list->device_count;
	cp_device_list_info_free(list);
	return count;
}

// Reports whether two device lists hold the same devices in the same
// order: index, type, name and every weighted pipeline of both sides.
static bool
device_lists_equal(
	struct cp_device_list_info *left, struct cp_device_list_info *right
) {
	if (left->device_count != right->device_count) {
		return false;
	}
	for (uint64_t idx = 0; idx < left->device_count; ++idx) {
		struct cp_device_info *a = yanet_get_cp_device_info(left, idx);
		struct cp_device_info *b = yanet_get_cp_device_info(right, idx);
		if (a == NULL || b == NULL) {
			return a == b;
		}
		if (a->index != b->index || strcmp(a->type, b->type) != 0 ||
		    strcmp(a->name, b->name) != 0 ||
		    a->input_count != b->input_count ||
		    a->output_count != b->output_count) {
			return false;
		}
		for (uint64_t pipeline = 0;
		     pipeline < a->input_count + a->output_count;
		     ++pipeline) {
			if (strcmp(a->pipelines[pipeline].name,
				   b->pipelines[pipeline].name) != 0 ||
			    a->pipelines[pipeline].weight !=
				    b->pipelines[pipeline].weight) {
				return false;
			}
		}
	}
	return true;
}

// A pipeline weight past the bound is refused by the input and the output
// setters before it reaches any device.
static int
run_setter_refuses_weight_past_bound_test(struct yanet_shm *shm) {
	(void)shm;
	yanet_error *err = NULL;
	struct cp_device_plain_config *cfg =
		cp_device_plain_config_new("bounded", 1, 1, &err);
	TEST_ASSERT_NOT_NULL(cfg, "cp_device_plain_config_new failed");

	TEST_ASSERT_SUCCESS(
		cp_device_plain_config_set_input_pipeline(
			cfg, 0, "p0", YANET_MAX_WEIGHT_SUM
		),
		"an input weight at the bound must be accepted"
	);
	TEST_ASSERT(
		cp_device_plain_config_set_input_pipeline(
			cfg, 0, "p0", (uint64_t)1 << 63
		) == -1,
		"an input weight past the bound must be refused"
	);
	TEST_ASSERT(
		cp_device_plain_config_set_output_pipeline(
			cfg, 0, "p0", (uint64_t)1 << 63
		) == -1,
		"an output weight past the bound must be refused"
	);

	cp_device_plain_config_free(cfg);
	return TEST_SUCCESS;
}

// Pipeline weights that each pass the setter but exceed the bound in sum
// are refused when the update sizes the device's contexts, and nothing is
// published.
static int
run_update_refuses_weight_sum_past_bound_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "device-weight", DEVICE_UPDATE_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	const char *pipelines[] = {"p0", "p1"};
	const uint64_t weights[] = {40000, 40000};
	struct cp_device *device =
		new_plain_device(agent, "heavy", 2, pipelines, weights);
	TEST_ASSERT_NOT_NULL(device, "building the heavy device failed");
	int64_t before = device_count(agent);
	TEST_ASSERT(before >= 0, "reading the devices failed");

	struct cp_device *devices[] = {device};
	TEST_ASSERT(
		agent_update_devices(agent, 1, devices, &err) == -1,
		"an update past the weight sum bound must be refused"
	);
	// The refusal carries no error kind, so its text names the bound.
	TEST_ASSERT_NOT_NULL(err, "the refusal must carry an error");
	char *message = yanet_error_format(err);
	TEST_ASSERT_STR_CONTAINS(
		message,
		"exceeds the maximum",
		"the refusal must name the bound"
	);
	free(message);
	yanet_error_reset(&err);
	TEST_ASSERT_EQUAL(
		device_count(agent),
		before,
		"a refused update publishes nothing"
	);

	TEST_ASSERT_SUCCESS(
		cp_device_plain_free(device, &err),
		"the refused device must be dangling"
	);
	agent_detach(agent);
	return TEST_SUCCESS;
}

// A device whose input runs a pipeline the generation does not publish is
// refused as a failed precondition, and nothing is published.
static int
run_update_missing_pipeline_is_failed_precondition_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "device-dangling", DEVICE_UPDATE_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	const char *pipelines[] = {"ghost"};
	const uint64_t weights[] = {1};
	struct cp_device *device =
		new_plain_device(agent, "01:00.0", 1, pipelines, weights);
	TEST_ASSERT_NOT_NULL(device, "building the device failed");
	int64_t before = device_count(agent);
	TEST_ASSERT(before >= 0, "reading the devices failed");

	struct cp_device *devices[] = {device};
	TEST_ASSERT(
		agent_update_devices(agent, 1, devices, &err) == -1,
		"a device running a missing pipeline must be refused"
	);
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err),
		YANET_ERROR_FAILED_PRECONDITION,
		"a missing pipeline must be reported as a failed precondition"
	);
	yanet_error_reset(&err);
	TEST_ASSERT_EQUAL(
		device_count(agent),
		before,
		"a refused update publishes nothing"
	);

	TEST_ASSERT_SUCCESS(
		cp_device_plain_free(device, &err),
		"the refused device must be dangling"
	);
	agent_detach(agent);
	return TEST_SUCCESS;
}

// A plain and a vlan device of one name in one update are refused, and the
// registry keeps the topology's plain device alone.
static int
run_update_refuses_same_name_across_types_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"device-registry-type-key",
		DEVICE_UPDATE_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct cp_device_list_info *before =
		yanet_get_cp_device_list_info(agent_dp_config(agent));
	TEST_ASSERT_NOT_NULL(before, "reading the devices failed");
	TEST_ASSERT_EQUAL(
		(long)before->device_count, 1L, "the topology holds one device"
	);
	TEST_ASSERT(
		strcmp(before->devices[0]->type, "plain") == 0 &&
			strcmp(before->devices[0]->name, "01:00.0") == 0,
		"the topology device must be the plain 01:00.0"
	);

	struct cp_device *plain =
		new_plain_device(agent, "01:00.0", 0, NULL, NULL);
	TEST_ASSERT_NOT_NULL(plain, "building the plain device failed");
	struct cp_device_vlan_config *vlan_cfg =
		cp_device_vlan_config_new("01:00.0", 0, 0, 100, &err);
	TEST_ASSERT_NOT_NULL(vlan_cfg, "cp_device_vlan_config_new failed");
	struct cp_device *vlan = cp_device_vlan_new(agent, vlan_cfg, &err);
	cp_device_vlan_config_free(vlan_cfg);
	TEST_ASSERT_NOT_NULL(vlan, "cp_device_vlan_new failed");

	struct cp_device *devices[] = {plain, vlan};
	TEST_ASSERT(
		agent_update_devices(agent, 2, devices, &err) == -1,
		"two devices of one name in one update must be refused"
	);
	yanet_error_reset(&err);

	struct cp_device_list_info *after =
		yanet_get_cp_device_list_info(agent_dp_config(agent));
	TEST_ASSERT_NOT_NULL(after, "reading the devices failed");
	bool unchanged = device_lists_equal(before, after);
	cp_device_list_info_free(after);
	cp_device_list_info_free(before);
	TEST_ASSERT(
		unchanged, "a refused update must leave the registry as it was"
	);

	TEST_ASSERT_SUCCESS(
		cp_device_plain_free(plain, &err), "the plain device must free"
	);
	TEST_ASSERT_SUCCESS(
		cp_device_vlan_free(vlan, &err), "the vlan device must free"
	);
	agent_detach(agent);
	return TEST_SUCCESS;
}

// Runs a scenario on a fresh one-worker dataplane whose topology is the
// plain port 01:00.0.
static int
run_on_fresh_dataplane(int (*scenario)(struct yanet_shm *shm)) {
	const char *port_names[] = {"01:00.0"};
	const char *devs_to_load[] = {"plain", "vlan"};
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
		return TEST_FAILED;
	}
	struct yanet_shm *shm = dataplane_ut_shm(ut);
	int res = (shm != NULL) ? scenario(shm) : TEST_FAILED;
	dataplane_ut_free(ut);
	return res;
}

int
main(void) {
	log_enable_name("debug");

	int (*scenarios[])(struct yanet_shm *shm) = {
		run_setter_refuses_weight_past_bound_test,
		run_update_refuses_weight_sum_past_bound_test,
		run_update_missing_pipeline_is_failed_precondition_test,
		run_update_refuses_same_name_across_types_test,
	};
	for (size_t idx = 0; idx < sizeof(scenarios) / sizeof(scenarios[0]);
	     ++idx) {
		if (run_on_fresh_dataplane(scenarios[idx]) != TEST_SUCCESS) {
			return 1;
		}
	}
	return 0;
}
