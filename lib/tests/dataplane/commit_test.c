#include "lib/dataplane/config/gen_resolve.h"
// Context ownership, rollback and worker acknowledgements during generation
// changes.

#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#include "common/exp_array.h"
#include "common/memory.h"
#include "common/memory_address.h"
#include "common/shm_vmap.h"
#include "common/test_assert.h"

#include "lib/controlplane/config/cp_device.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/registry.h"
#include "lib/controlplane/config/registry_sanitize.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/logging/log.h"
#include "lib/tests/dataplane/fixture.h"

// Registry capacity for the ownerless test registries; two entries per
// generation is the most any scenario registers.
#define COMMIT_TEST_REGISTRY_CAPACITY 4

// Invocation counters shared by the counting handlers.
static uint64_t commit_test_module_runs;
static uint64_t commit_test_device_runs;

static int
commit_test_module_count(
	struct dp_config *dp_config, struct cp_module *cp_module
) {
	(void)dp_config;
	(void)cp_module;
	commit_test_module_runs += 1;
	return 0;
}

static bool refuse_device;

static int
commit_test_device_count(
	struct dp_config *dp_config, struct cp_device *cp_device
) {
	(void)dp_config;
	(void)cp_device;
	if (refuse_device) {
		return -EPERM;
	}
	commit_test_device_runs += 1;
	return 0;
}

// Check both of a generation's registries after a mutation.
//
// This suite compiles the inline registry mutations without the
// library's sanitize flag, so the checks are explicit.
static void
commit_test_check(struct cp_config_gen *gen) {
	registry_sanitize_index(
		&gen->module_registry.entity_registry.registry, NULL
	);
	registry_sanitize_index(
		&gen->device_registry.entity_registry.registry, NULL
	);
}

// Builds an empty generation with ownerless module and device
// registries on the fixture's memory context.
static int
commit_test_gen_init(
	struct dp_config *cfg, struct cp_config_gen *gen, uint64_t gen_number
) {
	memset(gen, 0, sizeof(*gen));
	gen->gen = gen_number;
	SET_OFFSET_OF(&gen->dp_config, cfg);

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->module_registry.entity_registry.registry,
		    COMMIT_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->module_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->device_registry.entity_registry.registry,
		    COMMIT_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->device_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	return 0;
}

// Appends a dataplane module slot to the config and registers a
// module config in the generation pointing at it, mirroring what
// module loading and a generation upsert do together.
static int
commit_test_add_module(
	struct dp_config *cfg,
	struct cp_config_gen *gen,
	struct cp_module *cp_module,
	module_commit_handler commit_handler
) {
	struct dp_module *dp_modules = ADDR_OF(&cfg->dp_modules);
	if (mem_array_expand_exp(
		    &cfg->memory_context,
		    (void **)&dp_modules,
		    sizeof(*dp_modules),
		    &cfg->module_count
	    )) {
		return -1;
	}
	SET_OFFSET_OF(&cfg->dp_modules, dp_modules);

	memset(cp_module, 0, sizeof(*cp_module));
	registry_item_init(&cp_module->entity.config_item);
	snprintf(cp_module->type, sizeof(cp_module->type), "%s", "test");
	snprintf(cp_module->name, sizeof(cp_module->name), "%s", "m0");
	cp_module->dp_module_idx = cfg->module_count - 1;

	struct dp_module *dp_module =
		ADDR_OF(&cfg->dp_modules) + cp_module->dp_module_idx;
	*dp_module = (struct dp_module){.commit_handler = commit_handler};

	int ret = registry_insert(
		&gen->module_registry.entity_registry.registry,
		NULL,
		&cp_module->entity.config_item
	);
	commit_test_check(gen);
	return ret;
}

// Appends a dataplane device slot to the config and registers a
// device config in the generation pointing at it.
static int
commit_test_add_device(
	struct dp_config *cfg,
	struct cp_config_gen *gen,
	struct cp_device *cp_device,
	device_commit_handler commit_handler
) {
	struct dp_device *dp_devices = ADDR_OF(&cfg->dp_devices);
	if (mem_array_expand_exp(
		    &cfg->memory_context,
		    (void **)&dp_devices,
		    sizeof(*dp_devices),
		    &cfg->device_count
	    )) {
		return -1;
	}
	SET_OFFSET_OF(&cfg->dp_devices, dp_devices);

	memset(cp_device, 0, sizeof(*cp_device));
	registry_item_init(&cp_device->entity.config_item);
	snprintf(cp_device->type, sizeof(cp_device->type), "%s", "test");
	snprintf(cp_device->name, sizeof(cp_device->name), "%s", "d0");
	cp_device->dp_device_idx = cfg->device_count - 1;

	struct dp_device *dp_device =
		ADDR_OF(&cfg->dp_devices) + cp_device->dp_device_idx;
	*dp_device = (struct dp_device){.commit_handler = commit_handler};

	int ret = registry_insert(
		&gen->device_registry.entity_registry.registry,
		NULL,
		&cp_device->entity.config_item
	);
	commit_test_check(gen);
	return ret;
}

// Wires a single worker into the config, standing in for the
// per-instance worker array the assigner walks.
static int
commit_test_wire_worker(struct dp_config *cfg, struct dp_worker *worker) {
	memset(worker, 0, sizeof(*worker));

	struct dp_worker **workers = (struct dp_worker **)memory_balloc(
		&cfg->memory_context, sizeof(struct dp_worker *)
	);
	TEST_ASSERT_NOT_NULL(workers, "worker array alloc failed");
	SET_OFFSET_OF(workers, worker);
	SET_OFFSET_OF(&cfg->workers, &workers[0]);
	cfg->worker_count = 1;

	return TEST_SUCCESS;
}

