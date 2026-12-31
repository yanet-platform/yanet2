// Per-worker execution-context commit handler: the pass that derives a
// context's absolute addresses also fills each module's private buffer
// through its registered hook.
//
// Pins the invocation contract through the real build and delivery
// paths: a hook runs once per module execution context per generation,
// sees its own context, module config and allocated buffer, and does not
// repeat on a later assignment pass. A module declaring no buffer size
// gets none allocated, and a module declaring a size without a hook gets
// its buffer allocated and absolutized but no call.
//
// The same delivery pass decides where a parent of one child keeps it:
// an entry of one pipeline, a pipeline of one function and a function of
// one chain hold the child in their own context and still walk it as an
// array of one.
//
// A generation retired by a device update returns every pointer array
// its contexts of several children took, and their selection maps hold the
// weights divided by their common divisor.
//
// An entry with a single way through it keeps its module calls prepared.

#include <errno.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>

#include "api/agent.h"
#include "common/memory.h"
#include "common/memory_address.h"
#include "common/test_assert.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/controlplane/tests/bare_module.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"

#define PREPARE_TEST_MEMORY_LIMIT (8u * 1024u * 1024u)
#define PREPARE_TEST_BUFFER_SIZE 64

// Recorded invocations of the counting hook; the registry is large
// enough for every call the scenarios can produce.
#define PREPARE_TEST_MAX_CALLS 16
struct prepare_test_call {
	struct module_ectx *module_ectx;
	struct cp_module *cp_module;
	void *buffer;
};
static struct prepare_test_call prepare_test_calls[PREPARE_TEST_MAX_CALLS];
static uint64_t prepare_test_call_count;

// Counts hook invocations, capturing the context, module config and
// derived buffer each call observed.
static int
prepare_test_count(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	if (prepare_test_call_count < PREPARE_TEST_MAX_CALLS) {
		prepare_test_calls[prepare_test_call_count] =
			(struct prepare_test_call){
				.module_ectx = module_ectx,
				.cp_module = cp_module,
				.buffer = module_ectx->abs_module_prepared,
			};
	}
	++prepare_test_call_count;
	return 0;
}

// Overrides a loaded module's hooks and buffer size, standing in for
// what a module constructor declares at load time.
//
// The module's own commit hook goes, because it reads a configuration that
// the bare modules of this test do not carry.
static int
prepare_test_patch_module(
	struct dp_config *dp_config,
	const char *name,
	module_commit_ectx_handler handler,
	uint64_t prepared_size
) {
	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		dp_config_lookup_module(dp_config, name, &idx),
		"module '%s' must be loaded",
		name
	);
	struct dp_module *dp_modules = ADDR_OF(&dp_config->dp_modules);
	dp_modules[idx].commit_handler = NULL;
	dp_modules[idx].commit_ectx_handler = handler;
	dp_modules[idx].prepared_size = prepared_size;

	return TEST_SUCCESS;
}

// Walks the context tree along the control-plane-owned relative
// arrays and returns the module context registered under the given
// type and name, or NULL when no stage carries it.
static struct module_ectx *
prepare_test_find_module_ectx(
	struct config_gen_ectx *ectx, const char *type, const char *name
) {
	struct device_ectx **device_ptrs = ADDR_OF(&ectx->device_ptrs);
	for (uint64_t dev_idx = 0; dev_idx < ectx->device_count; ++dev_idx) {
		struct device_ectx *device_ectx =
			ADDR_OF(device_ptrs + dev_idx);
		if (device_ectx == NULL) {
			continue;
		}
		for (uint64_t dir = 0; dir < 2; ++dir) {
			struct device_entry_ectx *entry =
				ADDR_OF(dir ? &device_ectx->output_pipelines
					    : &device_ectx->input_pipelines);
			if (entry == NULL) {
				continue;
			}
			struct pipeline_ectx **pipeline_ptrs =
				device_entry_ectx_pipeline_slots(entry);
			for (uint64_t pipe_idx = 0;
			     pipe_idx < entry->pipeline_count;
			     ++pipe_idx) {
				struct pipeline_ectx *pipeline_ectx =
					ADDR_OF(pipeline_ptrs + pipe_idx);
				if (pipeline_ectx == NULL) {
					continue;
				}
				struct function_ectx **function_slots =
					pipeline_ectx_function_slots(
						pipeline_ectx
					);
				for (uint64_t func_idx = 0;
				     func_idx < pipeline_ectx->length;
				     ++func_idx) {
					struct function_ectx *function_ectx =
						ADDR_OF(function_slots +
							func_idx);
					if (function_ectx == NULL) {
						continue;
					}
					struct chain_ectx **chain_ptrs =
						function_ectx_chain_slots(
							function_ectx
						);
					for (uint64_t chain_idx = 0;
					     chain_idx <
					     function_ectx->chain_count;
					     ++chain_idx) {
						struct chain_ectx *chain_ectx =
							ADDR_OF(chain_ptrs +
								chain_idx);
						if (chain_ectx == NULL) {
							continue;
						}
						struct module_ectx **module_slots =
							chain_ectx_module_slots(
								chain_ectx
							);
						for (uint64_t module_idx = 0;
						     module_idx <
						     chain_ectx->length;
						     ++module_idx) {
							struct module_ectx *
								module_ectx = ADDR_OF(
									module_slots +
									module_idx
								);
							if (module_ectx ==
							    NULL) {
								continue;
							}
							struct cp_module *
								cp_module = ADDR_OF(
									&module_ectx
										 ->cp_module
								);
							if (strncmp(cp_module
									    ->type,
								    type,
								    sizeof(cp_module
										   ->type
								    )) == 0 &&
							    strncmp(cp_module
									    ->name,
								    name,
								    sizeof(cp_module
										   ->name
								    )) == 0) {
								return module_ectx;
							}
						}
					}
				}
			}
		}
	}
	return NULL;
}

