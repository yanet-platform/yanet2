/*
 * The scheduler's device-entry deadline rules.
 *
 * Every entry of a generation is armed at zero when it applies. Any
 * invocation of an entry, by packets or by its deadline, consumes the
 * deadline, and the module running in it sees that entry as executing.
 * An arm only lowers the entry's deadline and the context's earliest one.
 * Rounds skip idle entries without an arrived deadline, the due sweep
 * moves exactly the entries whose deadline arrived onto the ready list
 * without consuming it and recomputes the earliest deadline, and a packet
 * wakes an idle entry. An entry that is not ready is listed only while it
 * has a deadline, and entries due together become ready in the order they
 * were armed. The entries are armed directly, as their handlers arm them,
 * and the blackhole module's handler is replaced by one that logs the
 * entry it runs in and passes its packets on.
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
#include "lib/dataplane/pipeline/schedule.h"
#include "lib/dataplane/worker/pipeline_round.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/dataplane_ut/stages.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <errno.h>
#include <stdint.h>
#include <stdio.h>

#include <rte_mbuf.h>

#define ENTRY_DEADLINE_TEST_MEMORY_LIMIT (8u * 1024u * 1024u)

// The time, in nanoseconds, the scenario starts at.
#define ENTRY_DEADLINE_TEST_NOW 1000000000ull

// An Ethernet frame of an IPv4 UDP datagram without payload, which the
// dataplane parses.
static const uint8_t entry_deadline_test_frame[] = {
	0x02, 0, 0,   0,  0,   0x01, 0x02, 0,	 0,  0,	 0, 0x02, 0x08, 0x00,
	0x45, 0, 0,   28, 0,   0,    0,	   0,	 64, 17, 0, 0,	  192,	0,
	2,    1, 198, 51, 100, 1,    0x30, 0x39, 0,  53, 0, 8,	  0,	0,
};

// One call of the logging handler: the module context it ran in and the
// entry the generation context named as executing.
struct entry_deadline_call {
	struct module_ectx *module_ectx;
	struct device_entry_ectx *entry;
};

// The calls the logging handler made since the scenario last took them.
static struct {
	struct entry_deadline_call calls[16];
	size_t count;
} entry_deadline_log;

// Logs the call and passes every packet on.
static void
entry_deadline_handler(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	if (entry_deadline_log.count < 16) {
		entry_deadline_log.calls[entry_deadline_log.count] =
			(struct entry_deadline_call){
				.module_ectx = module_ectx,
				.entry = module_ectx_current_entry(module_ectx),
			};
	}
	++entry_deadline_log.count;
	packet_front_pass(packet_front);
}

// Returns how many calls the handler made since the last take and forgets
// them, keeping the first in *first when it is not NULL.
static size_t
entry_deadline_take(struct entry_deadline_call *first) {
	size_t count = entry_deadline_log.count;
	if (first != NULL && count > 0) {
		*first = entry_deadline_log.calls[0];
	}
	entry_deadline_log.count = 0;
	return count;
}

// Publishes the blackhole module probe, with its handler replaced by the
// logging one, on the input of device dev0, whose output pipeline is
// empty.
static int
entry_deadline_publish(struct dataplane_ut *ut) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		dataplane_ut_shm(ut),
		0,
		"entry-deadline",
		ENTRY_DEADLINE_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	// The contexts copy the handler when the generation builds them.
	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		dp_config_lookup_module(dp_config, "blackhole", &idx),
		"the blackhole module is not loaded"
	);
	struct dp_module *dp_modules = ADDR_OF(&dp_config->dp_modules);
	dp_modules[idx].handler = entry_deadline_handler;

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

	const char *const types[] = {"blackhole"};
	const char *const names[] = {"probe"};
	struct cp_chain_config *chain =
		cp_chain_config_create("chain", 1, types, names);
	TEST_ASSERT_NOT_NULL(chain, "chain_config_create failed");
	struct cp_function_config *function =
		cp_function_config_create("function", 1);
	TEST_ASSERT_NOT_NULL(function, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 0, chain, 1),
		"set_chain failed"
	);
	struct cp_function_config *functions[] = {function};
	int rc = cp_config_update_functions(
		dp_config, cp_config, 1, functions, &err
	);
	cp_function_config_free(function);
	TEST_ASSERT_SUCCESS(rc, "update_functions failed");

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

// Runs a full round on the worker at the time, of the frame or of nothing.
static int
entry_deadline_round(struct dataplane_ut *ut, uint64_t now, bool frame) {
	dataplane_ut_set_time_ns(ut, now);
	struct packet_list input;
	packet_list_init(&input);
	if (frame) {
		struct packet *packet;
		TEST_ASSERT_SUCCESS(
			dataplane_ut_frame_packet(
				ut,
				entry_deadline_test_frame,
				sizeof(entry_deadline_test_frame),
				&packet
			),
			"the round input was not built"
		);
		packet_list_add(&input, packet);
	}
	const uint16_t devices[] = {0};
	struct dataplane_ut_round_result result;
	int rc = dataplane_ut_run(ut, 0, devices, &input, &result);
	dataplane_ut_round_result_free(ut, &result);
	return rc;
}

// Runs the input entry of dev0 on the frame in the round the worker has
// open.
static int
entry_deadline_stage(struct dataplane_ut *ut, bool chained) {
	struct packet_list input;
	packet_list_init(&input);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_stage_input_append(
			&input,
			entry_deadline_test_frame,
			sizeof(entry_deadline_test_frame)
		),
		"the stage input was not built"
	);
	if (chained) {
		struct rte_mbuf *tail = dataplane_ut_alloc_mbuf(ut);
		TEST_ASSERT_NOT_NULL(tail, "stage tail allocation");
		TEST_ASSERT_NOT_NULL(rte_pktmbuf_append(tail, 1), "tail byte");
		TEST_ASSERT_SUCCESS(
			rte_pktmbuf_chain(input.first->mbuf, tail),
			"chain stage input"
		);
	}
	struct dataplane_ut_stage stage = {.worker_idx = 0};
	struct dataplane_ut_round_result result;
	int rc = dataplane_ut_run_stage(ut, &stage, &input, &result);
	if (chained) {
		TEST_ASSERT_EQUAL(
			rc, -EINVAL, "accepted a chained stage input"
		);
		TEST_ASSERT_NULL(input.first, "stage did not drain input");
		TEST_ASSERT_NULL(result.output.first, "output on refusal");
		TEST_ASSERT_NULL(result.drop.first, "drop on refusal");
		TEST_ASSERT_EQUAL(
			dataplane_ut_mempool_outstanding(ut),
			0,
			"stage tail leak"
		);
		return TEST_SUCCESS;
	}
	dataplane_ut_round_result_free(ut, &result);
	TEST_ASSERT_SUCCESS(rc, "the stage failed");
	return TEST_SUCCESS;
}

// Opens a round on the worker at the time and runs its due sweep alone.
static int
entry_deadline_sweep(
	struct dataplane_ut *ut, struct config_gen_ectx *context, uint64_t now
) {
	dataplane_ut_set_time_ns(ut, now);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_begin_round(ut, 0), "the round did not open"
	);
	worker_pipeline_round_arm_due(context, now);
	return TEST_SUCCESS;
}

// Whether the list holds the entries, in this order and linked both ways,
// and no other.
static bool
entry_deadline_listed(
	struct rlist *list,
	struct device_entry_ectx *const entries[],
	size_t count
) {
	struct rlist *last = list;
	for (size_t idx = 0; idx < count; ++idx) {
		struct rlist *node = &entries[idx]->schedule_node;
		if (last->next != node || node->prev != last) {
			return false;
		}
		last = node;
	}
	return last->next == list && list->prev == last;
}

// Verifies every deadline rule of the scheduler on the published
// generation, in one sequence over the two entries of dev0.
static int
run_entry_deadline_test(struct dataplane_ut *ut) {
	const uint64_t now = ENTRY_DEADLINE_TEST_NOW;
	if (entry_deadline_publish(ut) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	dataplane_ut_set_time_ns(ut, now);
	TEST_ASSERT_SUCCESS(
		dataplane_ut_begin_round(ut, 0), "the round did not open"
	);
	struct config_gen_ectx *context =
		(struct config_gen_ectx *)dataplane_ut_worker_ectx(ut, 0);
	TEST_ASSERT(
		(uintptr_t)context == dataplane_ut_published_ectx(ut, 0),
		"the worker does not run the published generation"
	);
	struct device_ectx *device = config_gen_ectx_get_device(context, 0);
	TEST_ASSERT_NOT_NULL(device, "dev0 is not published");
	struct device_entry_ectx *input = device->abs_input_pipelines;
	struct device_entry_ectx *output = device->abs_output_pipelines;
	struct module_ectx *probe = input->abs_pipelines[0]
					    ->abs_functions[0]
					    ->abs_chains[0]
					    ->abs_modules[0];

	TEST_ASSERT(input->deadline_ns == 0, "the input entry is unarmed");
	TEST_ASSERT(output->deadline_ns == 0, "the output entry is unarmed");
	TEST_ASSERT(
		context->nearest_deadline_ns == 0,
		"the earliest deadline is not zero on apply"
	);
	struct device_entry_ectx *const both[] = {input, output};
	TEST_ASSERT(
		entry_deadline_listed(&context->armed_list, both, 2),
		"the entries are not listed in device order on apply"
	);

	// An invocation by a packet consumes the deadline, and the module sees
	// the entry it runs in.
	if (entry_deadline_stage(ut, false) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT(
		input->deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER,
		"an invocation does not consume the armed deadline"
	);
	struct entry_deadline_call call;
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(&call), 1L, "the stage runs the probe"
	);
	TEST_ASSERT(
		call.entry == input,
		"the module does not see the executing entry"
	);
	TEST_ASSERT(
		call.module_ectx == probe,
		"the module does not run in its own context"
	);
	TEST_ASSERT(
		context->current_entry == NULL,
		"an entry executes after the invocation"
	);
	TEST_ASSERT(
		entry_deadline_listed(&context->armed_list, &output, 1),
		"an entry without a deadline stays listed"
	);

	// From the never deadline an arm only lowers it, and lists the entry
	// once.
	device_entry_ectx_arm(context, input, now + 1000);
	device_entry_ectx_arm(context, input, now + 500);
	device_entry_ectx_arm(context, input, now + 900);
	TEST_ASSERT(
		input->deadline_ns == now + 500, "an arm raises the deadline"
	);
	struct device_entry_ectx *const rearmed[] = {output, input};
	TEST_ASSERT(
		entry_deadline_listed(&context->armed_list, rearmed, 2),
		"an armed entry is not listed once, behind the earlier one"
	);
	TEST_ASSERT(
		context->nearest_deadline_ns == 0,
		"an arm raises the earliest deadline"
	);

	// A round past every deadline runs both entries and arms none.
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 2000, false), "due round failed"
	);
	TEST_ASSERT(
		input->deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER,
		"a due invocation does not consume the lowered deadline"
	);
	TEST_ASSERT(
		output->deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER,
		"a due invocation does not consume the deadline of apply"
	);
	TEST_ASSERT(
		context->nearest_deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER,
		"the sweep does not recompute the earliest deadline"
	);
	TEST_ASSERT(
		rlist_empty(&context->armed_list),
		"a due invocation leaves its entry listed"
	);
	entry_deadline_take(NULL);

	// Rounds with no packets and no armed deadline skip the entry.
	for (int round = 0; round < 3; ++round) {
		TEST_ASSERT_SUCCESS(
			entry_deadline_round(ut, now + 2000, false),
			"idle round failed"
		);
	}
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(NULL),
		0L,
		"idle rounds invoke an unarmed entry"
	);

	// A round before an armed deadline neither invokes the entry nor
	// clears the earliest deadline.
	device_entry_ectx_arm(context, input, now + 3000);
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 2500, false),
		"early round failed"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(NULL),
		0L,
		"a later deadline invokes an idle entry early"
	);
	TEST_ASSERT(
		context->nearest_deadline_ns == now + 3000,
		"a later deadline is not the earliest"
	);

	// The sweep alone, before the deadline, moves nothing.
	if (entry_deadline_sweep(ut, context, now + 2500) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT(
		input->schedule_list == device_entry_schedule_armed,
		"a later deadline moves its entry"
	);
	TEST_ASSERT(
		context->nearest_deadline_ns == now + 3000,
		"a sweep before the deadline changes the earliest"
	);

	// At the deadline it moves the due entry alone, keeping its deadline.
	if (entry_deadline_sweep(ut, context, now + 3000) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT(
		input->schedule_list == device_entry_schedule_ready,
		"a due deadline does not make its entry ready"
	);
	TEST_ASSERT(
		input->deadline_ns == now + 3000,
		"the sweep consumes the deadline"
	);
	TEST_ASSERT(
		output->schedule_list == device_entry_schedule_idle,
		"an entry without an arm moves"
	);
	TEST_ASSERT(
		context->nearest_deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER,
		"the sweep does not recompute the earliest deadline"
	);

	// Refusal must leave the ready entry for the next stage.
	TEST_ASSERT_SUCCESS(entry_deadline_stage(ut, true), "stage refusal");
	TEST_ASSERT(
		input->schedule_list == device_entry_schedule_ready &&
			input->deadline_ns == now + 3000,
		"refusal consumed the ready entry"
	);
	TEST_ASSERT_EQUAL(entry_deadline_take(NULL), 0, "probe ran on refusal");

	// A stage runs the ready entry once and consumes its deadline.
	if (entry_deadline_stage(ut, false) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT(
		input->deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER,
		"the invocation does not consume the deadline"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(&call),
		1L,
		"the ready entry runs once"
	);
	TEST_ASSERT(call.entry == input, "another entry runs");

	// A packet wakes an idle entry without an armed deadline.
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 3000, true), "wake round failed"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(&call),
		1L,
		"a packet does not wake an idle entry"
	);
	TEST_ASSERT(call.entry == input, "another entry runs");

	// Entries due together become ready in the order they were armed,
	// whichever deadline is earlier.
	device_entry_ectx_arm(context, input, now + 5000);
	device_entry_ectx_arm(context, output, now + 4000);
	if (entry_deadline_sweep(ut, context, now + 5000) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	TEST_ASSERT(
		entry_deadline_listed(&context->ready_list, both, 2),
		"the due entries are not ready in the order they were armed"
	);

	// An arm leaves a ready entry where it is.
	device_entry_ectx_arm(context, input, now + 3500);
	TEST_ASSERT(
		entry_deadline_listed(&context->ready_list, both, 2) &&
			rlist_empty(&context->armed_list),
		"an arm moves a ready entry"
	);
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 5000, false),
		"round of the ready entries failed"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(NULL),
		1L,
		"a ready entry does not run once"
	);

	// A packet that wakes an idle entry leaves an armed one listed.
	device_entry_ectx_arm(context, output, now + 9000);
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 5000, true),
		"wake round beside an armed entry failed"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(NULL),
		1L,
		"the packet does not run its entry once"
	);
	TEST_ASSERT(
		entry_deadline_listed(&context->armed_list, &output, 1),
		"waking an idle entry changes the armed list"
	);

	// A packet that wakes an armed entry early consumes its deadline.
	device_entry_ectx_arm(context, input, now + 8000);
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 5000, true),
		"early wake round failed"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(NULL),
		1L,
		"the packet does not run the armed entry once"
	);
	TEST_ASSERT(
		input->deadline_ns == DEVICE_ENTRY_DEADLINE_NEVER &&
			entry_deadline_listed(&context->armed_list, &output, 1),
		"an early wake leaves its entry armed"
	);
	TEST_ASSERT_SUCCESS(
		entry_deadline_round(ut, now + 8000, false),
		"round at the consumed deadline failed"
	);
	TEST_ASSERT_EQUAL(
		(long)entry_deadline_take(NULL),
		0L,
		"a consumed deadline runs its entry"
	);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("warn");

	const char *devices[] = {"dev0"};
	const char *modules[] = {"blackhole"};
	struct dataplane_ut_config config = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = devices,
		.device_count = 1,
		.modules = modules,
		.module_count = 1,
	};
	struct dataplane_ut *ut = dataplane_ut_new(&config);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}
	int res = run_entry_deadline_test(ut);
	dataplane_ut_free(ut);
	return res == TEST_SUCCESS ? 0 : 1;
}