// One path through the inline, single-child representation. Every counter
// id is zero, so all stages can share a single handle.
static int
commit_test_context(
	struct dp_config *dp,
	struct cp_config_gen *gen,
	struct cp_module *module,
	struct cp_device *device
) {
	struct memory_context *memory = &dp->memory_context;
	size_t size =
		sizeof(struct config_gen_ectx) + sizeof(struct device_ectx *);
	struct config_gen_ectx *root = memory_balloc(memory, size);
	TEST_ASSERT_NOT_NULL(root, "root");
	memset(root, 0, size);
	root->gen = gen->gen;
	SET_OFFSET_OF(&root->cp_config_gen, gen);
	struct config_gen_ectx **roots = memory_balloc(memory, sizeof(*roots));
	TEST_ASSERT_NOT_NULL(roots, "roots");
	SET_OFFSET_OF(roots, root);
	SET_OFFSET_OF(&gen->config_gen_ectxs, roots);
	gen->config_gen_ectx_count = 1;

	struct test_path {
		struct device_ectx *slot;
		struct device_ectx device;
		struct module_ectx module;
		struct pipeline_ectx pipeline;
		struct chain_ectx chain;
		struct counter_storage counters;
		struct counter_value_handle *handle;
	};
	struct test_path *path = memory_balloc(memory, sizeof(*path));
	TEST_ASSERT_NOT_NULL(path, "path");
	memset(path, 0, sizeof(*path));
	struct cp_pipeline *pipeline_config =
		memory_balloc(memory, sizeof(*pipeline_config));
	TEST_ASSERT_NOT_NULL(pipeline_config, "pipeline config");
	memset(pipeline_config, 0, sizeof(*pipeline_config));
	struct cp_chain *chain_config =
		memory_balloc(memory, sizeof(*chain_config));
	TEST_ASSERT_NOT_NULL(chain_config, "chain config");
	memset(chain_config, 0, sizeof(*chain_config));
	struct cp_device_entry *input = memory_balloc(
		memory, sizeof(*input) + sizeof(struct cp_device_pipeline)
	);
	struct cp_function *function = memory_balloc(
		memory, sizeof(*function) + sizeof(struct cp_function_chain)
	);
	struct device_entry_ectx *entry = memory_balloc(
		memory, sizeof(*entry) + sizeof(struct pipeline_ectx *)
	);
	struct function_ectx *fn = memory_balloc(
		memory, sizeof(*fn) + sizeof(struct chain_ectx *)
	);
	TEST_ASSERT(input && function && entry && fn, "path allocation");
	memset(input, 0, sizeof(*input) + sizeof(struct cp_device_pipeline));
	memset(function, 0, sizeof(*function) + sizeof(struct cp_function_chain)
	);
	memset(entry, 0, sizeof(*entry) + sizeof(struct pipeline_ectx *));
	memset(fn, 0, sizeof(*fn) + sizeof(struct chain_ectx *));
	if (ADDR_OF(&device->input_pipelines) == NULL) {
		input->pipelines[0].weight = 1;
		SET_OFFSET_OF(&device->input_pipelines, input);
	}
	function->chains[0].weight = 1;
	root->device_count = 1;
	SET_OFFSET_OF(&root->device_ptrs, &path->slot);
	SET_OFFSET_OF(&path->slot, &path->device);
	SET_OFFSET_OF(&path->device.cp_device, device);
	SET_OFFSET_OF(&path->device.input_pipelines, entry);
	SET_OFFSET_OF(&entry->device_ectx, &path->device);
	entry->pipeline_count = 1;
	SET_OFFSET_OF(&entry->pipeline, &path->pipeline);
	path->pipeline.length = 1;
	SET_OFFSET_OF(&path->pipeline.cp_pipeline, pipeline_config);
	SET_OFFSET_OF(&path->pipeline.function, fn);
	fn->chain_count = 1;
	SET_OFFSET_OF(&fn->cp_function, function);
	SET_OFFSET_OF(&fn->chain, &path->chain);
	path->chain.length = 1;
	SET_OFFSET_OF(&path->chain.cp_chain, chain_config);
	SET_OFFSET_OF(&path->chain.module, &path->module);
	SET_OFFSET_OF(&path->module.cp_module, module);
	SET_OFFSET_OF(&path->module.config_gen_ectx, root);
	SET_OFFSET_OF(&path->counters.counter_value_handles, &path->handle);
	SET_OFFSET_OF(&path->device.counter_storage, &path->counters);
	SET_OFFSET_OF(&path->pipeline.counter_storage, &path->counters);
	SET_OFFSET_OF(&fn->counter_storage, &path->counters);
	SET_OFFSET_OF(&path->chain.counter_storage, &path->counters);
	SET_OFFSET_OF(&path->module.counter_storage, &path->counters);
	return 0;
}

static uint64_t item_releases;
static uint64_t context_releases;
static bool refuse_context;
static int
count_context(struct module_ectx *ctx, struct cp_module *item) {
	(void)ctx;
	(void)item;
	return refuse_context ? -EIO : 0;
}
static void
release_context(struct module_ectx *ctx, struct cp_module *item) {
	(void)ctx;
	assert(item->entity.dp_refcnt > 0);
	++context_releases;
}
static void
release_item(struct dp_config *dp, struct cp_module *item) {
	(void)dp;
	assert(item->entity.dp_refcnt == 0);
	++item_releases;
}

