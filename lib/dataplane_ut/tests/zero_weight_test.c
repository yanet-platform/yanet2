/*
 * The chains of a function without weight still run.
 *
 * A function whose chains are all zero-weight is fully disabled: its
 * output is dropped and no chain takes a packet. Its chains run all the
 * same, each on a front of its own, because a module services and re-arms
 * its deadlines on a run. The blackhole module's handler is replaced by
 * one that logs the context it ran in and the packets on its front.
 */

#include "api/agent.h"

#include "common/memory_address.h"
#include "common/test_assert.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/controlplane/tests/bare_module.h"

#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "lib/dataplane_ut/dataplane_ut.inc.h"
#include "lib/dataplane_ut/profile.h"
#include "lib/dataplane_ut/stages.h"
#include "lib/utils/packet.h"

#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

#define ZERO_WEIGHT_TEST_MEMORY_LIMIT (8u * 1024u * 1024u)

// The time, in nanoseconds, the scenarios run at.
#define ZERO_WEIGHT_TEST_NOW 1000000000ull

// An Ethernet frame of an IPv4 UDP datagram without payload, which the
// dataplane parses.
static const uint8_t zero_weight_test_frame[] = {
	0x02, 0, 0,   0,  0,   0x01, 0x02, 0,	 0,  0,	 0, 0x02, 0x08, 0x00,
	0x45, 0, 0,   28, 0,   0,    0,	   0,	 64, 17, 0, 0,	  192,	0,
	2,    1, 198, 51, 100, 1,    0x30, 0x39, 0,  53, 0, 8,	  0,	0,
};

// One call of the logging handler: the module context it ran in and the
// packets its front held.
struct zero_weight_call {
	struct module_ectx *module_ectx;
	size_t packets;
};

// The calls the logging handler made since the scenario last took them.
static struct {
	struct zero_weight_call calls[16];
	size_t count;
} zero_weight_log;

// Logs the call and passes every packet on.
static void
zero_weight_handler(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	if (zero_weight_log.count < 16) {
		zero_weight_log.calls[zero_weight_log.count] =
			(struct zero_weight_call){
				.module_ectx = module_ectx,
				.packets =
					packet_front_input_count(packet_front),
			};
	}
	++zero_weight_log.count;
	packet_front_pass(packet_front);
}

// Forgets the calls of the logging handler.
static void
zero_weight_forget(void) {
	zero_weight_log.count = 0;
}

// Attaches an agent, replaces the handler of the blackhole module and
// publishes the probe module of the scenarios, and returns the agent
// through the pointer.
static int
zero_weight_attach(struct dataplane_ut *ut, struct agent **owner) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		dataplane_ut_shm(ut),
		0,
		"zero-weight",
		ZERO_WEIGHT_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	*owner = agent;
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	// The contexts copy the handler when the generation builds them.
	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		dp_config_lookup_module(dp_config, "blackhole", &idx),
		"the blackhole module is not loaded"
	);
	struct dp_module *dp_modules = ADDR_OF(&dp_config->dp_modules);
	dp_modules[idx].handler = zero_weight_handler;

	struct cp_module *module =
		bare_module_new(agent, "blackhole", "probe", &err);
	TEST_ASSERT_NOT_NULL(module, "module new failed");
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed"
	);
	return TEST_SUCCESS;
}

