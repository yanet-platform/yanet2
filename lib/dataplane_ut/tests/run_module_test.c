/*
 * A module's handler runs on its published context with the pipeline left
 * out.
 *
 * An input entry drops whatever its chain leaves behind, and a packet
 * leaves a pipeline only through a module that routes it to a device. A
 * suite whose subject is one module needs no module behind it when the
 * harness runs the handler alone: here a decap stage stands alone in its
 * chain, and a tunneled packet it unwraps comes back as the round's
 * output, from the device's input entry as from its output entry. A
 * worker out of range and a module no chain carries refuse the call, the
 * input ending in the round's drops either way.
 */

#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <rte_ether.h>
#include <rte_gre.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>

#include "api/agent.h"
#include "common/test_assert.h"
#include "devices/plain/api/controlplane.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"
#include "lib/utils/packet.h"

#include "decap_module.h"

#define RUN_MODULE_TEST_MEMORY_LIMIT (8u * 1024u * 1024u)

// One decap stage of a scenario: the agent that published it and the
// stage itself.
struct run_module_env {
	struct agent *agent;
	struct cp_module *decap;
};

// Publish a decap config matching every IPv4 address, alone in the chain
// of the plain device dev0: in the device's output entry when on_output,
// in its input one otherwise. The agent's updates reach the worker at
// once, so its context carries the stage when this returns.
static int
install_decapping_stage(
	struct agent *agent,
	const char *stage_name,
	bool on_output,
	struct cp_module **decap
) {
	yanet_error *err = NULL;
	*decap =
		decap_module_of_every_ipv4_destination(agent, stage_name, &err);
	TEST_ASSERT_NOT_NULL(
		*decap,
		"the decap module is built: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_module *modules[] = {*decap};
	TEST_ASSERT_SUCCESS(
		agent_update_modules(agent, 1, modules, &err),
		"module update failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *chain_types[] = {"decap"};
	const char *chain_names[] = {stage_name};
	struct cp_chain_config *chain =
		cp_chain_config_create("chain", 1, chain_types, chain_names);
	TEST_ASSERT_NOT_NULL(chain, "cp_chain_config_create failed");
	struct cp_function_config *function =
		cp_function_config_create("function", 1);
	TEST_ASSERT_NOT_NULL(function, "cp_function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 0, chain, 1),
		"cp_function_config_set_chain failed"
	);
	struct cp_function_config *functions[] = {function};
	TEST_ASSERT_SUCCESS(
		agent_update_functions(agent, 1, functions, &err),
		"function update failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(function);

	// The function sits in the entry asked for; the other pipeline stays
	// empty.
	struct cp_pipeline_config *input_pipeline =
		cp_pipeline_config_create("input", on_output ? 0 : 1);
	TEST_ASSERT_NOT_NULL(
		input_pipeline, "input pipeline allocation failed"
	);
	struct cp_pipeline_config *output_pipeline =
		cp_pipeline_config_create("output", on_output ? 1 : 0);
	TEST_ASSERT_NOT_NULL(
		output_pipeline, "output pipeline allocation failed"
	);
	struct cp_pipeline_config *carrying =
		on_output ? output_pipeline : input_pipeline;
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(carrying, 0, "function"),
		"pipeline setup failed"
	);
	struct cp_pipeline_config *pipelines[] = {
		input_pipeline, output_pipeline
	};
	TEST_ASSERT_SUCCESS(
		agent_update_pipelines(agent, 2, pipelines, &err),
		"pipeline update failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(input_pipeline);
	cp_pipeline_config_free(output_pipeline);

	struct cp_device_plain_config *device_config =
		cp_device_plain_config_new("dev0", 1, 1, &err);
	TEST_ASSERT_NOT_NULL(
		device_config, "cp_device_plain_config_new failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_device_plain_config_set_input_pipeline(
			device_config, 0, "input", 1
		),
		"input device pipeline setup failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_device_plain_config_set_output_pipeline(
			device_config, 0, "output", 1
		),
		"output device pipeline setup failed"
	);
	struct cp_device *device =
		cp_device_plain_new(agent, device_config, &err);
	cp_device_plain_config_free(device_config);
	TEST_ASSERT_NOT_NULL(device, "cp_device_plain_new failed");
	struct cp_device *devices[] = {device};
	TEST_ASSERT_SUCCESS(
		agent_update_devices(agent, 1, devices, &err),
		"device update failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	// Dangling until the agent detaches; the EAGAIN error chain is freed.
	yanet_error *device_err = NULL;
	cp_device_plain_free(device, &device_err);
	yanet_error_free(device_err);

	return TEST_SUCCESS;
}

// The environment of a scenario: an agent named for it, with a decap
// stage published on the shared instance, in the device's output entry
// when on_output and in its input one otherwise.
static int
run_module_env_new(
	struct yanet_shm *shm,
	const char *agent_name,
	bool on_output,
	struct run_module_env *env
) {
	yanet_error *err = NULL;
	env->agent = agent_attach(
		shm, 0, agent_name, RUN_MODULE_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(
		env->agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		install_decapping_stage(
			env->agent, "unwrap", on_output, &env->decap
		),
		"the decap stage must publish alone in its chain"
	);
	return TEST_SUCCESS;
}

// Detach the scenario's agent; its published stage stays until another
// agent's replaces it, as a departed control plane's does.
static void
run_module_env_free(struct run_module_env *env) {
	agent_detach(env->agent);
}

// Build an Ethernet frame carrying an IPv4 GRE tunnel around an IPv4 TCP
// packet, of the length left in frame_len, which the decap stage unwraps.
static int
build_gre_packet(
	struct dataplane_ut *ut, size_t *frame_len, struct packet **built
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(ut);
	TEST_ASSERT_NOT_NULL(mbuf, "dataplane_ut_alloc_mbuf returned NULL");
	struct packet *packet = mbuf_to_packet(mbuf);
	memset(packet, 0, sizeof(*packet));
	packet->mbuf = mbuf;

	// ether + outer IPv4 (GRE) + 4-byte GRE header + inner IPv4 + TCP
	*frame_len = sizeof(struct rte_ether_hdr) +
		     2 * sizeof(struct rte_ipv4_hdr) + 4 +
		     sizeof(struct rte_tcp_hdr);
	uint8_t *data = (uint8_t *)rte_pktmbuf_append(mbuf, *frame_len);
	TEST_ASSERT_NOT_NULL(data, "packet payload allocation failed");
	memset(data, 0, *frame_len);
	struct rte_ether_hdr *ether = (struct rte_ether_hdr *)data;
	ether->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	struct rte_ipv4_hdr *outer = (struct rte_ipv4_hdr *)(ether + 1);
	outer->version_ihl = RTE_IPV4_VHL_DEF;
	outer->total_length = rte_cpu_to_be_16(
		sizeof(struct rte_ipv4_hdr) + 4 + sizeof(struct rte_ipv4_hdr) +
		sizeof(struct rte_tcp_hdr)
	);
	outer->next_proto_id = IPPROTO_GRE;
	outer->dst_addr = rte_cpu_to_be_32(UINT32_C(0xc0000201));
	struct rte_gre_hdr *gre = (struct rte_gre_hdr *)(outer + 1);
	gre->proto = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	struct rte_ipv4_hdr *inner = (struct rte_ipv4_hdr *)(gre + 1);
	inner->version_ihl = RTE_IPV4_VHL_DEF;
	inner->total_length = rte_cpu_to_be_16(
		sizeof(struct rte_ipv4_hdr) + sizeof(struct rte_tcp_hdr)
	);
	inner->next_proto_id = IPPROTO_TCP;
	TEST_ASSERT_SUCCESS(parse_packet(packet), "parse_packet failed");
	*built = packet;
	return TEST_SUCCESS;
}

// Run the stage on one tunneled packet and check what comes back: the
// unwrapped packet as the round's sole output, and no drop.
static int
run_module_unwraps(
	struct dataplane_ut *ut,
	struct yanet_shm *shm,
	const char *agent_name,
	bool on_output
) {
	struct run_module_env env;
	TEST_ASSERT_SUCCESS(
		run_module_env_new(shm, agent_name, on_output, &env),
		"the stage must be published"
	);

	size_t frame_len = 0;
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		build_gre_packet(ut, &frame_len, &packet), "build failed"
	);
	struct packet_list input;
	packet_list_init(&input);
	packet_list_add(&input, packet);
	struct dataplane_ut_round_result result;
	TEST_ASSERT_SUCCESS(
		dataplane_ut_run_module(ut, 0, env.decap, &input, &result),
		"the published stage must be found and run"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&input), 0L, "the input must be drained"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&result.drop),
		0L,
		"a packet the stage unwraps must not be dropped"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&result.output),
		1L,
		"the unwrapped packet must be the round's output"
	);
	struct packet *out = packet_list_pop(&result.output);
	TEST_ASSERT(
		rte_pktmbuf_data_len(packet_to_mbuf(out)) < frame_len,
		"the output must be the packet with its tunnel stripped"
	);
	dataplane_ut_round_result_free(&result);

	run_module_env_free(&env);
	return TEST_SUCCESS;
}