// An inactive registry item acquires nothing. Overlapping contexts
// share a commit, and a failed acquisition preserves the live references.
static int
test_context_lifecycle(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init"
	);
	struct dp_config *dp = &fixture.dp_config;
	dp->external_worker_rounds = true;
	pthread_mutex_init(dp_config_external_round_lock(dp), NULL);
	struct dp_worker worker;
	TEST_ASSERT_SUCCESS(commit_test_wire_worker(dp, &worker), "worker");
	struct cp_config_gen unused, first, next, replaced;
	struct cp_module module, replacement;
	struct cp_device device;
	TEST_ASSERT_SUCCESS(commit_test_gen_init(dp, &unused, 1), "unused");
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			dp, &unused, &module, commit_test_module_count
		),
		"module"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			dp, &unused, &device, commit_test_device_count
		),
		"device"
	);
	struct dp_module *ops = ADDR_OF(&dp->dp_modules) + module.dp_module_idx;
	ops->commit_ectx_handler = count_context;
	ops->release_ectx_handler = release_context;
	ops->release_handler = release_item;
	commit_test_module_runs = commit_test_device_runs = item_releases =
		context_releases = 0;
	TEST_ASSERT_SUCCESS(
		dp_config_deliver_gen(dp, &unused), "unused delivery"
	);
	TEST_ASSERT_EQUAL(commit_test_module_runs, 0, "unused module");
	TEST_ASSERT_EQUAL(commit_test_device_runs, 0, "unused device");
	TEST_ASSERT_SUCCESS(commit_test_gen_init(dp, &first, 2), "first");
	TEST_ASSERT_SUCCESS(
		commit_test_context(dp, &first, &module, &device),
		"first context"
	);
	refuse_device = true;
	TEST_ASSERT_EQUAL(
		dp_config_deliver_gen(dp, &first), -EPERM, "device refusal"
	);
	refuse_device = false;
	TEST_ASSERT_EQUAL(
		device.entity.dp_refcnt, 0, "refused device retained"
	);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs, 0, "module ran after refusal"
	);
	TEST_ASSERT_EQUAL(
		dp->completed_gen, 1, "device refusal advanced completion"
	);
	TEST_ASSERT_SUCCESS(dp_config_deliver_gen(dp, &first), "activation");
	dp_config_wait_for_gen(dp, &first);
	TEST_ASSERT_EQUAL(module.entity.dp_refcnt, 1, "repeat pass");
	TEST_ASSERT_SUCCESS(commit_test_gen_init(dp, &next, 3), "next");
	TEST_ASSERT_SUCCESS(
		commit_test_context(dp, &next, &module, &device), "next context"
	);
	refuse_context = true;
	TEST_ASSERT_EQUAL(dp_config_deliver_gen(dp, &next), -EIO, "refusal");
	TEST_ASSERT_EQUAL(dp->completed_gen, 2, "refusal advanced completion");
	TEST_ASSERT_EQUAL(module.entity.dp_refcnt, 1, "retained module");
	TEST_ASSERT_EQUAL(device.entity.dp_refcnt, 1, "device rollback");
	TEST_ASSERT_EQUAL(context_releases, 0, "failed hook got a release");
	TEST_ASSERT_EQUAL(item_releases, 0, "refusal released live item");
	refuse_context = false;
	TEST_ASSERT_SUCCESS(dp_config_deliver_gen(dp, &next), "retry");
	TEST_ASSERT_EQUAL(
		commit_test_module_runs, 1, "retained module recommitted"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs, 1, "retained device recommitted"
	);
	TEST_ASSERT_EQUAL(context_releases, 1, "old context release");
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(dp, &replaced, 4), "replacement"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			dp, &replaced, &replacement, commit_test_module_count
		),
		"replace module"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_context(dp, &replaced, &replacement, &device),
		"replacement context"
	);
	TEST_ASSERT_SUCCESS(dp_config_deliver_gen(dp, &replaced), "replace");
	TEST_ASSERT_EQUAL(commit_test_module_runs, 2, "replacement commit");
	TEST_ASSERT_EQUAL(context_releases, 2, "replacement context release");
	TEST_ASSERT_EQUAL(item_releases, 1, "dropped module release");
	TEST_ASSERT_EQUAL(
		module.entity.dp_refcnt, 0, "dropped module retained"
	);
	TEST_ASSERT_EQUAL(replacement.entity.dp_refcnt, 1, "new reference");
	dp_config_release_active(dp);
	dp_config_release_active(dp);
	TEST_ASSERT_EQUAL(replacement.entity.dp_refcnt, 0, "shutdown module");
	TEST_ASSERT_EQUAL(device.entity.dp_refcnt, 0, "shutdown device");
	pthread_mutex_destroy(dp_config_external_round_lock(dp));
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

static int object_commits;
static int object_context_releases;
static int object_releases;
static int reject_worker;
static bool hold_cleanup;
static bool in_cleanup;

static int
acquire_object(struct dp_config *dp, struct cp_object *item) {
	(void)dp;
	(void)item;
	++object_commits;
	return 0;
}

static int
acquire_object_context(struct object_ectx *ctx, struct cp_object *item) {
	(void)item;
	return ctx->worker_idx == (uint64_t)reject_worker ? -EIO : 0;
}

static void
drop_object_context(struct object_ectx *ctx, struct cp_object *item) {
	(void)ctx;
	(void)item;
	++object_context_releases;
}

static void
drop_object(struct dp_config *dp, struct cp_object *item) {
	(void)dp;
	(void)item;
	++object_releases;
	if (__atomic_load_n(&hold_cleanup, __ATOMIC_ACQUIRE)) {
		__atomic_store_n(&in_cleanup, true, __ATOMIC_RELEASE);
		while (__atomic_load_n(&hold_cleanup, __ATOMIC_ACQUIRE)) {
			sched_yield();
		}
	}
}

