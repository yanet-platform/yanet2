/*
 * The active counters of an item share a line.
 *
 * A module counts the packets it receives, transmits, drops and
 * reschedules; a pipeline and a function count the packets that enter,
 * leave, drop and get rescheduled. A packet of an item touches these
 * counters and a line holds exactly four counters of two values: the
 * registries register them first among the counters of their size, and
 * the pool of that size starts at a line. The six counters of a device
 * entry stand in a row behind the one handle its context keeps, each
 * where the configuration of the entry places it, and on one page of the
 * storage: the pool never starts where a row would run past the page.
 * The test publishes a
 * device whose input entry takes two pipelines, one of them running a
 * function of two chains and a function of one, and checks the contexts
 * of every worker, entry by entry.
 */

#include "api/agent.h"

#include "common/memory_address.h"
#include "common/numutils.h"
#include "common/test_assert.h"

#include "lib/counters/counters.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_device.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/controlplane/tests/bare_module.h"

#include "lib/dataplane/pipeline/econtext.h"

#include "lib/dataplane_ut/dataplane_ut.h"

#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <stdint.h>
#include <stdio.h>

#define LINE_TEST_MEMORY_LIMIT (8u * 1024u * 1024u)
#define LINE_TEST_WORKER_COUNT 2
// The size of a cache line, the unit the counter pools are placed by.
#define LINE_TEST_LINE_SIZE 64u
// The counters a packet of an item touches.
#define LINE_TEST_ACTIVE_COUNTERS 4
// The values a counter of a device entry counts: packets and bytes.
#define LINE_TEST_ENTRY_COUNTER_SIZE 2u
// The first of the two pages among sixty-four where the two rows of a
// device would run past the page did their pool start at the page's own
// line.
#define LINE_TEST_LATE_PAGE 62u
// The size of the blocks a request smaller than a page splits in place
// of the parked page.
#define LINE_TEST_GUARD_SIZE 2048u
#define LINE_TEST_GUARD_COUNT 2u

// The items whose counters the check walked.
struct line_test_count {
	uint64_t pipelines;
	uint64_t functions;
	uint64_t modules;
	uint64_t entries;
};

// Verifies that the active counters stand on one line and that the first
// of them starts it.
static int
line_test_check(const char *item, struct counter_value_handle **counters) {
	uintptr_t line = 0;
	for (size_t idx = 0; idx < LINE_TEST_ACTIVE_COUNTERS; ++idx) {
		TEST_ASSERT_NOT_NULL(
			counters[idx], "a counter of %s is not resolved", item
		);
		uintptr_t at = (uintptr_t)counters[idx];
		if (idx == 0) {
			TEST_ASSERT(
				at % LINE_TEST_LINE_SIZE == 0,
				"the first counter of %s does not start a line",
				item
			);
			line = at / LINE_TEST_LINE_SIZE;
			continue;
		}
		TEST_ASSERT(
			at / LINE_TEST_LINE_SIZE == line,
			"counter %zu of %s stands on another line",
			idx,
			item
		);
	}
	return TEST_SUCCESS;
}

// Verifies the active counters of a module context.
static int
line_test_check_module(struct module_ectx *module_ectx) {
	struct counter_value_handle *counters[] = {
		module_ectx->rx_counter,
		module_ectx->tx_counter,
		module_ectx->drop_counter,
		module_ectx->reschedule_counter,
	};
	return line_test_check("a module", counters);
}

