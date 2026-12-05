/*
 * Allocation bounds and ownership of the per-worker C counter snapshot.
 *
 * Only allocations inside an armed read count. Frees are observed until the
 * last result is released, including releases on a different thread.
 */
#include "alloc_probe.h"
#include "api/agent.h"
#include "api/counter.h"
#include "common/test_assert.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_pipeline.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/dataplane_ut/dataplane_ut.h"

#include <stdio.h>
#include <stdlib.h>

enum { PIPELINES = 20, CYCLES = 10 };

static int
install_surface(struct agent *agent, yanet_error **err) {
	struct dp_config *dp = agent_dp_config(agent);
	struct cp_config *cp = ADDR_OF(&agent->cp_config);
	struct bare_device_pipeline inputs[PIPELINES];
	char names[PIPELINES][CP_PIPELINE_NAME_LEN];
	for (size_t idx = 0; idx < PIPELINES; ++idx) {
		snprintf(names[idx], sizeof(names[idx]), "pipeline-%zu", idx);
		struct cp_pipeline_config config = {0};
		strcpy(config.name, names[idx]);
		struct cp_pipeline_config *pipeline = &config;
		if (cp_config_update_pipelines(dp, cp, 1, &pipeline, err)) {
			return TEST_FAILED;
		}
		inputs[idx] = (struct bare_device_pipeline){names[idx], 1};
	}
	struct bare_device_config config = {
		.type = "plain",
		.name = "port0",
		.input_pipelines = inputs,
		.input_count = PIPELINES,
	};
	struct cp_device *device = bare_device_new(agent, &config, err);
	if (device == NULL) {
		return TEST_FAILED;
	}
	return cp_config_update_devices(dp, cp, 1, &device, err);
}

static size_t
count_matches(struct counter_group_list *groups) {
	size_t total = 0;
	for (size_t idx = 0; idx < groups->group_count; ++idx) {
		total += groups->groups[idx].count;
	}
	return total;
}

// The C reader accepts more literal names than the RPC pattern limit.
static int
run_long_query_test(struct dp_config *dp, yanet_error **err) {
	// Put the real matches after enough distinct, absent names that a
	// reader truncating to the RPC limit cannot match anything.
	enum { ABSENT = 65 };
	char absent[ABSENT][COUNTER_NAME_LEN];
	const char *names[ABSENT + 2] = {
		[ABSENT] = "input", [ABSENT + 1] = "input_rx"
	};
	for (size_t idx = 0; idx < ABSENT; ++idx) {
		snprintf(absent[idx], sizeof(absent[idx]), "absent-%zu", idx);
		names[idx] = absent[idx];
	}
	struct counter_query *query = NULL;
	int result = yanet_counter_query_compile(
		names, sizeof(names) / sizeof(names[0]), &query, err
	);
	TEST_ASSERT_EQUAL(
		YANET_COUNTER_QUERY_OK, result, "compile long literal list"
	);
	struct counter_worker_set_list *selected =
		yanet_get_counters_by_tags_per_worker(dp, NULL, 0, query, err);
	yanet_counter_query_free(query);
	TEST_ASSERT_NOT_NULL(selected, "read long literal list");
	struct counter_group_list *groups = selected->sets[0].groups;
	size_t pipeline_inputs = 0, device_inputs = 0;
	for (size_t idx = 0; idx < groups->group_count; ++idx) {
		struct counter_group *group = &groups->groups[idx];
		for (size_t pos = 0; pos < group->count; ++pos) {
			const char *name = group->counters[pos].name;
			pipeline_inputs += strcmp(name, "input") == 0;
			device_inputs += strcmp(name, "input_rx") == 0;
		}
	}
	size_t matched = count_matches(groups);
	yanet_counter_worker_set_list_free(selected);
	TEST_ASSERT_EQUAL(PIPELINES, pipeline_inputs, "one input per pipeline");
	TEST_ASSERT_EQUAL(1, device_inputs, "one device input_rx");
	TEST_ASSERT_EQUAL(PIPELINES + 1, matched, "unexpected counter names");
	return TEST_SUCCESS;
}

struct measurement {
	size_t allocations;
	size_t matches;
};

static int
read_counters(
	struct dp_config *dp, struct measurement *measurement, yanet_error **err
) {
	struct probe_snapshot before = probe_snapshot_load();
	struct counter_worker_set_list *sets =
		yanet_get_counters_by_tags_per_worker(dp, NULL, 0, NULL, err);
	TEST_ASSERT_NOT_NULL(sets, "read counters");
	measurement->matches = count_matches(sets->sets[0].groups);
	yanet_counter_worker_set_list_free(sets);
	struct probe_snapshot after = probe_snapshot_load();
	measurement->allocations = after.allocations - before.allocations;
	TEST_ASSERT_EQUAL(0, after.hook_error, "allocation hook failed");
	return TEST_SUCCESS;
}