static void *
assign_once(void *arg) {
	dp_config_prepare_proposal(arg);
	return NULL;
}

// A worker can lag behind publication and cleanup can lag behind the last
// worker. Neither interval allows the control plane to reclaim storage.
static int
test_instance_completion(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "instance", 1),
		"fixture init"
	);
	struct dp_config *dp = &fixture.dp_config;
	struct cp_config cp = {0};
	SET_OFFSET_OF(&dp->cp_config, &cp);
	struct dp_object ops = {
		.commit_handler = acquire_object,
		.commit_ectx_handler = acquire_object_context,
		.release_ectx_handler = drop_object_context,
		.release_handler = drop_object,
	};
	SET_OFFSET_OF(&dp->dp_objects, &ops);
	dp->object_count = 1;
	struct cp_config_gen active, next;
	TEST_ASSERT_SUCCESS(commit_test_gen_init(dp, &active, 1), "active");
	TEST_ASSERT_SUCCESS(commit_test_gen_init(dp, &next, 2), "successor");
	struct dp_worker worker[2] = {0};
	struct dp_worker *workers[2];
	struct cp_object object = {0};
	struct object_ectx contexts[2] = {0};
	struct object_ectx *objects[2];
	struct config_gen_ectx *old_roots[2], *new_roots[2];
	SET_OFFSET_OF(&active.config_gen_ectxs, &old_roots[0]);
	SET_OFFSET_OF(&next.config_gen_ectxs, &new_roots[0]);
	SET_OFFSET_OF(&dp->workers, &workers[0]);
	active.config_gen_ectx_count = next.config_gen_ectx_count =
		dp->worker_count = 2;
	for (uint64_t idx = 0; idx < 2; ++idx) {
		struct config_gen_ectx *old =
			memory_balloc(&dp->memory_context, sizeof(*old));
		struct config_gen_ectx *fresh =
			memory_balloc(&dp->memory_context, sizeof(*fresh));
		TEST_ASSERT(old && fresh, "context allocation");
		memset(old, 0, sizeof(*old));
		memset(fresh, 0, sizeof(*fresh));
		old->gen = active.gen;
		fresh->gen = next.gen;
		SET_OFFSET_OF(&old->cp_config_gen, &active);
		SET_OFFSET_OF(&fresh->cp_config_gen, &next);
		SET_OFFSET_OF(old_roots + idx, old);
		SET_OFFSET_OF(new_roots + idx, fresh);
		SET_OFFSET_OF(workers + idx, worker + idx);
		contexts[idx].worker_idx = idx;
		SET_OFFSET_OF(&contexts[idx].cp_object, &object);
		SET_OFFSET_OF(objects + idx, contexts + idx);
		SET_OFFSET_OF(&old->objects, objects + idx);
		old->object_count = 1;
		worker[idx].gen = active.gen;
	}
	reject_worker = 1;
	TEST_ASSERT_EQUAL(
		dp_config_prepare_gen(dp, &active),
		-EIO,
		"second worker refused"
	);
	TEST_ASSERT_EQUAL(active.verdict.worker, 1, "refusing worker");
	TEST_ASSERT_EQUAL(
		object.entity.dp_refcnt, 0, "partial worker rollback"
	);
	TEST_ASSERT_EQUAL(
		object_context_releases, 1, "only the completed worker unwinds"
	);
	TEST_ASSERT_EQUAL(
		object_releases, 1, "rollback releases the item once"
	);
	reject_worker = -1;
	dp_config_assign_worker_ectxs(dp, &active);
	TEST_ASSERT_EQUAL(
		object_commits, 2, "retry shares one commit across workers"
	);
	TEST_ASSERT_EQUAL(
		object.entity.dp_refcnt, 2, "one reference per worker"
	);
	cp_config_publish_gen(&cp, &active);
	dp->completed_gen = active.gen;
	next.verdict.state = CP_CONFIG_GEN_VERDICT_PENDING;
	ATOMIC_SET_OFFSET_OF(&cp.proposal, &next);
	hold_cleanup = true;
	pthread_t thread;
	alarm(10);
	TEST_ASSERT_SUCCESS(
		pthread_create(&thread, NULL, assign_once, dp), "start assigner"
	);
	for (uint64_t idx = 0; idx < 2; ++idx) {
		while (ATOMIC_ADDR_OF(&worker[idx].config_gen_ectx) !=
		       ADDR_OF(new_roots + idx)) {
			sched_yield();
		}
		TEST_ASSERT(
			cp_config_current_gen(&cp) == &next,
			"publication precedes assignment"
		);
		TEST_ASSERT_EQUAL(
			__atomic_load_n(&dp->completed_gen, __ATOMIC_ACQUIRE),
			1,
			"early completion"
		);
		TEST_ASSERT(
			!__atomic_load_n(&in_cleanup, __ATOMIC_ACQUIRE),
			"premature release"
		);
		__atomic_store_n(&worker[idx].gen, next.gen, __ATOMIC_RELEASE);
	}
	while (!__atomic_load_n(&in_cleanup, __ATOMIC_ACQUIRE)) {
		sched_yield();
	}
	TEST_ASSERT_EQUAL(
		__atomic_load_n(&dp->completed_gen, __ATOMIC_ACQUIRE),
		1,
		"completion inside release"
	);
	__atomic_store_n(&hold_cleanup, false, __ATOMIC_RELEASE);
	pthread_join(thread, NULL);
	alarm(0);
	TEST_ASSERT_EQUAL(dp->completed_gen, 2, "missing completion");
	TEST_ASSERT_EQUAL(object.entity.dp_refcnt, 0, "object retained");
	TEST_ASSERT_EQUAL(
		object_context_releases, 3, "missing context release"
	);
	TEST_ASSERT_EQUAL(
		object_releases, 2, "last reference releases the item"
	);
	dp_config_release_active(dp);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