// Verifies the active counters of a function context and of the modules
// of each of its chains.
static int
line_test_check_function(
	struct function_ectx *function_ectx, struct line_test_count *count
) {
	struct counter_value_handle *counters[] = {
		function_ectx->abs_counter_packet_in,
		function_ectx->abs_counter_packet_out,
		function_ectx->abs_counter_packet_drop,
		function_ectx->abs_counter_packet_reschedule,
	};
	TEST_ASSERT_SUCCESS(
		line_test_check("a function", counters),
		"the counters of a function do not share a line"
	);
	count->functions++;

	struct chain_ectx **chain_ptrs =
		function_ectx_chain_slots(function_ectx);
	for (uint64_t chain_idx = 0; chain_idx < function_ectx->chain_count;
	     ++chain_idx) {
		struct chain_ectx *chain_ectx = ADDR_OF(chain_ptrs + chain_idx);
		TEST_ASSERT_NOT_NULL(chain_ectx, "a chain has no context");
		if (chain_ectx->length == 1) {
			// The chain of one module keeps it in the context
			// itself: no array stands in the way of the line the
			// module is read from.
			TEST_ASSERT_NULL(
				ADDR_OF(&chain_ectx->module_ptrs),
				"a chain of one module takes no module array"
			);
			TEST_ASSERT(
				chain_ectx->abs_module ==
					ADDR_OF(&chain_ectx->module),
				"the module sits in the chain context itself"
			);
			TEST_ASSERT(
				chain_ectx->abs_modules ==
					&chain_ectx->abs_module,
				"the single address stands in for the array"
			);
		}
		struct module_ectx **module_slots =
			chain_ectx_module_slots(chain_ectx);
		for (uint64_t module_idx = 0; module_idx < chain_ectx->length;
		     ++module_idx) {
			struct module_ectx *module_ectx =
				ADDR_OF(module_slots + module_idx);
			TEST_ASSERT_NOT_NULL(
				module_ectx, "a module has no context"
			);
			TEST_ASSERT_SUCCESS(
				line_test_check_module(module_ectx),
				"the counters of a module do not share a line"
			);
			count->modules++;
		}
	}
	return TEST_SUCCESS;
}

// Verifies the active counters of a pipeline context and of the functions
// it runs.
static int
line_test_check_pipeline(
	struct pipeline_ectx *pipeline_ectx, struct line_test_count *count
) {
	struct counter_value_handle *counters[] = {
		pipeline_ectx->abs_counter_packet_in,
		pipeline_ectx->abs_counter_packet_out,
		pipeline_ectx->abs_counter_packet_drop,
		pipeline_ectx->abs_counter_packet_reschedule,
	};
	TEST_ASSERT_SUCCESS(
		line_test_check("a pipeline", counters),
		"the counters of a pipeline do not share a line"
	);
	count->pipelines++;

	struct function_ectx **function_slots =
		pipeline_ectx_function_slots(pipeline_ectx);
	for (uint64_t func_idx = 0; func_idx < pipeline_ectx->length;
	     ++func_idx) {
		struct function_ectx *function_ectx =
			ADDR_OF(function_slots + func_idx);
		TEST_ASSERT_NOT_NULL(
			function_ectx, "a function has no context"
		);
		TEST_ASSERT_SUCCESS(
			line_test_check_function(function_ectx, count),
			"function %lu of a pipeline",
			(unsigned long)func_idx
		);
	}
	return TEST_SUCCESS;
}

// Verifies that the six counters of a device entry stand in a row from the
// one handle its context keeps: each is where the configuration of the
// entry places its counter.
static int
line_test_check_entry(
	struct device_ectx *device_ectx,
	struct device_entry_ectx *entry,
	int output
) {
	struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);
	const struct cp_device_entry *cp_entry =
		ADDR_OF(output ? &cp_device->output_pipelines
			       : &cp_device->input_pipelines);
	const uint64_t counters[] = {
		cp_entry->counter_packet_rx,
		cp_entry->counter_packet_entry,
		cp_entry->counter_packet_tx,
		cp_entry->counter_packet_drop,
		cp_entry->counter_packet_recirc_drop,
		cp_entry->counter_packet_reschedule,
	};
	struct counter_storage *counter_storage =
		ADDR_OF(&device_ectx->counter_storage);

	TEST_ASSERT_NOT_NULL(entry->counter_packet, "an entry has no counter");
	for (uint64_t idx = 0; idx < sizeof(counters) / sizeof(counters[0]);
	     ++idx) {
		TEST_ASSERT_EQUAL(
			(uintptr_t)counter_get_value_handle(
				counters[idx], counter_storage
			),
			(uintptr_t)device_entry_ectx_counter(
				entry, (enum device_entry_counter)idx
			),
			"counter %lu of an entry is not where its row puts it",
			(unsigned long)idx
		);
	}
	return TEST_SUCCESS;
}