// Installs a plain device whose input entry runs the pipelines, driving
// the same generation swap as production device updates.
static int
prepare_test_install_device_of(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *device_name,
	const struct bare_device_pipeline *inputs,
	uint64_t input_count,
	yanet_error **err
) {
	struct bare_device_config config = {
		.type = "plain",
		.name = device_name,
		.input_pipelines = inputs,
		.input_count = input_count,
	};
	struct cp_device *dev = bare_device_new(agent, &config, err);
	if (dev == NULL) {
		return -1;
	}
	struct cp_device *devs[] = {dev};
	int rc = cp_config_update_devices(dp_config, cp_config, 1, devs, err);
	yanet_error *free_err = NULL;
	int free_rc = bare_device_free(dev, &free_err);
	yanet_error_free(free_err);
	if (rc == 0) {
		if (!(free_rc == -1 && errno == EAGAIN)) {
			return -1;
		}
	} else if (free_rc != 0) {
		return -1;
	}
	return rc;
}

// Installs a plain device whose input entry runs the named pipeline at
// weight one.
static int
prepare_test_install_device(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *device_name,
	const char *pipeline_name,
	yanet_error **err
) {
	struct bare_device_pipeline input = {
		.name = pipeline_name,
		.weight = 1,
	};
	return prepare_test_install_device_of(
		agent, dp_config, cp_config, device_name, &input, 1, err
	);
}

// Shared fixture state: one harness, one agent, one generation built
// by the setup below.
struct prepare_test_env {
	struct yanet_shm *shm;
	struct agent *agent;
	struct dp_config *dp_config;
	struct cp_config *cp_config;
	struct cp_config_gen *gen;
};