static int
test_null_gen_commits_nothing(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	TEST_ASSERT_SUCCESS(
		dp_config_prepare_gen(cfg, NULL), "absent generation refused"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

static int
test_wait_completes_on_real_worker(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct cp_config_gen gen;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen, 9), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen, &cp_module, commit_test_module_count
		),
		"add module failed"
	);
	dp_config_prepare_gen(cfg, &gen);

	// Leave the worker in the state the assigner and the worker
	// itself produce after a delivery: it holds the generation's
	// context (released store, as the assigner writes it) and has
	// acknowledged the generation.
	struct dp_worker worker;
	TEST_ASSERT_SUCCESS(
		commit_test_wire_worker(cfg, &worker), "worker wiring failed"
	);
	struct config_gen_ectx *config_gen_ectx =
		(struct config_gen_ectx *)memory_balloc(
			&cfg->memory_context, sizeof(struct config_gen_ectx)
		);
	TEST_ASSERT_NOT_NULL(config_gen_ectx, "ectx alloc failed");
	memset(config_gen_ectx, 0, sizeof(*config_gen_ectx));
	struct config_gen_ectx **config_gen_ectxs =
		(struct config_gen_ectx **)memory_balloc(
			&cfg->memory_context, sizeof(struct config_gen_ectx *)
		);
	TEST_ASSERT_NOT_NULL(config_gen_ectxs, "ectx array alloc failed");
	SET_OFFSET_OF(config_gen_ectxs, config_gen_ectx);
	SET_OFFSET_OF(&gen.config_gen_ectxs, config_gen_ectxs);
	gen.config_gen_ectx_count = 1;
	ATOMIC_SET_OFFSET_OF(&worker.config_gen_ectx, config_gen_ectx);
	worker.gen = gen.gen;

	// Watchdog: a broken observation must fail the suite, not hang it.
	alarm(10);
	dp_config_wait_for_gen(cfg, &gen);
	alarm(0);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Checks whether any mapping in procfs backed by the given file descriptor
// overlaps the half-open virtual address range.
static int
commit_test_has_fd_vma(int fd, const void *start, size_t len) {
	struct stat st;
	if (fstat(fd, &st) != 0) {
		return -1;
	}
	FILE *fp = fopen("/proc/self/maps", "r");
	if (fp == NULL) {
		return -1;
	}
	uintptr_t range_start = (uintptr_t)start;
	uintptr_t range_end = range_start + len;
	int found = 0;
	char line[512];
	while (fgets(line, sizeof(line), fp) != NULL) {
		unsigned long long vma_start = 0;
		unsigned long long vma_end = 0;
		unsigned long long offset = 0;
		unsigned long long inode = 0;
		char perms[8];
		char dev[32];
		if (sscanf(line,
			   "%llx-%llx %7s %llx %31s %llu",
			   &vma_start,
			   &vma_end,
			   perms,
			   &offset,
			   dev,
			   &inode) != 6) {
			continue;
		}
		if (inode == (unsigned long long)st.st_ino &&
		    (uintptr_t)vma_start < range_end &&
		    range_start < (uintptr_t)vma_end) {
			found = 1;
			break;
		}
	}
	fclose(fp);
	return found;
}