// Verifies the active counters of every context of one worker, on both
// entries of every device, and counts the items.
static int
line_test_check_worker(
	struct config_gen_ectx *ectx, struct line_test_count *count
) {
	struct device_ectx **device_ptrs = ADDR_OF(&ectx->device_ptrs);
	for (uint64_t dev_idx = 0; dev_idx < ectx->device_count; ++dev_idx) {
		struct device_ectx *device_ectx =
			ADDR_OF(device_ptrs + dev_idx);
		// The slots past the devices of the dataplane hold no context.
		if (device_ectx == NULL) {
			continue;
		}
		for (uint64_t direction = 0; direction < 2; ++direction) {
			struct device_entry_ectx *entry = ADDR_OF(
				direction ? &device_ectx->output_pipelines
					  : &device_ectx->input_pipelines
			);
			TEST_ASSERT_NOT_NULL(entry, "a device has no entry");
			TEST_ASSERT_SUCCESS(
				line_test_check_entry(
					device_ectx, entry, direction
				),
				"the counters of an entry do not stand in a row"
			);
			count->entries++;
			struct pipeline_ectx **pipeline_ptrs =
				device_entry_ectx_pipeline_slots(entry);
			for (uint64_t pipe_idx = 0;
			     pipe_idx < entry->pipeline_count;
			     ++pipe_idx) {
				struct pipeline_ectx *pipeline_ectx =
					ADDR_OF(pipeline_ptrs + pipe_idx);
				TEST_ASSERT_NOT_NULL(
					pipeline_ectx,
					"a pipeline has no context"
				);
				TEST_ASSERT_SUCCESS(
					line_test_check_pipeline(
						pipeline_ectx, count
					),
					"pipeline %lu of an entry",
					(unsigned long)pipe_idx
				);
			}
		}
	}
	return TEST_SUCCESS;
}