static int
run_repeated_read_test(
	struct dp_config *dp, struct measurement *first, yanet_error **err
) {
	struct probe_snapshot baseline = probe_snapshot_load();
	for (size_t idx = 0; idx < CYCLES; ++idx) {
		struct measurement current;
		probe_arm_read();
		TEST_ASSERT_SUCCESS(
			read_counters(dp, &current, err), "read failed"
		);
		if (idx == 0) {
			*first = current;
		}
		TEST_ASSERT_EQUAL(
			first->allocations,
			current.allocations,
			"read cost changed"
		);
		TEST_ASSERT_EQUAL(
			first->matches, current.matches, "match set changed"
		);
		struct probe_snapshot after = probe_snapshot_load();
		TEST_ASSERT(!after.incomplete, "incomplete ownership records");
		TEST_ASSERT_EQUAL(
			baseline.live_count,
			after.live_count,
			"read leaked allocations"
		);
		TEST_ASSERT_EQUAL(
			baseline.live_bytes,
			after.live_bytes,
			"read leaked bytes"
		);
	}
	return TEST_SUCCESS;
}

static int
run_noise_test(
	struct dp_config *dp,
	const struct measurement *ordinary,
	yanet_error **err
) {
	struct measurement current;
	struct probe_snapshot before = probe_snapshot_load();
	TEST_ASSERT_SUCCESS(
		read_counters(dp, &current, err), "unarmed read failed"
	);
	TEST_ASSERT_EQUAL(0, current.allocations, "unarmed read was counted");
	probe_arm_noise();
	probe_arm_read();
	TEST_ASSERT_SUCCESS(
		read_counters(dp, &current, err),
		"read with foreign allocations failed"
	);
	TEST_ASSERT_EQUAL(
		ordinary->matches, current.matches, "noise changed matches"
	);
	TEST_ASSERT_EQUAL(
		ordinary->allocations, current.allocations, "noise was counted"
	);
	probe_foreign_noise();
	struct probe_snapshot after = probe_snapshot_load();
	TEST_ASSERT_EQUAL(
		before.noise_completed + 4,
		after.noise_completed,
		"missing foreign calls"
	);
	TEST_ASSERT_EQUAL(
		before.allocations + current.allocations,
		after.allocations,
		"unknown allocation counted"
	);
	TEST_ASSERT_EQUAL(
		before.live_bytes,
		after.live_bytes,
		"foreign free changed balance"
	);
	TEST_ASSERT_EQUAL(
		before.live_count,
		after.live_count,
		"foreign free changed ownership"
	);
	TEST_ASSERT(
		!after.incomplete && !after.hook_error, "incomplete noise probe"
	);
	return TEST_SUCCESS;
}

static int
run_retention_test(struct dp_config *dp, yanet_error **err) {
	struct measurement current;
	struct probe_snapshot before = probe_snapshot_load();
	probe_arm_retention();
	probe_arm_read();
	TEST_ASSERT_SUCCESS(
		read_counters(dp, &current, err), "retained read failed"
	);
	probe_foreign_noise();
	struct probe_snapshot retained = probe_snapshot_load();
	TEST_ASSERT_EQUAL(
		before.suppressed + 1,
		retained.suppressed,
		"root free not suppressed"
	);
	TEST_ASSERT_EQUAL(
		before.live_count + 1,
		retained.live_count,
		"wrong retained count"
	);
	size_t root_size = sizeof(struct counter_worker_set_list) +
			   dp->worker_count * sizeof(struct counter_worker_set);
	TEST_ASSERT_EQUAL(
		before.live_bytes + root_size,
		retained.live_bytes,
		"wrong retained bytes"
	);
	TEST_ASSERT(probe_reset_controls() != 0, "reset lost ownership");
	TEST_ASSERT_SUCCESS(
		probe_release_retained(1), "foreign release failed"
	);
	TEST_ASSERT_SUCCESS(
		probe_release_retained(1), "repeated release failed"
	);
	struct probe_snapshot after = probe_snapshot_load();
	TEST_ASSERT_EQUAL(
		before.live_count, after.live_count, "root still owned"
	);
	TEST_ASSERT_EQUAL(
		before.live_bytes, after.live_bytes, "root bytes still owned"
	);
	TEST_ASSERT(
		!after.incomplete && !after.hook_error,
		"incomplete retention probe"
	);
	return TEST_SUCCESS;
}