// Builds the chain [dscp:hook-a, dscp:hook-b, blackhole:no-buffer]
// and installs it behind device dev0. The dscp dataplane slot is
// patched to the counting hook with a declared buffer size before the
// install, so the ectx build and the delivery pass run the real
// allocation and hook paths; blackhole keeps its zero declared size.
static int
prepare_test_setup(struct prepare_test_env *env, struct dataplane_ut *ut) {
	memset(env, 0, sizeof(*env));
	env->shm = dataplane_ut_shm(ut);
	TEST_ASSERT_NOT_NULL(env->shm, "harness shared memory must exist");

	yanet_error *err = NULL;
	env->agent = agent_attach(
		env->shm, 0, "prepare-test", PREPARE_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(
		env->agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	env->dp_config = agent_dp_config(env->agent);
	env->cp_config = ADDR_OF(&env->agent->cp_config);

	TEST_ASSERT_SUCCESS(
		prepare_test_patch_module(
			env->dp_config,
			"dscp",
			prepare_test_count,
			PREPARE_TEST_BUFFER_SIZE
		),
		"patching the dscp slot failed"
	);

	struct cp_module *hook_a =
		bare_module_new(env->agent, "dscp", "hook-a", &err);
	TEST_ASSERT_NOT_NULL(
		hook_a,
		"dscp module 'hook-a' failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_module *hook_b =
		bare_module_new(env->agent, "dscp", "hook-b", &err);
	TEST_ASSERT_NOT_NULL(
		hook_b,
		"dscp module 'hook-b' failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_module *no_buffer =
		bare_module_new(env->agent, "blackhole", "no-buffer", &err);
	TEST_ASSERT_NOT_NULL(
		no_buffer,
		"blackhole module 'no-buffer' failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_module *modules[] = {hook_a, hook_b, no_buffer};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			env->dp_config, env->cp_config, 3, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const chain_types[] = {"dscp", "dscp", "blackhole"};
	const char *const chain_names[] = {"hook-a", "hook-b", "no-buffer"};
	struct cp_chain_config *chain_cfg =
		cp_chain_config_create("chain0", 3, chain_types, chain_names);
	TEST_ASSERT_NOT_NULL(chain_cfg, "chain_config_create failed");
	struct cp_function_config *func_cfg =
		cp_function_config_create("func0", 1);
	TEST_ASSERT_NOT_NULL(func_cfg, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(func_cfg, 0, chain_cfg, 1),
		"set_chain failed"
	);
	struct cp_function_config *func_cfgs[] = {func_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(
			env->dp_config, env->cp_config, 1, func_cfgs, &err
		),
		"update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(func_cfg);

	struct cp_pipeline_config *pipe_cfg =
		cp_pipeline_config_create("pipe0", 1);
	TEST_ASSERT_NOT_NULL(pipe_cfg, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipe_cfg, 0, "func0"),
		"set_function failed"
	);
	struct cp_pipeline_config *pipe_cfgs[] = {pipe_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_pipelines(
			env->dp_config, env->cp_config, 1, pipe_cfgs, &err
		),
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(pipe_cfg);

	TEST_ASSERT_SUCCESS(
		prepare_test_install_device(
			env->agent,
			env->dp_config,
			env->cp_config,
			"dev0",
			"pipe0",
			&err
		),
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	env->gen = cp_config_current_gen(env->cp_config);

	return TEST_SUCCESS;
}

// Publishes a function of two chains, one the chain of three modules,
// and a pipeline of the first function and it.
//
// Both stages take pointer arrays, as an entry of the two pipelines
// does: only the chain of one module keeps its module in its context.
static int
prepare_test_publish_wide_stages(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	yanet_error **err
) {
	const char *const triple_types[] = {"dscp", "dscp", "blackhole"};
	const char *const triple_names[] = {"hook-a", "hook-b", "no-buffer"};
	const char *const single_types[] = {"blackhole"};
	const char *const single_names[] = {"no-buffer"};
	struct cp_chain_config *triple =
		cp_chain_config_create("triple", 3, triple_types, triple_names);
	struct cp_chain_config *single =
		cp_chain_config_create("single", 1, single_types, single_names);
	TEST_ASSERT_NOT_NULL(triple, "chain_config_create failed");
	TEST_ASSERT_NOT_NULL(single, "chain_config_create failed");
	struct cp_function_config *wide = cp_function_config_create("wide", 2);
	TEST_ASSERT_NOT_NULL(wide, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(wide, 0, triple, 2000),
		"set_chain failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(wide, 1, single, 4000),
		"set_chain failed"
	);
	struct cp_function_config *funcs[] = {wide};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(dp_config, cp_config, 1, funcs, err),
		"update_functions failed: %s",
		err && *err ? yanet_error_message(*err) : "?"
	);
	cp_function_config_free(wide);

	struct cp_pipeline_config *pipe = cp_pipeline_config_create("wide", 2);
	TEST_ASSERT_NOT_NULL(pipe, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipe, 0, "func0"),
		"set_function failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipe, 1, "wide"),
		"set_function failed"
	);
	struct cp_pipeline_config *pipes[] = {pipe};
	TEST_ASSERT_SUCCESS(
		cp_config_update_pipelines(dp_config, cp_config, 1, pipes, err),
		"update_pipelines failed: %s",
		err && *err ? yanet_error_message(*err) : "?"
	);
	cp_pipeline_config_free(pipe);

	return TEST_SUCCESS;
}

// Installs a plain device whose input entry runs the pipeline of one
// function and the wide one, at twice its weight.
static int
prepare_test_install_wide_device(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	yanet_error **err
) {
	struct bare_device_pipeline inputs[] = {
		{.name = "pipe0", .weight = 2000},
		{.name = "wide", .weight = 4000},
	};
	return prepare_test_install_device_of(
		agent, dp_config, cp_config, "dev-wide", inputs, 2, err
	);
}

// Verifies that the hook runs once per module execution context on
// the delivery pass, each call seeing its own context, its module
// config and the buffer allocated for that context, and that sibling
// module instances receive distinct buffers.
static int
run_prepare_hook_invoked_per_ectx_test(struct prepare_test_env *env) {
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(env->gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");

	struct module_ectx *hook_a_ectx =
		prepare_test_find_module_ectx(ectx, "dscp", "hook-a");
	struct module_ectx *hook_b_ectx =
		prepare_test_find_module_ectx(ectx, "dscp", "hook-b");
	TEST_ASSERT_NOT_NULL(
		hook_a_ectx, "module context of 'hook-a' must exist"
	);
	TEST_ASSERT_NOT_NULL(
		hook_b_ectx, "module context of 'hook-b' must exist"
	);

	TEST_ASSERT_EQUAL(
		prepare_test_call_count,
		2,
		"the hook must run once per module instance in the delivery "
		"pass"
	);
	TEST_ASSERT(
		prepare_test_calls[0].module_ectx !=
			prepare_test_calls[1].module_ectx,
		"each module instance's call must carry its own context"
	);

	for (uint64_t idx = 0; idx < prepare_test_call_count; ++idx) {
		struct prepare_test_call *call = prepare_test_calls + idx;
		struct cp_module *cp_module =
			ADDR_OF(&call->module_ectx->cp_module);
		TEST_ASSERT(
			call->cp_module == cp_module,
			"the hook must receive the context's own module config"
		);
		TEST_ASSERT(
			call->module_ectx == hook_a_ectx ||
				call->module_ectx == hook_b_ectx,
			"every call must belong to a module of the patched slot"
		);
		TEST_ASSERT_NOT_NULL(
			call->buffer,
			"the hook must observe the allocated buffer"
		);
		TEST_ASSERT(
			call->buffer ==
				ADDR_OF(&call->module_ectx->module_prepared),
			"the derived buffer address must be the allocated one"
		);
	}

	TEST_ASSERT(
		prepare_test_calls[0].buffer != prepare_test_calls[1].buffer,
		"sibling module instances must not share a buffer"
	);

	return TEST_SUCCESS;
}

// Verifies that a repeated assignment pass of a prepared generation only
// switches the workers: the hook runs once per context and generation.
static int
run_prepare_repeat_pass_test(struct prepare_test_env *env) {
	uint64_t before = prepare_test_call_count;

	dp_config_assign_worker_ectxs(env->dp_config, env->gen);

	TEST_ASSERT_EQUAL(
		prepare_test_call_count,
		before,
		"a repeated pass must not re-invoke the hook per module context"
	);

	return TEST_SUCCESS;
}

// Verifies that a module declaring no buffer size gets none
// allocated: the relative field stays empty and the pass leaves the
// absolute one empty too.
static int
run_zero_size_module_no_buffer_test(struct prepare_test_env *env) {
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(env->gen, 0);
	struct module_ectx *no_buffer_ectx =
		prepare_test_find_module_ectx(ectx, "blackhole", "no-buffer");
	TEST_ASSERT_NOT_NULL(
		no_buffer_ectx, "module context of 'no-buffer' must exist"
	);

	TEST_ASSERT_NULL(
		ADDR_OF(&no_buffer_ectx->module_prepared),
		"a module with no declared size must get no buffer"
	);
	TEST_ASSERT_NULL(
		no_buffer_ectx->abs_module_prepared,
		"a module with no buffer must keep an empty absolute address"
	);

	return TEST_SUCCESS;
}

// Verifies that a device entry of one pipeline, a pipeline of one
// function and a function of one chain keep that child in their own
// contexts, and that the delivery pass presents it as the array of one
// that a walk by index reads; a chain of several modules keeps them in
// arrays, which the walk by index reads the same way.
static int
run_single_child_kept_inline_test(struct prepare_test_env *env) {
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(env->gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");

	// The generation lists the port's own device beside the one the
	// setup installed; the entry that runs a pipeline is the latter's.
	struct device_entry_ectx *entry = NULL;
	for (uint64_t idx = 0; idx < ectx->device_count; ++idx) {
		struct device_ectx *device_ectx =
			config_gen_ectx_get_device(ectx, idx);
		if (device_ectx == NULL) {
			continue;
		}
		struct device_entry_ectx *input =
			device_ectx->abs_input_pipelines;
		if (input != NULL && input->pipeline_count == 1) {
			entry = input;
		}
	}
	TEST_ASSERT_NOT_NULL(entry, "the context of the entry of one pipeline");
	TEST_ASSERT_EQUAL(
		entry->pipeline_count, 1, "the entry runs one pipeline"
	);
	TEST_ASSERT_NULL(
		ADDR_OF(&entry->pipeline_ptrs),
		"an entry of one pipeline takes no pipeline array"
	);
	TEST_ASSERT_NULL(
		ADDR_OF(&entry->pipelines), "nor an array of pipeline addresses"
	);
	TEST_ASSERT(
		entry->abs_pipeline == ADDR_OF(&entry->pipeline),
		"the pipeline sits in the entry context itself, and the "
		"delivery pass derives its address"
	);
	TEST_ASSERT(
		entry->abs_pipelines == &entry->abs_pipeline,
		"the single address stands in for the address array"
	);
	TEST_ASSERT(
		entry->abs_pipelines[0] == entry->abs_pipeline,
		"a walk over the pipelines by index reads the pipeline"
	);
	TEST_ASSERT(
		entry->pipeline_map[0] == entry->abs_pipeline,
		"and so does the hash map"
	);
	TEST_ASSERT(
		ADDR_OF(device_entry_ectx_pipeline_slots(entry)) ==
			entry->abs_pipeline,
		"the builder's walk reaches the pipeline by relative address"
	);

	struct pipeline_ectx *pipeline_ectx = entry->abs_pipeline;
	TEST_ASSERT_EQUAL(
		pipeline_ectx->length, 1, "the pipeline runs one function"
	);
	struct function_ectx *function_ectx = pipeline_ectx->abs_functions[0];
	TEST_ASSERT_EQUAL(
		function_ectx->chain_count, 1, "the function runs one chain"
	);
	TEST_ASSERT_NULL(
		ADDR_OF(&function_ectx->chain_ptrs),
		"a function of one chain takes no chain array"
	);
	TEST_ASSERT_NULL(
		ADDR_OF(&function_ectx->chains),
		"nor an array of chain addresses"
	);
	TEST_ASSERT(
		function_ectx->abs_chain == ADDR_OF(&function_ectx->chain),
		"the chain sits in the function context itself, and the "
		"delivery pass derives its address"
	);
	TEST_ASSERT(
		function_ectx->abs_chains == &function_ectx->abs_chain,
		"the single address stands in for the address array"
	);
	TEST_ASSERT(
		function_ectx->abs_chains[0] == function_ectx->abs_chain,
		"a walk over the chains by index reads the chain"
	);
	TEST_ASSERT(
		function_ectx->chain_map[0] == function_ectx->abs_chain,
		"and so does the hash map"
	);
	TEST_ASSERT(
		ADDR_OF(function_ectx_chain_slots(function_ectx)) ==
			function_ectx->abs_chain,
		"the builder's walk reaches the chain by relative address"
	);

	TEST_ASSERT_NULL(
		ADDR_OF(&pipeline_ectx->function_ptrs),
		"a pipeline of one function takes no function array"
	);
	TEST_ASSERT_NULL(
		ADDR_OF(&pipeline_ectx->functions),
		"nor an array of function addresses"
	);
	TEST_ASSERT(
		pipeline_ectx->abs_function ==
			ADDR_OF(&pipeline_ectx->function),
		"the function sits in the pipeline context itself, and the "
		"delivery pass derives its address"
	);
	TEST_ASSERT(
		pipeline_ectx->abs_functions == &pipeline_ectx->abs_function,
		"the single address stands in for the address array"
	);
	TEST_ASSERT(
		pipeline_ectx->abs_functions[0] == pipeline_ectx->abs_function,
		"a walk over the functions by index reads the function"
	);
	TEST_ASSERT(
		ADDR_OF(pipeline_ectx_function_slots(pipeline_ectx)) ==
			pipeline_ectx->abs_function,
		"the builder's walk reaches the function by relative address"
	);

	// The chain of the fixture runs three modules, so it keeps them in
	// arrays, as a chain of several does.
	struct chain_ectx *chain_ectx = function_ectx->abs_chain;
	TEST_ASSERT(
		chain_ectx->length > 1,
		"the chain of the fixture runs several modules"
	);
	struct module_ectx **module_slots = chain_ectx_module_slots(chain_ectx);
	TEST_ASSERT(
		module_slots == ADDR_OF(&chain_ectx->module_ptrs),
		"a chain of several modules reaches them through its array"
	);
	TEST_ASSERT(
		chain_ectx->abs_modules == ADDR_OF(&chain_ectx->modules),
		"and their addresses through the array of addresses"
	);
	for (uint64_t idx = 0; idx < chain_ectx->length; ++idx) {
		TEST_ASSERT(
			chain_ectx->abs_modules[idx] ==
				ADDR_OF(module_slots + idx),
			"a walk over the modules by index reads each module"
		);
	}
	TEST_ASSERT_NULL(
		chain_ectx->abs_module,
		"a chain of several modules keeps none in the context itself"
	);

	return TEST_SUCCESS;
}

// Verifies that a module declaring a size without a hook still gets
// its buffer allocated and absolutized on the next generation, and
// that no call is recorded for it.
static int
run_null_handler_buffer_without_call_test(struct prepare_test_env *env) {
	TEST_ASSERT_SUCCESS(
		prepare_test_patch_module(
			env->dp_config,
			"blackhole",
			NULL,
			PREPARE_TEST_BUFFER_SIZE
		),
		"patching the blackhole slot failed"
	);

	yanet_error *err = NULL;
	TEST_ASSERT_SUCCESS(
		prepare_test_install_device(
			env->agent,
			env->dp_config,
			env->cp_config,
			"dev1",
			"pipe0",
			&err
		),
		"second device install failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config_gen *gen = cp_config_current_gen(env->cp_config);
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(gen, 0);
	struct module_ectx *no_buffer_ectx =
		prepare_test_find_module_ectx(ectx, "blackhole", "no-buffer");
	TEST_ASSERT_NOT_NULL(
		no_buffer_ectx,
		"module context of 'no-buffer' must exist in the new generation"
	);

	TEST_ASSERT_NOT_NULL(
		ADDR_OF(&no_buffer_ectx->module_prepared),
		"a module with a declared size must get a buffer"
	);
	TEST_ASSERT(
		no_buffer_ectx->abs_module_prepared ==
			ADDR_OF(&no_buffer_ectx->module_prepared),
		"the pass must absolutize the buffer without a hook"
	);

	struct cp_module *blackhole_cp_module =
		ADDR_OF(&no_buffer_ectx->cp_module);
	for (uint64_t idx = 0; idx < prepare_test_call_count; ++idx) {
		TEST_ASSERT(
			prepare_test_calls[idx].cp_module !=
				blackhole_cp_module,
			"no hook call may be recorded for a module without one"
		);
	}

	env->gen = gen;
	return TEST_SUCCESS;
}

// Verifies that the generation a device update retires returns every
// pointer array its contexts took: with the device of two pipelines
// deleted and installed again, the free bytes of the zone stand where
// they did.
static int
run_retired_generation_returns_arrays_test(struct prepare_test_env *env) {
	yanet_error *err = NULL;
	TEST_ASSERT_SUCCESS(
		prepare_test_publish_wide_stages(
			env->dp_config, env->cp_config, &err
		),
		"publishing the wide stages failed"
	);
	TEST_ASSERT_SUCCESS(
		prepare_test_install_wide_device(
			env->agent, env->dp_config, env->cp_config, &err
		),
		"installing the device of two pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct block_allocator *allocator = &env->cp_config->block_allocator;
	size_t before = block_allocator_free_size(allocator);

	TEST_ASSERT_SUCCESS(
		cp_config_delete_device(
			env->dp_config, env->cp_config, "dev-wide", &err
		),
		"deleting the device of two pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		block_allocator_free_size(allocator) > before,
		"the retired generation returned its contexts"
	);

	TEST_ASSERT_SUCCESS(
		prepare_test_install_wide_device(
			env->agent, env->dp_config, env->cp_config, &err
		),
		"installing the device of two pipelines again failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		block_allocator_free_size(allocator) == before,
		"the contexts built again took what the retired ones returned"
	);

	env->gen = cp_config_current_gen(env->cp_config);
	return TEST_SUCCESS;
}

// Verifies that an entry of two pipelines and a function of two chains at
// weights 2000 and 4000 select through three prepared map entries, one for
// the first child and two for the second.
static int
run_selection_maps_divided_test(struct prepare_test_env *env) {
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(env->gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");
	struct device_entry_ectx *entry = NULL;
	for (uint64_t idx = 0; idx < ectx->device_count; ++idx) {
		struct device_ectx *device_ectx =
			config_gen_ectx_get_device(ectx, idx);
		if (device_ectx != NULL &&
		    device_ectx->abs_input_pipelines->pipeline_count == 2) {
			entry = device_ectx->abs_input_pipelines;
		}
	}
	TEST_ASSERT_NOT_NULL(entry, "the entry of two pipelines");

	struct pipeline_ectx **pipelines = entry->abs_pipelines;
	TEST_ASSERT_EQUAL(entry->pipeline_map_size, 3, "entry map size");
	TEST_ASSERT(
		entry->pipeline_map[0] == pipelines[0] &&
			entry->pipeline_map[1] == pipelines[1] &&
			entry->pipeline_map[2] == pipelines[1],
		"the entry's map gives the pipelines runs of one and two"
	);

	struct function_ectx *function = pipelines[1]->abs_functions[1];
	struct chain_ectx **chains = function->abs_chains;
	TEST_ASSERT_EQUAL(function->chain_map_size, 3, "function map size");
	TEST_ASSERT(
		function->chain_map[0] == chains[0] &&
			function->chain_map[1] == chains[1] &&
			function->chain_map[2] == chains[1],
		"the function's map gives the chains runs of one and two"
	);

	return TEST_SUCCESS;
}

// Returns the input entry of the named device in a worker's context.
static struct device_entry_ectx *
prepare_test_find_entry(struct config_gen_ectx *ectx, const char *name) {
	for (uint64_t idx = 0; idx < ectx->device_count; ++idx) {
		struct device_ectx *device_ectx =
			config_gen_ectx_get_device(ectx, idx);
		if (device_ectx != NULL &&
		    strcmp(device_ectx->abs_cp_device->name, name) == 0) {
			return device_ectx->abs_input_pipelines;
		}
	}
	return NULL;
}

// Publishes a pipeline of functions of its own, each of one chain of the
// given length, three modules at most, at the given weight.
static int
prepare_test_publish_straight(
	struct prepare_test_env *env,
	const char *name,
	const uint8_t *chain_lengths,
	uint64_t function_count,
	uint64_t chain_weight,
	yanet_error **err
) {
	const char *const types[] = {"dscp", "dscp", "blackhole"};
	const char *const names[] = {"hook-a", "hook-b", "no-buffer"};
	struct cp_pipeline_config *pipe =
		cp_pipeline_config_create(name, function_count);
	TEST_ASSERT_NOT_NULL(pipe, "pipeline_config_create failed");
	for (uint64_t idx = 0; idx < function_count; ++idx) {
		char function_name[CP_FUNCTION_NAME_LEN];
		snprintf(
			function_name,
			sizeof(function_name),
			"%s-%u",
			name,
			(unsigned)idx
		);
		struct cp_chain_config *chain = cp_chain_config_create(
			"chain0", chain_lengths[idx], types, names
		);
		TEST_ASSERT_NOT_NULL(chain, "chain_config_create failed");
		struct cp_function_config *function =
			cp_function_config_create(function_name, 1);
		TEST_ASSERT_NOT_NULL(function, "function_config_create failed");
		TEST_ASSERT_SUCCESS(
			cp_function_config_set_chain(
				function, 0, chain, chain_weight
			),
			"set_chain failed"
		);
		TEST_ASSERT_SUCCESS(
			cp_config_update_functions(
				env->dp_config,
				env->cp_config,
				1,
				&function,
				err
			),
			"update_functions failed"
		);
		cp_function_config_free(function);
		TEST_ASSERT_SUCCESS(
			cp_pipeline_config_set_function(
				pipe, idx, function_name
			),
			"set_function failed"
		);
	}
	int rc = cp_config_update_pipelines(
		env->dp_config, env->cp_config, 1, &pipe, err
	);
	cp_pipeline_config_free(pipe);
	return rc;
}

// Verifies that an entry keeps its module calls prepared, in order and with
// the last call of each function marked, exactly when it has a single way
// through it, every function has a module and all calls fit.
static int
run_calls_prepared_for_single_way_test(struct prepare_test_env *env) {
	// Each name is of a device and of the pipeline its entry runs.
	static const struct {
		const char *name;
		uint8_t chain_lengths[6];
		uint64_t function_count;
		uint64_t chain_weight;
		uint64_t pipeline_weight;
		uint16_t call_ends;
	} cases[] = {
		{"uneven-chains", {1, 3, 2}, 3, 1, 1, 0x0029},
		{"all-calls", {3, 3, 3, 3, 3}, 5, 1, 1, 0x4924},
		{"one-call-too-many", {3, 3, 3, 3, 3, 1}, 6, 1, 1, 0},
		{"chain-across-the-limit", {3, 3, 3, 3, 2, 2}, 6, 1, 1, 0},
		{"empty-chain", {3, 0}, 2, 1, 1, 0},
		{"empty-pipeline", {0}, 0, 1, 1, 0},
		{"unweighted-chains", {3, 3}, 2, 0, 1, 0},
		{"unweighted-pipeline", {3, 3}, 2, 1, 0, 0},
	};
	const uint64_t case_count = sizeof(cases) / sizeof(cases[0]);

	yanet_error *err = NULL;
	for (uint64_t idx = 0; idx < case_count; ++idx) {
		struct bare_device_pipeline input = {
			.name = cases[idx].name,
			.weight = cases[idx].pipeline_weight,
		};
		TEST_ASSERT_SUCCESS(
			prepare_test_publish_straight(
				env,
				cases[idx].name,
				cases[idx].chain_lengths,
				cases[idx].function_count,
				cases[idx].chain_weight,
				&err
			),
			"publishing '%s' failed",
			cases[idx].name
		);
		TEST_ASSERT_SUCCESS(
			prepare_test_install_device_of(
				env->agent,
				env->dp_config,
				env->cp_config,
				cases[idx].name,
				&input,
				1,
				&err
			),
			"installing '%s' failed: %s",
			cases[idx].name,
			err ? yanet_error_message(err) : "?"
		);
	}
	TEST_ASSERT_SUCCESS(
		prepare_test_install_device(
			env->agent,
			env->dp_config,
			env->cp_config,
			"split-function",
			"wide",
			&err
		),
		"installing the device of a split function failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	env->gen = cp_config_current_gen(env->cp_config);
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(env->gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");
	for (uint64_t idx = 0; idx < case_count; ++idx) {
		struct device_entry_ectx *entry =
			prepare_test_find_entry(ectx, cases[idx].name);
		TEST_ASSERT_NOT_NULL(entry, "entry of '%s'", cases[idx].name);
		TEST_ASSERT_EQUAL(
			entry->call_ends,
			cases[idx].call_ends,
			"marked calls of '%s'",
			cases[idx].name
		);
		if (entry->call_ends == 0) {
			continue;
		}
		const struct device_entry_call *call = entry->calls;
		struct pipeline_ectx *pipeline_ectx = entry->abs_pipeline;
		for (uint64_t pos = 0; pos < pipeline_ectx->length; ++pos) {
			struct chain_ectx *chain_ectx =
				pipeline_ectx->abs_functions[pos]->abs_chain;
			for (uint64_t module_idx = 0;
			     module_idx < chain_ectx->length;
			     ++module_idx, ++call) {
				TEST_ASSERT(
					call->abs_module_ectx ==
						chain_ectx->abs_modules
							[module_idx],
					"the calls follow the chains"
				);
			}
		}
	}

	const char *const branching[] = {"split-function", "dev-wide"};
	for (uint64_t idx = 0; idx < 2; ++idx) {
		struct device_entry_ectx *entry =
			prepare_test_find_entry(ectx, branching[idx]);
		TEST_ASSERT_NOT_NULL(entry, "entry of '%s'", branching[idx]);
		TEST_ASSERT_EQUAL(
			entry->call_ends, 0, "calls of '%s'", branching[idx]
		);
	}

	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");

	const char *port_names[] = {"01:00.0"};
	const char *mods_to_load[] = {"dscp", "blackhole"};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 26,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = mods_to_load,
		.module_count = 2,
	};

	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}

	LOG(INFO, "=== Starting Prepare Test Suite ===");

	struct prepare_test_env env;
	if (prepare_test_setup(&env, ut) != TEST_SUCCESS) {
		LOG(ERROR, "prepare test setup failed");
		agent_detach(env.agent);
		dataplane_ut_free(ut);
		return 1;
	}

	struct {
		const char *name;
		int (*fn)(struct prepare_test_env *);
	} tests[] = {
		{"prepare_hook_invoked_per_ectx",
		 run_prepare_hook_invoked_per_ectx_test},
		{"prepare_repeat_pass", run_prepare_repeat_pass_test},
		{"zero_size_module_no_buffer",
		 run_zero_size_module_no_buffer_test},
		{"single_child_kept_inline", run_single_child_kept_inline_test},
		{"null_handler_buffer_without_call",
		 run_null_handler_buffer_without_call_test},
		{"retired_generation_returns_arrays",
		 run_retired_generation_returns_arrays_test},
		{"selection_maps_divided", run_selection_maps_divided_test},
		{"calls_prepared_for_single_way",
		 run_calls_prepared_for_single_way_test},
	};

	size_t total = sizeof(tests) / sizeof(tests[0]);
	size_t failed = 0;

	for (size_t idx = 0; idx < total; ++idx) {
		LOG(INFO,
		    "[%zu/%zu] running %s...",
		    idx + 1,
		    total,
		    tests[idx].name);
		if (tests[idx].fn(&env) != TEST_SUCCESS) {
			LOG(ERROR, "%s FAILED", tests[idx].name);
			++failed;
		} else {
			LOG(INFO, "%s passed", tests[idx].name);
		}
	}

	agent_detach(env.agent);
	dataplane_ut_free(ut);

	if (failed == 0) {
		LOG(INFO, "=== All %zu prepare tests passed! ===", total);
	} else {
		LOG(ERROR, "=== %zu/%zu prepare tests failed ===", failed, total
		);
	}

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