// A stage alone in the chain of the device's input entry lets a packet it
// unwraps leave, with no module behind it to route it out.
static int
run_module_input_entry_unwraps_test(
	struct dataplane_ut *ut, struct yanet_shm *shm
) {
	return run_module_unwraps(ut, shm, "run-module-input", false);
}

// A stage is found in the chain of the device's output entry as well.
static int
run_module_output_entry_unwraps_test(
	struct dataplane_ut *ut, struct yanet_shm *shm
) {
	return run_module_unwraps(ut, shm, "run-module-output", true);
}

// A worker out of range refuses the call with EINVAL, and the input ends
// in the round's drops.
static int
run_module_unknown_worker_drops_input_test(
	struct dataplane_ut *ut, struct yanet_shm *shm
) {
	struct run_module_env env;
	TEST_ASSERT_SUCCESS(
		run_module_env_new(shm, "run-module-worker", false, &env),
		"the stage must be published"
	);

	size_t frame_len = 0;
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		build_gre_packet(ut, &frame_len, &packet), "build failed"
	);
	struct packet_list input;
	packet_list_init(&input);
	packet_list_add(&input, packet);
	struct dataplane_ut_round_result result;
	TEST_ASSERT_EQUAL(
		(long
		)dataplane_ut_run_module(ut, 1, env.decap, &input, &result),
		(long)-EINVAL,
		"a worker out of range must be refused"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&input),
		0L,
		"a refused call must drain the input too"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&result.output),
		0L,
		"a refused call must output nothing"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&result.drop),
		1L,
		"the input of a refused call must be the round's drops"
	);
	dataplane_ut_round_result_free(&result);

	run_module_env_free(&env);
	return TEST_SUCCESS;
}

