/*
 * End-to-end tests of published module configurations around their
 * delete. A module no chain of a device-run pipeline runs has no
 * execution context, so its delete takes it out of the published
 * generation itself while no reader pins it; a pinning reader has one
 * published without the module. A chain still running the module, and a
 * name the generation does not publish, are refused before anything is
 * built.
 */

#include "api/agent.h"

#include "common/memory.h"
#include "common/memory_block.h"
#include "common/test_assert.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/controlplane/tests/bare_module.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <stdio.h>
#include <string.h>

#define CP_MODULE_GEN_TEST_MEMORY_LIMIT (2u * 1024u * 1024u)

// The modules, chain, function, pipeline and device of the delete tests:
// the device port0 runs pipeline "pipe", which runs function "fn", whose
// one chain runs the module blackhole:run. The module blackhole:idle is
// published and reached by nothing.
struct module_delete_fixture {
	struct agent *agent;
	struct dp_config *dp_config;
	struct cp_config *cp_config;
	struct cp_module *run;
	struct cp_module *idle;
};

// Publish the two modules and the device-run chain reaching one of them.
static int
module_delete_fixture_init(
	struct yanet_shm *shm,
	const char *agent_name,
	struct module_delete_fixture *fixture
) {
	yanet_error *err = NULL;
	memset(fixture, 0, sizeof(*fixture));
	fixture->agent = agent_attach(
		shm, 0, agent_name, CP_MODULE_GEN_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(
		fixture->agent,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	fixture->dp_config = agent_dp_config(fixture->agent);
	fixture->cp_config = ADDR_OF(&fixture->agent->cp_config);

	fixture->run =
		bare_module_new(fixture->agent, "blackhole", "run", &err);
	fixture->idle =
		bare_module_new(fixture->agent, "blackhole", "idle", &err);
	TEST_ASSERT(
		fixture->run != NULL && fixture->idle != NULL,
		"building the modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_module *modules[] = {fixture->run, fixture->idle};
	TEST_ASSERT_SUCCESS(
		agent_update_modules(fixture->agent, 2, modules, &err),
		"agent_update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const chain_types[] = {"blackhole"};
	const char *const chain_names[] = {"run"};
	struct cp_chain_config *chain =
		cp_chain_config_create("chain", 1, chain_types, chain_names);
	struct cp_function_config *function =
		cp_function_config_create("fn", 1);
	TEST_ASSERT_NOT_NULL(chain, "cp_chain_config_create failed");
	TEST_ASSERT_NOT_NULL(function, "cp_function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 0, chain, 1),
		"cp_function_config_set_chain failed"
	);
	struct cp_function_config *functions[] = {function};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(
			fixture->dp_config,
			fixture->cp_config,
			1,
			functions,
			&err
		),
		"cp_config_update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(function);

	struct cp_pipeline_config *pipeline =
		cp_pipeline_config_create("pipe", 1);
	TEST_ASSERT_NOT_NULL(pipeline, "cp_pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipeline, 0, "fn"),
		"cp_pipeline_config_set_function failed"
	);
	struct cp_pipeline_config *pipelines[] = {pipeline};
	TEST_ASSERT_SUCCESS(
		cp_config_update_pipelines(
			fixture->dp_config,
			fixture->cp_config,
			1,
			pipelines,
			&err
		),
		"cp_config_update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(pipeline);

	const struct bare_device_pipeline input = {.name = "pipe", .weight = 1};
	struct bare_device_config config = {
		.type = "plain",
		.name = "port0",
		.input_pipelines = &input,
		.input_count = 1,
	};
	struct cp_device *device =
		bare_device_new(fixture->agent, &config, &err);
	TEST_ASSERT_NOT_NULL(
		device,
		"bare_device_new failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_device *devices[] = {device};
	TEST_ASSERT_SUCCESS(
		cp_config_update_devices(
			fixture->dp_config, fixture->cp_config, 1, devices, &err
		),
		"cp_config_update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	return TEST_SUCCESS;
}

// Verifies that deleting a module no chain of a device-run pipeline runs
// takes it out of the published generation as it is: no generation is
// installed, the workers' contexts stay, the module leaves the registry
// and the one a chain still runs stays, the owner's loaded count drops by
// the one, nothing is taken from the control-plane zone, and the deleted
// module is its owner's to free.
//
// A delete of the module a chain runs is refused as a failed
// precondition, and one of a name nothing publishes as not found, before
// anything is built.
static int
run_delete_module_in_place_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct module_delete_fixture fixture;
	TEST_ASSERT_SUCCESS(
		module_delete_fixture_init(
			shm, "cp-module-delete-in-place", &fixture
		),
		"building the fixture failed"
	);
	struct cp_config *cp_config = fixture.cp_config;

	struct cp_config_gen *published = cp_config_current_gen(cp_config);
	struct config_gen_ectx **ectxs = ADDR_OF(&published->config_gen_ectxs);
	size_t zone_free =
		block_allocator_free_size(&cp_config->block_allocator);
	uint64_t loaded = fixture.agent->loaded_entity_count;

	TEST_ASSERT_SUCCESS(
		agent_delete_module(fixture.agent, "blackhole", "idle", &err),
		"delete_module(idle) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	TEST_ASSERT(
		cp_config_current_gen(cp_config) == published,
		"the delete must build no generation"
	);
	TEST_ASSERT(
		ADDR_OF(&published->config_gen_ectxs) == ectxs,
		"the workers' contexts must stay"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_module(published, "blackhole", "idle"),
		"the deleted module must be gone"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_module(published, "blackhole", "run") ==
			fixture.run,
		"the module a chain runs must stay"
	);
	TEST_ASSERT_EQUAL(
		fixture.agent->loaded_entity_count,
		loaded - 1,
		"loaded_entity_count must drop by the deleted module"
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&cp_config->block_allocator),
		(long)zone_free,
		"the delete must take nothing from the control-plane zone"
	);

	// A deleted module is its owner's to destroy; one still chained
	// refuses.
	TEST_ASSERT_SUCCESS(
		bare_module_free(fixture.idle, &err),
		"a deleted module must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		bare_module_free(fixture.run, &err) != 0,
		"a module a chain runs must refuse its destroy"
	);
	yanet_error_free(err);
	err = NULL;

	TEST_ASSERT(
		agent_delete_module(fixture.agent, "blackhole", "run", &err) !=
			0,
		"the delete of a chained module must be refused"
	);
	TEST_ASSERT_EQUAL(
		(long)yanet_error_kind(err),
		(long)YANET_ERROR_FAILED_PRECONDITION,
		"the chained refusal's kind"
	);
	TEST_ASSERT_NOT_NULL(
		strstr(yanet_error_message(err),
		       "module 'blackhole:run' not found in chain 'chain' of "
		       "function 'fn' in pipeline 'pipe'"),
		"the chained refusal's text: %s",
		yanet_error_message(err)
	);
	yanet_error_free(err);
	err = NULL;
	TEST_ASSERT(
		cp_config_current_gen(cp_config) == published,
		"the refused delete must build no generation"
	);

	TEST_ASSERT(
		agent_delete_module(
			fixture.agent, "blackhole", "absent", &err
		) != 0,
		"the delete of an absent module must be refused"
	);
	TEST_ASSERT_EQUAL(
		(long)yanet_error_kind(err),
		(long)YANET_ERROR_NOT_FOUND,
		"the absent refusal's kind"
	);
	yanet_error_free(err);
	err = NULL;

	// Leave the fixture through the door the chained module refused: the
	// device, the pipeline it runs, the function it runs and the chain's
	// module go in turn, each leaving the next reachable by nothing.
	TEST_ASSERT_SUCCESS(
		agent_delete_device(fixture.agent, "port0", &err),
		"delete_device(port0) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_pipeline(fixture.agent, "pipe", &err),
		"delete_pipeline(pipe) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_function(fixture.agent, "fn", &err),
		"delete_function(fn) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_module(fixture.agent, "blackhole", "run", &err),
		"delete_module(run) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		bare_module_free(fixture.run, &err),
		"the module no chain runs must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);

	agent_detach(fixture.agent);
	return TEST_SUCCESS;
}

// Verifies that a module only a chain of a function no device-run
// pipeline runs names is deleted in place as well: the chain holds names
// alone, and the module leaves the published generation without a build.
static int
run_delete_module_unreached_chain_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct module_delete_fixture fixture;
	TEST_ASSERT_SUCCESS(
		module_delete_fixture_init(
			shm, "cp-module-delete-unreached", &fixture
		),
		"building the fixture failed"
	);
	struct cp_config *cp_config = fixture.cp_config;

	const char *const chain_types[] = {"blackhole"};
	const char *const chain_names[] = {"idle"};
	struct cp_chain_config *chain =
		cp_chain_config_create("spare", 1, chain_types, chain_names);
	struct cp_function_config *function =
		cp_function_config_create("unreached", 1);
	TEST_ASSERT_NOT_NULL(chain, "cp_chain_config_create failed");
	TEST_ASSERT_NOT_NULL(function, "cp_function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(function, 0, chain, 1),
		"cp_function_config_set_chain failed"
	);
	struct cp_function_config *functions[] = {function};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(
			fixture.dp_config, fixture.cp_config, 1, functions, &err
		),
		"cp_config_update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(function);

	struct cp_config_gen *published = cp_config_current_gen(cp_config);
	TEST_ASSERT_SUCCESS(
		agent_delete_module(fixture.agent, "blackhole", "idle", &err),
		"delete_module(idle) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		cp_config_current_gen(cp_config) == published,
		"the delete must build no generation"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_module(published, "blackhole", "idle"),
		"the deleted module must be gone"
	);
	TEST_ASSERT_SUCCESS(
		bare_module_free(fixture.idle, &err),
		"a deleted module must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);

	TEST_ASSERT_SUCCESS(
		agent_delete_device(fixture.agent, "port0", &err),
		"delete_device(port0) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_pipeline(fixture.agent, "pipe", &err),
		"delete_pipeline(pipe) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_function(fixture.agent, "unreached", &err),
		"delete_function(unreached) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_function(fixture.agent, "fn", &err),
		"delete_function(fn) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_module(fixture.agent, "blackhole", "run", &err),
		"delete_module(run) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		bare_module_free(fixture.run, &err),
		"the module no chain runs must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);

	agent_detach(fixture.agent);
	return TEST_SUCCESS;
}

// Verifies that a reader pinning the published generation keeps it whole:
// the delete installs a generation without the module, which the reader's
// pinned generation still holds, and the worker runs the new one.
static int
run_delete_module_pinned_generation_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct module_delete_fixture fixture;
	TEST_ASSERT_SUCCESS(
		module_delete_fixture_init(
			shm, "cp-module-delete-pinned", &fixture
		),
		"building the fixture failed"
	);
	struct cp_config *cp_config = fixture.cp_config;

	struct cp_config_gen *pinned = cp_config_gen_acquire(cp_config);
	struct cp_config_gen *published = cp_config_current_gen(cp_config);
	TEST_ASSERT(pinned == published, "the pin must take the published one");
	uint64_t gen = published->gen;

	TEST_ASSERT_SUCCESS(
		agent_delete_module(fixture.agent, "blackhole", "idle", &err),
		"delete_module(idle) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config_gen *current = cp_config_current_gen(cp_config);
	TEST_ASSERT(
		current != published,
		"a pinning reader forces a generation without the module"
	);
	TEST_ASSERT_EQUAL(
		(long)current->gen,
		(long)gen + 1,
		"the published generation's number"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_module(current, "blackhole", "idle"),
		"the new generation must lack the module"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_module(pinned, "blackhole", "idle") ==
			fixture.idle,
		"the pinned generation must keep the module"
	);

	// The deleted module dangles only once the pinned generation drains.
	TEST_ASSERT(
		bare_module_free(fixture.idle, &err) != 0,
		"the pinned generation must keep the module referenced"
	);
	yanet_error_free(err);
	err = NULL;
	cp_config_gen_release(cp_config, pinned);
	TEST_ASSERT_SUCCESS(
		bare_module_free(fixture.idle, &err),
		"the drained pin must leave the module destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);

	TEST_ASSERT_SUCCESS(
		agent_delete_device(fixture.agent, "port0", &err),
		"delete_device(port0) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_pipeline(fixture.agent, "pipe", &err),
		"delete_pipeline(pipe) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_function(fixture.agent, "fn", &err),
		"delete_function(fn) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_module(fixture.agent, "blackhole", "run", &err),
		"delete_module(run) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		bare_module_free(fixture.run, &err),
		"the module no chain runs must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);

	agent_detach(fixture.agent);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const char *port_names[] = {"01:00.0"};
	const char *mods_to_load[] = {"blackhole"};
	const char *devs_to_load[] = {"plain"};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 26,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 1,
		.modules = mods_to_load,
		.module_count = 1,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
	};

	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}

	struct yanet_shm *shm = dataplane_ut_shm(ut);
	if (shm == NULL) {
		fprintf(stderr, "dataplane_ut_shm returned NULL\n");
		dataplane_ut_free(ut);
		return 1;
	}

	int res = run_delete_module_in_place_test(shm);
	if (res == TEST_SUCCESS) {
		res = run_delete_module_unreached_chain_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_module_pinned_generation_test(shm);
	}

	dataplane_ut_free(ut);

	return (res == TEST_SUCCESS) ? 0 : 1;
}