// A shared mapping stays readable until both workers leave the generation.
static int
commit_test_vmap_release_order(bool worker0_first) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	long raw_page = sysconf(_SC_PAGESIZE);
	TEST_ASSERT(raw_page > 0, "invalid host page size");
	const size_t page = (size_t)raw_page;
	const size_t backing_size = 8 * page;

	int fd = memfd_create("commit_test_vmap", MFD_CLOEXEC);
	TEST_ASSERT(fd >= 0, "memfd_create failed");
	TEST_ASSERT_SUCCESS(ftruncate(fd, (off_t)backing_size), "ftruncate");

	uint8_t *backing = mmap(
		NULL, backing_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
	TEST_ASSERT(backing != MAP_FAILED, "mmap backing failed");

	TEST_ASSERT_SUCCESS(
		dp_vmap_attach_storage(cfg, fd, backing, 0, backing_size),
		"dp_vmap_attach_storage failed"
	);

	// Seed pages 4 and 2 out of order so stitched reads prove MMU aliasing.
	backing[4 * page] = 0x11;
	backing[4 * page + page - 1] = 0x22;
	backing[2 * page] = 0x33;
	backing[2 * page + page - 1] = 0x44;

	struct shm_vmap_extent *extents =
		(struct shm_vmap_extent *)(backing + page);
	SET_OFFSET_OF(&extents[0].block, backing + 4 * page);
	extents[0].bytes = page;
	SET_OFFSET_OF(&extents[1].block, backing + 2 * page);
	extents[1].bytes = page;

	struct shm_vmap_desc *desc =
		(struct shm_vmap_desc *)(backing + 3 * page);
	memset(desc, 0, sizeof(*desc));
	SET_OFFSET_OF(&desc->extents, extents);
	desc->extent_count = 2;
	desc->elem_len = 2 * page;

	struct cp_config_gen gen1;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen1, 1), "gen1 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen1, &cp_module, NULL),
		"add module failed"
	);
	SET_OFFSET_OF(&cp_module.entity.vmaps, desc);
	cp_module.entity.vmap_extent_count = 2;

	// Wire two real workers both running generation 1.
	struct dp_worker w0;
	struct dp_worker w1;
	memset(&w0, 0, sizeof(w0));
	memset(&w1, 0, sizeof(w1));
	w0.gen = 1;
	w1.gen = 1;
	struct dp_worker **workers = (struct dp_worker **)memory_balloc(
		&cfg->memory_context, 2 * sizeof(struct dp_worker *)
	);
	TEST_ASSERT_NOT_NULL(workers, "worker array alloc failed");
	SET_OFFSET_OF(&workers[0], &w0);
	SET_OFFSET_OF(&workers[1], &w1);
	SET_OFFSET_OF(&cfg->workers, &workers[0]);
	cfg->worker_count = 2;

	struct cp_config cp = {0};
	SET_OFFSET_OF(&cfg->cp_config, &cp);
	struct cp_device device;
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(cfg, &gen1, &device, NULL), "device"
	);
	struct config_gen_ectx *roots[2];
	for (int i = 0; i < 2; i++) {
		TEST_ASSERT_SUCCESS(
			commit_test_context(cfg, &gen1, &cp_module, &device),
			"context"
		);
		SET_OFFSET_OF(&roots[i], cp_config_gen_worker_ectx(&gen1, 0));
	}
	SET_OFFSET_OF(&gen1.config_gen_ectxs, &roots[0]);
	gen1.config_gen_ectx_count = 2;
	dp_config_assign_worker_ectxs(cfg, &gen1);
	TEST_ASSERT_EQUAL(
		cp_module.entity.dp_refcnt,
		2,
		"both workers acquired the module"
	);
	void *resolved = NULL;
	uint64_t resolved_bytes = 0;
	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(
			&cp_module.entity, desc, &resolved, &resolved_bytes
		),
		0,
		"dp_vmap_resolve failed"
	);
	uint8_t *view = resolved;
	TEST_ASSERT_NOT_NULL(view, "dp_vmap_resolve returned NULL");

	// Drop the module in generation 2 and hold back worker
	// acknowledgements.
	struct cp_config_gen gen2;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen2, 2), "gen2 init failed"
	);
	gen2.verdict.state = CP_CONFIG_GEN_VERDICT_PENDING;
	ATOMIC_SET_OFFSET_OF(&cp.proposal, &gen2);
	pthread_t thread;
	alarm(10);
	TEST_ASSERT_SUCCESS(
		pthread_create(&thread, NULL, assign_once, cfg), "assign"
	);
	while (ATOMIC_ADDR_OF(&w0.config_gen_ectx) != NULL ||
	       ATOMIC_ADDR_OF(&w1.config_gen_ectx) != NULL) {
		sched_yield();
	}

	// Advance only one worker and confirm the old view remains mapped and
	// readable while the other worker still lags at generation 1.
	struct dp_worker *first = worker0_first ? &w0 : &w1;
	struct dp_worker *second = worker0_first ? &w1 : &w0;
	__atomic_store_n(&first->gen, 2, __ATOMIC_RELEASE);
	struct dp_vmap_stats stats;
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(
		stats.active_entities, 1, "release must wait for both workers"
	);
	TEST_ASSERT_EQUAL(
		stats.munmap_calls, 0, "must not unmap before min(worker->gen)"
	);
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, view, 2 * page),
		1,
		"retired reservation must stay mapped while a worker lags"
	);
	TEST_ASSERT_EQUAL(view[0], 0x11, "lagging read extent 0 start");
	TEST_ASSERT_EQUAL(view[page - 1], 0x22, "lagging read extent 0 end");
	TEST_ASSERT_EQUAL(view[page], 0x33, "lagging read extent 1 start");
	TEST_ASSERT_EQUAL(
		view[2 * page - 1], 0x44, "lagging read extent 1 end"
	);

	__atomic_store_n(&second->gen, 2, __ATOMIC_RELEASE);
	TEST_ASSERT_SUCCESS(pthread_join(thread, NULL), "join");
	alarm(0);
	dp_config_release_active(cfg);
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(
		stats.active_entities, 0, "expected no active mounts"
	);
	TEST_ASSERT_EQUAL(stats.munmap_calls, 1, "expected 1 batched munmap");
	TEST_ASSERT_EQUAL(stats.mount_count, 1, "one shared mount");
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, view, 2 * page),
		0,
		"entire reservation must disappear from /proc/self/maps after "
		"release"
	);

	dp_vmap_detach_storage(cfg);
	munmap(backing, backing_size);
	close(fd);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that mapping release waits until every worker