// A module no chain carries is refused with ENOENT, the input ending in
// the drops as well.
static int
run_module_unpublished_drops_input_test(
	struct dataplane_ut *ut, struct yanet_shm *shm
) {
	struct run_module_env env;
	TEST_ASSERT_SUCCESS(
		run_module_env_new(shm, "run-module-unpublished", false, &env),
		"the stage must be published"
	);
	// A config of the same agent that no chain carries.
	yanet_error *err = NULL;
	struct cp_module *idle =
		decap_module_of_every_ipv4_destination(env.agent, "idle", &err);
	TEST_ASSERT_NOT_NULL(idle, "the idle module is built");

	size_t frame_len = 0;
	struct packet *packet = NULL;
	TEST_ASSERT_SUCCESS(
		build_gre_packet(ut, &frame_len, &packet), "build failed"
	);
	struct packet_list input;
	packet_list_init(&input);
	packet_list_add(&input, packet);
	struct dataplane_ut_round_result result;
	TEST_ASSERT_EQUAL(
		(long)dataplane_ut_run_module(ut, 0, idle, &input, &result),
		(long)-ENOENT,
		"a module no chain carries must be refused"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&result.drop),
		1L,
		"the input of a refused call must be the round's drops"
	);
	TEST_ASSERT_EQUAL(
		(long)packet_list_count(&result.output),
		0L,
		"a refused call must output nothing"
	);
	dataplane_ut_round_result_free(&result);

	run_module_env_free(&env);
	return TEST_SUCCESS;
}

// The environment of a scenario on a dataplane of its own: a decap module
// and a plain device loaded, released with the environment.
struct run_module_harness {
	struct dataplane_ut *ut;
	struct yanet_shm *shm;
};

// Bring a dataplane up for a scenario: one worker, one device entry and
// the decap module behind it.
static struct run_module_harness *
run_module_harness_new(void) {
	const char *port_names[] = {"dev0"};
	const char *module_names[] = {"decap"};
	const char *devs_to_load[] = {"plain"};
	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = module_names,
		.module_count = 1,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
	};
	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	if (ut == NULL) {
		return NULL;
	}
	struct run_module_harness *harness = calloc(1, sizeof(*harness));
	if (harness == NULL) {
		dataplane_ut_free(ut);
		return NULL;
	}
	harness->ut = ut;
	harness->shm = dataplane_ut_shm(ut);
	if (harness->shm == NULL) {
		free(harness);
		dataplane_ut_free(ut);
		return NULL;
	}
	return harness;
}

// Bring the dataplane of a scenario down.
static void
run_module_harness_free(struct run_module_harness *harness) {
	dataplane_ut_free(harness->ut);
	free(harness);
}

// Run one scenario on a dataplane of its own; the scenario returns
// TEST_SUCCESS or a failure.
static int
run_module_scenario(int (*scenario)(struct dataplane_ut *, struct yanet_shm *)
) {
	struct run_module_harness *harness = run_module_harness_new();
	if (harness == NULL) {
		fprintf(stderr, "the dataplane did not come up\n");
		return TEST_FAILED;
	}
	int res = scenario(harness->ut, harness->shm);
	run_module_harness_free(harness);
	return res;
}

int
main(void) {
	log_enable_name("debug");

	int res = run_module_scenario(run_module_input_entry_unwraps_test);
	if (res == TEST_SUCCESS) {
		res = run_module_scenario(run_module_output_entry_unwraps_test);
	}
	if (res == TEST_SUCCESS) {
		res = run_module_scenario(
			run_module_unknown_worker_drops_input_test
		);
	}
	if (res == TEST_SUCCESS) {
		res = run_module_scenario(
			run_module_unpublished_drops_input_test
		);
	}

	return res == TEST_SUCCESS ? 0 : 1;
}