static int
run_rejected_read_test(struct dp_config *dp) {
	struct counter_tag tags[MAX_TAG_COUNT + 1] = {0};
	size_t ordinary = 0;
	for (int noisy = 0; noisy <= 1; ++noisy) {
		struct probe_snapshot before = probe_snapshot_load();
		if (noisy) {
			probe_arm_noise();
		}
		probe_arm_read();
		yanet_error *err = NULL;
		struct counter_worker_set_list *sets =
			yanet_get_counters_by_tags_per_worker(
				dp, tags, MAX_TAG_COUNT + 1, NULL, &err
			);
		TEST_ASSERT(
			sets == NULL && err != NULL, "excess tags not rejected"
		);
		yanet_error_free(err);
		probe_foreign_noise();
		struct probe_snapshot after = probe_snapshot_load();
		if (!noisy) {
			ordinary = after.allocations - before.allocations;
		}
		TEST_ASSERT(ordinary > 0, "error path unmeasured");
		TEST_ASSERT_EQUAL(
			ordinary,
			after.allocations - before.allocations,
			"error path leaked scope"
		);
		TEST_ASSERT_EQUAL(
			before.noise_completed + (noisy ? 4 : 1),
			after.noise_completed,
			"missing noise after rejection"
		);
		TEST_ASSERT_EQUAL(
			before.live_count,
			after.live_count,
			"error leaked ownership"
		);
		TEST_ASSERT_EQUAL(
			before.live_bytes,
			after.live_bytes,
			"error leaked bytes"
		);
		TEST_ASSERT(
			!after.incomplete && !after.hook_error,
			"incomplete error probe"
		);
	}
	return TEST_SUCCESS;
}

static int
run_overflow_test(struct dp_config *dp, yanet_error **err) {
	struct measurement current;
	probe_arm_overflow();
	for (int idx = 0; idx < 2; ++idx) {
		probe_arm_read();
		TEST_ASSERT_SUCCESS(
			read_counters(dp, &current, err),
			"read after overflow failed"
		);
		struct probe_snapshot after = probe_snapshot_load();
		TEST_ASSERT(after.incomplete, "lost overflow indication");
		TEST_ASSERT_EQUAL(
			0, after.live_count, "overflow leaked ownership"
		);
		TEST_ASSERT_EQUAL(0, after.live_bytes, "overflow leaked bytes");
	}
	TEST_ASSERT_SUCCESS(probe_reset_controls(), "acknowledge overflow");
	return run_repeated_read_test(dp, &current, err);
}

static int
check_snapshot_reads(
	struct agent *agent, struct measurement *measured, yanet_error **err
) {
	struct dp_config *dp = agent_dp_config(agent);
	TEST_ASSERT_SUCCESS(
		install_surface(agent, err), "install counter storages"
	);
	// Arm the probe on the fresh fixture so a first-read leak is visible.
	TEST_ASSERT_SUCCESS(
		run_repeated_read_test(dp, measured, err), "repeated reads"
	);
	TEST_ASSERT_SUCCESS(run_long_query_test(dp, err), "long literal query");
	TEST_ASSERT_SUCCESS(
		run_noise_test(dp, measured, err), "foreign allocations"
	);
	TEST_ASSERT_SUCCESS(run_retention_test(dp, err), "retained root");
	TEST_ASSERT_SUCCESS(run_rejected_read_test(dp), "rejected read");
	return run_overflow_test(dp, err);
}

static int
run_allocation_test(size_t workers, struct measurement *measured) {
	const char *ports[] = {"port0"};
	const char *types[] = {"plain"};
	struct dataplane_ut_config config = {
		.cp_memory = 32u << 20,
		.dp_memory = 4u << 20,
		.worker_count = workers,
		.devices = ports,
		.device_count = 1,
		.devices_to_load = types,
		.devices_to_load_count = 1,
	};
	struct dataplane_ut *harness = dataplane_ut_new(&config);
	TEST_ASSERT_NOT_NULL(harness, "start allocation fixture");
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		dataplane_ut_shm(harness), 0, "counter-alloc", 2u << 20, &err
	);
	int result = TEST_FAILED;
	if (agent != NULL) {
		result = check_snapshot_reads(agent, measured, &err);
		agent_detach(agent);
	}
	if (err != NULL) {
		fprintf(stderr, "%s\n", yanet_error_message(err));
		yanet_error_free(err);
	}
	dataplane_ut_free(harness);
	return result;
}

int
main(void) {
	struct measurement low, high;
	TEST_ASSERT_SUCCESS(run_allocation_test(2, &low), "two-worker fixture");
	TEST_ASSERT_SUCCESS(
		run_allocation_test(8, &high), "eight-worker fixture"
	);
	TEST_ASSERT_EQUAL(
		low.matches, high.matches, "worker count changed matched set"
	);
	TEST_ASSERT(high.matches > 64, "counter surface too small");
	TEST_ASSERT(high.allocations >= 2 * 8, "worker allocations unmeasured");
	TEST_ASSERT(
		high.allocations <= 2 * 8 + PIPELINES + 1 + 8,
		"per-counter allocation"
	);
	TEST_ASSERT(
		high.allocations / 8 < high.matches,
		"per-worker share scales with matches"
	);
	return TEST_SUCCESS;
}