// Publishes the function of two chains at the weights, the pipeline that
// runs it and the device dev0, whose output pipeline is empty.
static int
zero_weight_publish(struct agent *agent, uint64_t first, uint64_t second) {
	yanet_error *err = NULL;
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	const char *const types[] = {"blackhole"};
	const char *const names[] = {"probe"};
	struct cp_chain_config *chain_first =
		cp_chain_config_create("first", 1, types, names);
	TEST_ASSERT_NOT_NULL(chain_first, "chain_config_create failed");
	struct cp_chain_config *chain_second =
		cp_chain_config_create("second", 1, types, names);
	TEST_ASSERT_NOT_NULL(chain_second, "chain_config_create failed");
	struct cp_function_config *function =
		cp_function_config_create("function", 2);
	TEST_ASSERT_NOT_NULL(function, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 0, chain_first, first),
		"set_chain failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 1, chain_second, second),
		"set_chain failed"
	);
	struct cp_function_config *functions[] = {function};
	int rc = cp_config_update_functions(
		dp_config, cp_config, 1, functions, &err
	);
	cp_function_config_free(function);
	TEST_ASSERT_SUCCESS(rc, "update_functions failed");

	if (first + second == 0) {
		// The pipelines and the device stand from the first pass.
		return TEST_SUCCESS;
	}

	struct cp_pipeline_config *input =
		cp_pipeline_config_create("input", 1);
	TEST_ASSERT_NOT_NULL(input, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(input, 0, "function"),
		"set_function failed"
	);
	struct cp_pipeline_config *output =
		cp_pipeline_config_create("output", 0);
	TEST_ASSERT_NOT_NULL(output, "pipeline_config_create failed");
	struct cp_pipeline_config *pipelines[] = {input, output};
	rc = cp_config_update_pipelines(
		dp_config, cp_config, 2, pipelines, &err
	);
	cp_pipeline_config_free(input);
	cp_pipeline_config_free(output);
	TEST_ASSERT_SUCCESS(rc, "update_pipelines failed");

	struct bare_device_pipeline input_pipeline = {
		.name = "input", .weight = 1
	};
	struct bare_device_pipeline output_pipeline = {
		.name = "output", .weight = 1
	};
	struct bare_device_config config = {
		.type = "plain",
		.name = "dev0",
		.input_pipelines = &input_pipeline,
		.input_count = 1,
		.output_pipelines = &output_pipeline,
		.output_count = 1,
	};
	struct cp_device *device = bare_device_new(agent, &config, &err);
	TEST_ASSERT_NOT_NULL(device, "device new failed");
	struct cp_device *devices[] = {device};
	TEST_ASSERT_SUCCESS(
		cp_config_update_devices(
			dp_config, cp_config, 1, devices, &err
		),
		"update_devices failed"
	);
	return TEST_SUCCESS;
}

// Returns the context of the probe module of a chain of the function, as
// the worker runs it.
static struct module_ectx *
zero_weight_probe(struct dataplane_ut *ut, uint64_t chain) {
	struct config_gen_ectx *context =
		(struct config_gen_ectx *)dataplane_ut_worker_ectx(ut, 0);
	struct device_ectx *device = config_gen_ectx_get_device(context, 0);
	return device->abs_input_pipelines->abs_pipelines[0]
		->abs_functions[0]
		->abs_chains[chain]
		->abs_modules[0];
}

// Verifies that the two calls logged ran in order, each in the context
// of the probe module of its chain.
static int
zero_weight_ran_in_own_contexts(struct dataplane_ut *ut) {
	for (uint64_t chain = 0; chain < 2; ++chain) {
		TEST_ASSERT(
			zero_weight_log.calls[chain].module_ectx ==
				zero_weight_probe(ut, chain),
			"the chains do not run in order, each in the context "
			"of its module"
		);
	}
	return TEST_SUCCESS;
}

// Runs the input entry of dev0 on the frame in a round the worker has
// open, and returns through the pointers how many packets the round put
// out and dropped.
static int
zero_weight_stage(struct dataplane_ut *ut, size_t *output, size_t *dropped) {
	dataplane_ut_set_time_ns(ut, ZERO_WEIGHT_TEST_NOW);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_begin_round(ut, 0), "the round did not open"
	);
	struct packet_list input;
	packet_list_init(&input);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_stage_input_append(
			&input,
			zero_weight_test_frame,
			sizeof(zero_weight_test_frame)
		),
		"the stage input was not built"
	);
	struct dataplane_ut_stage stage = {.worker_idx = 0};
	struct dataplane_ut_round_result result;
	int rc = dataplane_ut_run_stage(ut, &stage, &input, &result);
	*output = (size_t)packet_list_count(&result.output);
	*dropped = (size_t)packet_list_count(&result.drop);
	dataplane_ut_round_result_free(ut, &result);
	TEST_ASSERT_SUCCESS(rc, "the stage failed");
	return TEST_SUCCESS;
}

static void
pass_silently(
	struct dp_worker *worker,
	struct module_ectx *ctx,
	struct packet_front *front
) {
	(void)worker;
	(void)ctx;
	packet_front_pass(front);
}