// acknowledges the retirement generation across both acknowledgement orders.
static int
test_vmap_release_waits_for_slowest_worker(void) {
	if (commit_test_vmap_release_order(false) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	return commit_test_vmap_release_order(true);
}

// View the joined module's commit handler resolves for its descriptor, and
// the status of that resolve.
static uint8_t *commit_test_joined_view;
static int commit_test_joined_rc;

static int
commit_test_resolve_joined(
	struct dp_config *dp_config, struct cp_module *cp_module
) {
	void *resolved = NULL;
	uint64_t resolved_bytes = 0;
	(void)dp_config;
	commit_test_joined_rc = dp_vmap_resolve(
		&cp_module->entity,
		ADDR_OF(&cp_module->entity.vmaps),
		&resolved,
		&resolved_bytes
	);
	commit_test_joined_view = resolved;
	return 0;
}

// Verifies that the descriptor of an entity the next generation drops can
// join a new entity of that generation, as on a handover or when an in-place
// delete frees memory the next generation reuses.
//
// Mounts belong to each entity, so the descriptor resolves to a
// fresh reservation over its new extents, already when module commit runs,
// while the retired one keeps the old view for lagging workers.
static int
test_vmap_descriptor_joins_new_entity(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test_join", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	long raw_page = sysconf(_SC_PAGESIZE);
	TEST_ASSERT(raw_page > 0, "invalid host page size");
	const size_t page = (size_t)raw_page;
	const size_t backing_size = 8 * page;

	int fd = memfd_create("commit_test_vmap_join", MFD_CLOEXEC);
	TEST_ASSERT(fd >= 0, "memfd_create failed");
	TEST_ASSERT_SUCCESS(ftruncate(fd, (off_t)backing_size), "ftruncate");
	uint8_t *backing = mmap(
		NULL, backing_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
	TEST_ASSERT(backing != MAP_FAILED, "mmap backing failed");
	TEST_ASSERT_SUCCESS(
		dp_vmap_attach_storage(cfg, fd, backing, 0, backing_size),
		"dp_vmap_attach_storage failed"
	);

	// Pages 4 and 2 back the dropped entity. Pages 5 and 6 back the new
	// one.
	backing[4 * page] = 0x11;
	backing[2 * page] = 0x33;
	backing[5 * page] = 0x55;
	backing[5 * page + page - 1] = 0x66;
	backing[6 * page] = 0x77;
	backing[6 * page + page - 1] = 0x88;

	struct shm_vmap_extent *extents =
		(struct shm_vmap_extent *)(backing + page);
	SET_OFFSET_OF(&extents[0].block, backing + 4 * page);
	extents[0].bytes = page;
	SET_OFFSET_OF(&extents[1].block, backing + 2 * page);
	extents[1].bytes = page;

	struct shm_vmap_desc *desc =
		(struct shm_vmap_desc *)(backing + 3 * page);
	memset(desc, 0, sizeof(*desc));
	SET_OFFSET_OF(&desc->extents, extents);
	desc->extent_count = 2;
	desc->elem_len = 2 * page;

	struct cp_config_gen gen1;
	struct cp_module dropped;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen1, 1), "gen1 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen1, &dropped, NULL),
		"add dropped module failed"
	);
	SET_OFFSET_OF(&dropped.entity.vmaps, desc);
	dropped.entity.vmap_extent_count = 2;

	struct cp_device device;
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(cfg, &gen1, &device, NULL), "device"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_context(cfg, &gen1, &dropped, &device),
		"original context"
	);
	cfg->worker_count = 1;
	TEST_ASSERT_SUCCESS(
		dp_config_prepare_gen(cfg, &gen1), "original mount"
	);
	void *resolved = NULL;
	uint64_t resolved_bytes = 0;
	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(
			&dropped.entity, desc, &resolved, &resolved_bytes
		),
		0,
		"old view resolve failed"
	);
	uint8_t *old_view = resolved;
	TEST_ASSERT_NOT_NULL(old_view, "old view NULL");
	TEST_ASSERT_EQUAL(old_view[0], 0x11, "old view extent 0 start");
	TEST_ASSERT_EQUAL(old_view[page], 0x33, "old view extent 1 start");

	// Generation 2 drops the entity and links its descriptor, now pointing
	// at other pages, onto a new entity.
	SET_OFFSET_OF(&extents[0].block, backing + 5 * page);
	SET_OFFSET_OF(&extents[1].block, backing + 6 * page);
	struct cp_config_gen gen2;
	struct cp_module joined;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen2, 2), "gen2 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen2, &joined, commit_test_resolve_joined
		),
		"add joined module failed"
	);
	SET_OFFSET_OF(&joined.entity.vmaps, desc);
	joined.entity.vmap_extent_count = 2;
	TEST_ASSERT_SUCCESS(
		commit_test_context(cfg, &gen2, &joined, &device),
		"joined context"
	);
	TEST_ASSERT_SUCCESS(dp_config_prepare_gen(cfg, &gen2), "joined mount");

	struct dp_vmap_stats stats;
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.active_entities, 2, "both reservations live");
	TEST_ASSERT_EQUAL(stats.mount_count, 2, "new entity must mount");
	TEST_ASSERT_EQUAL(stats.munmap_calls, 0, "old context still held");

	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(
			&joined.entity, desc, &resolved, &resolved_bytes
		),
		0,
		"new view resolve failed"
	);
	uint8_t *new_view = resolved;
	TEST_ASSERT_NOT_NULL(new_view, "new view NULL");
	TEST_ASSERT(
		new_view != old_view,
		"new entity must not reuse the retired reservation"
	);
	TEST_ASSERT_EQUAL(new_view[0], 0x55, "new view extent 0 start");
	TEST_ASSERT_EQUAL(new_view[page - 1], 0x66, "new view extent 0 end");
	TEST_ASSERT_EQUAL(new_view[page], 0x77, "new view extent 1 start");
	TEST_ASSERT_EQUAL(
		new_view[2 * page - 1], 0x88, "new view extent 1 end"
	);
	TEST_ASSERT_EQUAL(
		commit_test_joined_rc, 0, "module commit resolve failed"
	);
	TEST_ASSERT(
		commit_test_joined_view == new_view,
		"module commit must resolve the new mount"
	);
	TEST_ASSERT_EQUAL(old_view[0], 0x11, "retired view keeps old pages");
	TEST_ASSERT_EQUAL(old_view[page], 0x33, "retired view keeps old pages");

	config_gen_ectx_release(cfg, cp_config_gen_worker_ectx(&gen1, 0));
	TEST_ASSERT_SUCCESS(
		dp_vmap_resolve(
			&joined.entity, desc, &resolved, &resolved_bytes
		),
		"replacement after release"
	);
	TEST_ASSERT(resolved == new_view, "old release changed replacement");
	dp_config_release_active(cfg);
	dp_config_release_active(cfg);
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "shutdown stats");
	TEST_ASSERT_EQUAL(stats.munmap_calls, 2, "one unmap per owner");
	dp_vmap_detach_storage(cfg);
	munmap(backing, backing_size);
	close(fd);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that an actual extent mapping error refuses the generation.