// Publishes the module probe, the functions pair and single, the
// pipelines input, idle and output, and the device dev0: its input entry
// takes input and idle, and its output entry takes output.
static int
line_test_publish(struct agent *agent) {
	yanet_error *err = NULL;
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	struct cp_module *module =
		bare_module_new(agent, "blackhole", "probe", &err);
	TEST_ASSERT_NOT_NULL(module, "module new failed");
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const types[] = {"blackhole"};
	const char *const names[] = {"probe"};
	struct cp_chain_config *first =
		cp_chain_config_create("first", 1, types, names);
	TEST_ASSERT_NOT_NULL(first, "chain_config_create failed");
	struct cp_chain_config *second =
		cp_chain_config_create("second", 1, types, names);
	TEST_ASSERT_NOT_NULL(second, "chain_config_create failed");
	struct cp_chain_config *alone =
		cp_chain_config_create("alone", 1, types, names);
	TEST_ASSERT_NOT_NULL(alone, "chain_config_create failed");
	struct cp_function_config *pair = cp_function_config_create("pair", 2);
	TEST_ASSERT_NOT_NULL(pair, "function_config_create failed");
	struct cp_function_config *single =
		cp_function_config_create("single", 1);
	TEST_ASSERT_NOT_NULL(single, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(pair, 0, first, 3),
		"set_chain failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(pair, 1, second, 1),
		"set_chain failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(single, 0, alone, 1),
		"set_chain failed"
	);
	struct cp_function_config *functions[] = {pair, single};
	int rc = cp_config_update_functions(
		dp_config, cp_config, 2, functions, &err
	);
	cp_function_config_free(pair);
	cp_function_config_free(single);
	TEST_ASSERT_SUCCESS(
		rc,
		"update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_pipeline_config *input =
		cp_pipeline_config_create("input", 2);
	TEST_ASSERT_NOT_NULL(input, "pipeline_config_create failed");
	struct cp_pipeline_config *idle = cp_pipeline_config_create("idle", 0);
	TEST_ASSERT_NOT_NULL(idle, "pipeline_config_create failed");
	struct cp_pipeline_config *output =
		cp_pipeline_config_create("output", 0);
	TEST_ASSERT_NOT_NULL(output, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(input, 0, "pair"),
		"set_function failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(input, 1, "single"),
		"set_function failed"
	);
	struct cp_pipeline_config *pipelines[] = {input, idle, output};
	rc = cp_config_update_pipelines(
		dp_config, cp_config, 3, pipelines, &err
	);
	cp_pipeline_config_free(input);
	cp_pipeline_config_free(idle);
	cp_pipeline_config_free(output);
	TEST_ASSERT_SUCCESS(
		rc,
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const struct bare_device_pipeline input_pipelines[] = {
		{.name = "input", .weight = 2},
		{.name = "idle", .weight = 1},
	};
	const struct bare_device_pipeline output_pipelines[] = {
		{.name = "output", .weight = 1},
	};
	struct bare_device_config config = {
		.type = "plain",
		.name = "dev0",
		.input_pipelines = input_pipelines,
		.input_count = 2,
		.output_pipelines = output_pipelines,
		.output_count = 1,
	};
	struct cp_device *device = bare_device_new(agent, &config, &err);
	TEST_ASSERT_NOT_NULL(device, "device new failed");
	struct cp_device *devices[] = {device};
	TEST_ASSERT_SUCCESS(
		cp_config_update_devices(
			dp_config, cp_config, 1, devices, &err
		),
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	return TEST_SUCCESS;
}

// Keeps counter pages of the zone taken until one of the given number
// among sixty-four comes, then gives that page back with two smaller
// blocks in front of it, so that the next page the zone hands out is it
// and a request smaller than a page splits a block instead.
//
// Returns the page, or NULL when the zone runs out of pages first.
static struct counter_storage_page *
line_test_park_page(struct cp_config *cp_config, uint64_t number) {
	struct memory_context *context =
		&cp_config->counter_storage_memory_context;
	struct counter_storage_page *parked = NULL;
	for (;;) {
		struct counter_storage_page *page =
			(struct counter_storage_page *)memory_balloc(
				context, COUNTER_STORAGE_PAGE_SIZE
			);
		if (page == NULL) {
			return NULL;
		}
		if ((uintptr_t)page / COUNTER_STORAGE_PAGE_SIZE % 64 ==
		    number) {
			parked = page;
			break;
		}
	}

	void *guards[LINE_TEST_GUARD_COUNT];
	for (size_t idx = 0; idx < LINE_TEST_GUARD_COUNT; ++idx) {
		guards[idx] = memory_balloc(context, LINE_TEST_GUARD_SIZE);
		if (guards[idx] == NULL) {
			return NULL;
		}
	}
	memory_bfree(context, parked, COUNTER_STORAGE_PAGE_SIZE);
	for (size_t idx = 0; idx < LINE_TEST_GUARD_COUNT; ++idx) {
		memory_bfree(context, guards[idx], LINE_TEST_GUARD_SIZE);
	}
	return parked;
}

// Publishes a plain device of the name, without pipelines.
static int
line_test_publish_idle_device(struct agent *agent, const char *name) {
	yanet_error *err = NULL;
	struct bare_device_config config = {
		.type = "plain",
		.name = name,
	};
	struct cp_device *device = bare_device_new(agent, &config, &err);
	TEST_ASSERT_NOT_NULL(device, "device new failed");
	struct cp_device *devices[] = {device};
	TEST_ASSERT_SUCCESS(
		cp_config_update_devices(
			agent_dp_config(agent),
			ADDR_OF(&agent->cp_config),
			1,
			devices,
			&err
		),
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	return TEST_SUCCESS;
}

// Verifies that the six counters of each entry of the device whose
// storage took the parked page stand in a row on that page.
static int
line_test_check_late_page(
	struct dataplane_ut *ut, struct agent *agent, uint64_t number
) {
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct counter_storage_page *parked =
		line_test_park_page(cp_config, number);
	TEST_ASSERT_NOT_NULL(parked, "the zone ran out of pages");

	char name[CP_DEVICE_NAME_LEN];
	snprintf(name, sizeof(name), "late%lu", (unsigned long)number);
	TEST_ASSERT_SUCCESS(
		line_test_publish_idle_device(agent, name),
		"publishing the device of page %lu failed",
		(unsigned long)number
	);

	struct config_gen_ectx *ectx =
		(struct config_gen_ectx *)dataplane_ut_worker_ectx(ut, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 has no context");
	struct device_ectx **device_ptrs = ADDR_OF(&ectx->device_ptrs);
	struct device_ectx *late = NULL;
	for (uint64_t idx = 0; idx < ectx->device_count; ++idx) {
		struct device_ectx *device_ectx = ADDR_OF(device_ptrs + idx);
		if (device_ectx == NULL) {
			continue;
		}
		struct counter_storage *storage =
			ADDR_OF(&device_ectx->counter_storage);
		struct counter_storage_block **blocks = ADDR_OF(
			&storage->pools
				 [uint64_log_up(LINE_TEST_ENTRY_COUNTER_SIZE)]
					 .blocks
		);
		if (blocks == NULL) {
			continue;
		}
		const struct counter_storage_block *first = ADDR_OF(blocks);
		if (ADDR_OF(&first->pages) == parked) {
			late = device_ectx;
		}
	}
	TEST_ASSERT_NOT_NULL(
		late, "no device of the worker took the parked page"
	);
	TEST_ASSERT_SUCCESS(
		line_test_check_entry(late, ADDR_OF(&late->input_pipelines), 0),
		"the input row of the device on page %lu among sixty-four",
		(unsigned long)number
	);
	TEST_ASSERT_SUCCESS(
		line_test_check_entry(
			late, ADDR_OF(&late->output_pipelines), 1
		),
		"the output row of the device on page %lu among sixty-four",
		(unsigned long)number
	);
	return TEST_SUCCESS;
}

// Attaches an agent, publishes the configuration and verifies the
// contexts of every worker.
static int
run_line_test(struct dataplane_ut *ut) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		dataplane_ut_shm(ut),
		0,
		"counter-line",
		LINE_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(
		agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	// A device published onto a page where its rows would run past the
	// page's end keeps them on the page.
	for (uint64_t number = LINE_TEST_LATE_PAGE; number < 64; ++number) {
		TEST_ASSERT_SUCCESS(
			line_test_check_late_page(ut, agent, number),
			"the row of an entry on page %lu among sixty-four",
			(unsigned long)number
		);
	}

	TEST_ASSERT_SUCCESS(line_test_publish(agent), "publishing failed");

	struct line_test_count count = {0};
	for (size_t worker_idx = 0; worker_idx < LINE_TEST_WORKER_COUNT;
	     ++worker_idx) {
		struct config_gen_ectx *ectx = (struct config_gen_ectx *)
			dataplane_ut_worker_ectx(ut, worker_idx);
		TEST_ASSERT_NOT_NULL(ectx, "a worker has no context");
		TEST_ASSERT_SUCCESS(
			line_test_check_worker(ectx, &count),
			"the contexts of worker %zu",
			worker_idx
		);
	}

	// Each worker runs the pipelines input, idle and output. The
	// pipeline input runs the functions pair and single, whose three
	// chains run the module probe.
	TEST_ASSERT_EQUAL(
		count.pipelines,
		LINE_TEST_WORKER_COUNT * 3,
		"the pipelines checked"
	);
	TEST_ASSERT_EQUAL(
		count.functions,
		LINE_TEST_WORKER_COUNT * 2,
		"the functions checked"
	);
	TEST_ASSERT_EQUAL(
		count.modules, LINE_TEST_WORKER_COUNT * 3, "the modules checked"
	);
	// Each worker runs the input and the output entry of the device and
	// of the two devices of the late pages.
	TEST_ASSERT_EQUAL(
		count.entries,
		LINE_TEST_WORKER_COUNT * 2 * 3,
		"the entries checked"
	);

	return TEST_SUCCESS;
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
		.worker_count = LINE_TEST_WORKER_COUNT,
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
	int res = run_line_test(ut);
	dataplane_ut_free(ut);
	return res == TEST_SUCCESS ? 0 : 1;
}