// Two placements of one type run different handlers. A failed profile
// must restore both, including the one invoked on an empty front.
static int
profile_placements(struct dataplane_ut *ut) {
	struct module_ectx *first = zero_weight_probe(ut, 0);
	struct module_ectx *second = zero_weight_probe(ut, 1);
	second->handler = pass_silently;
	zero_weight_forget();
	struct packet_list input;
	packet_list_init(&input);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_stage_input_append(
			&input,
			zero_weight_test_frame,
			sizeof(zero_weight_test_frame)
		),
		"build profile input"
	);
	struct packet *packet = input.first;
	struct dataplane_ut_batch *batch = dataplane_ut_batch_new(1, 0);
	TEST_ASSERT_NOT_NULL(batch, "allocate batch");
	TEST_ASSERT_SUCCESS(
		dataplane_ut_batch_take_bursts(
			batch, &input, 1, UINT64_MAX / 2 + 1
		),
		"prepare profile"
	);
	struct dataplane_ut_profile *profile =
		calloc(1, sizeof(*profile) + sizeof(*profile->modules));
	TEST_ASSERT_NOT_NULL(profile, "allocate profile");
	uint64_t elapsed;
	uint16_t device = 0;
	int rc = dataplane_ut_batch_profile(
		ut, batch, &device, 2, profile, &elapsed
	);
	TEST_ASSERT_EQUAL(
		rc, -EOVERFLOW, "time must overflow on the second burst"
	);
	TEST_ASSERT_EQUAL(
		profile->modules[0].calls, 2, "both placements must run"
	);
	TEST_ASSERT_EQUAL(zero_weight_log.count, 1, "only one placement logs");
	TEST_ASSERT(
		zero_weight_log.calls[0].module_ectx == first, "wrong handler"
	);
	TEST_ASSERT(
		first->handler == zero_weight_handler &&
			second->handler == pass_silently,
		"profile left handlers installed"
	);
	free(profile);
	dataplane_ut_batch_free(batch);
	free_packet(packet);
	return TEST_SUCCESS;
}

// Verifies, in one sequence on the input entry of dev0, that a function
// of two chains runs each chain on the packets its weight selects, and
// that at weights of zero it drops every packet and still runs both
// chains on empty fronts.
static int
run_zero_weight_test(struct dataplane_ut *ut) {
	struct agent *agent = NULL;
	if (zero_weight_attach(ut, &agent) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	if (zero_weight_publish(agent, 3, 1) != TEST_SUCCESS) {
		return TEST_FAILED;
	}

	// At weights three and one the frame reaches one chain, whose module
	// sees it, and the other chain runs on an empty front. The chains
	// pass the frame on, and the input entry transmits nothing.
	size_t output = 0;
	size_t dropped = 0;
	zero_weight_forget();
	if (zero_weight_stage(ut, &output, &dropped) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT_EQUAL(output, 0, "an input entry puts a packet out");
	TEST_ASSERT_EQUAL(
		dropped, 1, "the frame the chains pass on is not dropped"
	);
	TEST_ASSERT_EQUAL(
		zero_weight_log.count,
		2,
		"a chain of a weighted function does not run"
	);
	TEST_ASSERT_EQUAL(
		zero_weight_log.calls[0].packets +
			zero_weight_log.calls[1].packets,
		1,
		"the chains do not see the frame once"
	);
	if (zero_weight_ran_in_own_contexts(ut) != TEST_SUCCESS) {
		return TEST_FAILED;
	}

	// At weights of zero no chain takes the frame, which is dropped, and
	// both chains still run, each on a front holding nothing.
	if (zero_weight_publish(agent, 0, 0) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	zero_weight_forget();
	if (zero_weight_stage(ut, &output, &dropped) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT_EQUAL(output, 0, "a disabled function puts a packet out");
	TEST_ASSERT_EQUAL(
		dropped, 1, "a disabled function does not drop the frame"
	);
	TEST_ASSERT_EQUAL(
		zero_weight_log.count,
		2,
		"a chain of a disabled function does not run"
	);
	for (uint64_t chain = 0; chain < 2; ++chain) {
		TEST_ASSERT_EQUAL(
			zero_weight_log.calls[chain].packets,
			0,
			"a chain of a disabled function takes a packet"
		);
	}
	if (zero_weight_ran_in_own_contexts(ut) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	return profile_placements(ut);
}

int
main(void) {
	log_enable_name("warn");

	const char *devices[] = {"dev0"};
	const char *modules[] = {"blackhole"};
	const char *device_types[] = {"plain"};
	struct dataplane_ut_config config = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = devices,
		.device_count = 1,
		.modules = modules,
		.module_count = 1,
		.devices_to_load = device_types,
		.devices_to_load_count = 1,
	};
	struct dataplane_ut *ut = dataplane_ut_new(&config);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}
	int res = run_zero_weight_test(ut);
	dataplane_ut_free(ut);
	return res == TEST_SUCCESS ? 0 : 1;
}