//
// Sealing the backing file against new writable mappings after attachment
// lets the reservation succeed and makes the mapping of the two extents,
// adjacent pages that form one run, fail with EPERM. The refusal names the
// module, leaves no mount behind and records no commit.
static int
test_vmap_mmap_failure_refuses_with_errno(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;
	long raw_page = sysconf(_SC_PAGESIZE);
	TEST_ASSERT(raw_page > 0, "invalid host page size");
	const size_t page = (size_t)raw_page;
	const size_t backing_size = 6 * page;
	int fd = memfd_create(
		"commit_test_vmap_sealed", MFD_CLOEXEC | MFD_ALLOW_SEALING
	);
	TEST_ASSERT(fd >= 0, "memfd_create failed");
	TEST_ASSERT_SUCCESS(ftruncate(fd, (off_t)backing_size), "ftruncate");
	uint8_t *backing = mmap(
		NULL, backing_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
	TEST_ASSERT(backing != MAP_FAILED, "mmap backing failed");
	TEST_ASSERT_SUCCESS(
		dp_vmap_attach_storage(cfg, fd, backing, 0, backing_size),
		"dp_vmap_attach_storage failed"
	);

	struct shm_vmap_extent *extents =
		(struct shm_vmap_extent *)(backing + page);
	SET_OFFSET_OF(&extents[0].block, backing + 4 * page);
	extents[0].bytes = page;
	SET_OFFSET_OF(&extents[1].block, backing + 5 * page);
	extents[1].bytes = page;

	struct shm_vmap_desc *desc =
		(struct shm_vmap_desc *)(backing + 3 * page);
	memset(desc, 0, sizeof(*desc));
	SET_OFFSET_OF(&desc->extents, extents);
	desc->extent_count = 2;
	desc->elem_len = 2 * page;

	struct cp_config_gen gen1;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen1, 1), "gen1 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen1, &cp_module, NULL),
		"add module failed"
	);
	SET_OFFSET_OF(&cp_module.entity.vmaps, desc);
	cp_module.entity.vmap_extent_count = 2;

	struct cp_device device;
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(cfg, &gen1, &device, NULL), "device"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_context(cfg, &gen1, &cp_module, &device), "context"
	);
	cfg->worker_count = 1;

	// Seal the backing file so extent mapping fails with EPERM.
	TEST_ASSERT_SUCCESS(
		fcntl(fd, F_ADD_SEALS, F_SEAL_FUTURE_WRITE), "seal failed"
	);
	TEST_ASSERT_EQUAL(
		dp_config_prepare_gen(cfg, &gen1),
		-EPERM,
		"the mapping error must refuse the generation with its errno"
	);
	TEST_ASSERT_EQUAL(
		gen1.verdict.kind,
		CP_CONFIG_GEN_VERDICT_MODULE,
		"the refusal must name the module"
	);
	TEST_ASSERT(
		strcmp(gen1.verdict.type, "test") == 0 &&
			strcmp(gen1.verdict.name, "m0") == 0,
		"the refusal must name the module type and name"
	);
	TEST_ASSERT_EQUAL(
		cfg->committed_gen_seq, 0, "a refusal must record no commit"
	);
	struct dp_vmap_stats stats;
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.active_entities, 0, "no mount may stay");
	TEST_ASSERT_EQUAL(stats.mount_count, 0, "no mount may be counted");
	TEST_ASSERT_EQUAL(
		stats.mmap_calls, 0, "a refused mount must count no calls"
	);

	dp_vmap_detach_storage(cfg);
	munmap(backing, backing_size);
	close(fd);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");

	LOG(INFO, "=== Starting Commit Test Suite ===");

	struct {
		const char *name;
		int (*fn)(void);
	} tests[] = {
		{"context_lifecycle", test_context_lifecycle},
		{"instance_completion", test_instance_completion},
		{"null_gen_commits_nothing", test_null_gen_commits_nothing},

		{"wait_completes_on_real_worker",
		 test_wait_completes_on_real_worker},
		{"vmap_release_waits_for_slowest_worker",
		 test_vmap_release_waits_for_slowest_worker},
		{"vmap_descriptor_joins_new_entity",
		 test_vmap_descriptor_joins_new_entity},
		{"vmap_mmap_failure_refuses_with_errno",
		 test_vmap_mmap_failure_refuses_with_errno},
	};

	size_t total = sizeof(tests) / sizeof(tests[0]);
	size_t failed = 0;

	for (size_t idx = 0; idx < total; ++idx) {
		LOG(INFO,
		    "[%zu/%zu] running %s...",
		    idx + 1,
		    total,
		    tests[idx].name);
		if (tests[idx].fn() != TEST_SUCCESS) {
			LOG(ERROR, "%s FAILED", tests[idx].name);
			++failed;
		} else {
			LOG(INFO, "%s passed", tests[idx].name);
		}
	}

	if (failed == 0) {
		LOG(INFO, "=== All %zu commit tests passed! ===", total);
	} else {
		LOG(ERROR, "=== %zu/%zu commit tests failed ===", failed, total
		);
	}

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
