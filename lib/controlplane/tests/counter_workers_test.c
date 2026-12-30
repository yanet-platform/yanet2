/*
 * Tests for per-worker counter reads under divergent registries.
 *
 * Every worker's config_gen_ectx owns its own counter storage registry,
 * and those registries may hold different storages. The per-worker read
 * returns each worker's matched set independently; the union across
 * workers lives in the Go bindings. The worker-counter read follows the
 * same shape: each call snapshots one worker's own storage of the
 * shared worker-counter registry, selected by the worker index.
 *
 * Divergence is produced by writing distinct values into the two workers'
 * pipeline storages and by registering an extra tagged storage in only
 * one worker's registry. The same live registry also exercises the
 * exact-resolution index: growth, rehash stability, duplicate rejection
 * and the split from the pattern query.
 *
 * Generations share the slots workers count into, so a read must not
 * return what it walked under a generation an update has replaced. The
 * overtaken reads publish from inside the walk, on the reading thread, so
 * every interleaving is exact.
 */

#include "api/agent.h"
#include "api/counter.h"

#include "common/memory.h"
#include "common/memory_address.h"
#include "common/test_assert.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_pipeline.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/worker/counters.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"

#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CW_TEST_MEMORY_LIMIT (4u * 1024u * 1024u)

#define CW_WORKER_COUNT 2
#define CW_W0_INPUT 0x10
#define CW_W1_INPUT 0x20
#define CW_W1_EXTRA_0 0xAA
#define CW_W1_EXTRA_1 0xBB
#define CW_W0_WORKER 0x30
#define CW_W1_WORKER 0x40

static int
install_empty_pipeline(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *name
) {
	yanet_error *err = NULL;
	struct cp_pipeline_config *cfg =
		calloc(1, sizeof(struct cp_pipeline_config));
	TEST_ASSERT_NOT_NULL(cfg, "failed to allocate pipeline config");
	strncpy(cfg->name, name, CP_PIPELINE_NAME_LEN - 1);
	cfg->length = 0;
	struct cp_pipeline_config *cfgs[] = {cfg};
	int rc =
		cp_config_update_pipelines(dp_config, cp_config, 1, cfgs, &err);
	free(cfg);
	TEST_ASSERT_SUCCESS(
		rc,
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	return TEST_SUCCESS;
}

static int
install_device(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *name,
	const char *input_pipeline
) {
	yanet_error *err = NULL;
	struct bare_device_pipeline input = {
		.name = input_pipeline,
		.weight = 1,
	};
	struct bare_device_config config = {
		.type = "plain",
		.name = name,
		.input_pipelines = &input,
		.input_count = 1,
	};
	struct cp_device *dev = bare_device_new(agent, &config, &err);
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
	return TEST_SUCCESS;
}

// Index of a counter in a storage's registry, or COUNTER_INVALID when the
// registry does not carry the name.
static uint64_t
counter_index_by_name(struct counter_storage *storage, const char *name) {
	struct counter_registry *registry = ADDR_OF(&storage->registry);
	for (uint64_t idx = 0; idx < registry->count; ++idx) {
		struct counter *counter = counter_registry_get(registry, idx);
		if (strcmp(counter->name, name) == 0) {
			return idx;
		}
	}
	return COUNTER_INVALID;
}

// Write value into the first slot of a counter named name in a worker's
// pipeline storage, so the two workers report different snapshots.
static int
write_pipeline_counter(
	struct config_gen_ectx *ectx, const char *counter_name, uint64_t value
) {
	struct cp_config_counter_storage_registry *registry =
		ADDR_OF(&ectx->counter_storage_registry);
	struct counter_storage *storage =
		cp_config_counter_storage_registry_lookup_pipeline(
			registry, "dev0", "pipe0"
		);
	TEST_ASSERT_NOT_NULL(
		storage, "no pipeline counter storage in the worker registry"
	);

	uint64_t idx = counter_index_by_name(storage, counter_name);
	TEST_ASSERT(
		idx != COUNTER_INVALID,
		"counter '%s' not found in the pipeline registry",
		counter_name
	);

	uint64_t *values =
		counter_handle_get_value(counter_get_value_handle(idx, storage)
		);
	values[0] = value;
	return TEST_SUCCESS;
}

// Write value into the first slot of a counter named name in a worker's
// own storage of the shared worker-counter registry, so the two workers
// report different snapshots through the worker-counter read.
static int
write_worker_counter(
	struct dp_config *dp_config,
	uint64_t worker_idx,
	const char *counter_name,
	uint64_t value
) {
	struct counter_storage **storages =
		ADDR_OF(&dp_config->worker_counter_storages);
	struct counter_storage *storage = ADDR_OF(storages + worker_idx);

	uint64_t idx = counter_index_by_name(storage, counter_name);
	TEST_ASSERT(
		idx != COUNTER_INVALID,
		"counter '%s' not found in the worker counter registry",
		counter_name
	);

	uint64_t *values =
		counter_handle_get_value(counter_get_value_handle(idx, storage)
		);
	values[0] = value;
	return TEST_SUCCESS;
}

// Register a tagged storage carrying one counter in a single worker's
// registry, with marker values in both of the counter's slots.
static int
insert_worker1_extra_storage(struct cp_config *cp_config) {
	yanet_error *err = NULL;
	struct memory_context *memory_context =
		&cp_config->counter_storage_memory_context;

	struct counter_registry *registry = (struct counter_registry *)
		memory_balloc(memory_context, sizeof(*registry));
	TEST_ASSERT_NOT_NULL(
		registry, "failed to allocate the extra counter registry"
	);
	memset(registry, 0, sizeof(*registry));
	TEST_ASSERT_SUCCESS(
		counter_registry_init(registry, memory_context),
		"failed to init the extra counter registry"
	);

	uint64_t counter_id =
		counter_registry_register(registry, "w1_only", 2, &err);
	TEST_ASSERT(
		counter_id != COUNTER_INVALID,
		"failed to register the extra counter: %s",
		err ? yanet_error_message(err) : "?"
	);

	// Assign the counter's pool offset, the same way every config upsert
	// links a registry before a storage is spawned from it.
	TEST_ASSERT_SUCCESS(
		counter_registry_link(registry, NULL, &err),
		"failed to link the extra counter registry: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct counter_storage *storage =
		counter_storage_spawn(memory_context, NULL, registry);
	TEST_ASSERT_NOT_NULL(storage, "failed to spawn the extra storage");

	uint64_t *values = counter_handle_get_value(
		counter_get_value_handle(counter_id, storage)
	);
	values[0] = CW_W1_EXTRA_0;
	values[1] = CW_W1_EXTRA_1;

	struct counter_tag tags[] = {
		{.key = "object_type", .value = "extra"},
		{.key = "object_name", .value = "w1"},
		{.key = "kind", .value = "object"},
	};

	struct cp_config_gen *config_gen = cp_config_gen_acquire(cp_config);

	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(config_gen, 1);
	TEST_ASSERT_NOT_NULL(ectx, "worker 1 has no execution context");

	TEST_ASSERT_SUCCESS(
		cp_config_counter_storage_registry_insert(
			ADDR_OF(&ectx->counter_storage_registry),
			tags,
			3,
			storage,
			&err
		),
		"failed to insert the extra storage: %s",
		err ? yanet_error_message(err) : "?"
	);

	cp_config_gen_release(cp_config, config_gen);
	return TEST_SUCCESS;
}

// Diverge the workers' registries: distinct pipeline values everywhere
// plus an extra storage only worker 1 knows about.
static int
make_workers_diverge(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config
) {
	TEST_ASSERT_SUCCESS(
		install_empty_pipeline(dp_config, cp_config, "pipe0"),
		"failed to install pipe0"
	);
	TEST_ASSERT_SUCCESS(
		install_device(agent, dp_config, cp_config, "dev0", "pipe0"),
		"failed to install dev0 with input pipeline pipe0"
	);

	struct cp_config_gen *config_gen = cp_config_gen_acquire(cp_config);

	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		struct config_gen_ectx *ectx =
			cp_config_gen_worker_ectx(config_gen, w_idx);
		TEST_ASSERT_NOT_NULL(
			ectx,
			"worker %lu has no execution context",
			(unsigned long)w_idx
		);
		uint64_t value = w_idx == 0 ? CW_W0_INPUT : CW_W1_INPUT;
		TEST_ASSERT_SUCCESS(
			write_pipeline_counter(ectx, "input", value),
			"failed to write worker %lu pipeline counter",
			(unsigned long)w_idx
		);
	}

	cp_config_gen_release(cp_config, config_gen);

	TEST_ASSERT_SUCCESS(
		insert_worker1_extra_storage(cp_config),
		"failed to register the worker-1-only storage"
	);
	return TEST_SUCCESS;
}

// Verifies that the per-worker read returns each worker's matched set
// independently: the worker-1-only storage shows up with its own values
// in worker 1's set and not at all in worker 0's.
static int
test_per_worker_sets(struct dp_config *dp_config) {
	struct counter_tag tags[] = {
		{.key = "object_type", .value = "extra"},
		{.key = "object_name", .value = "w1"},
		{.key = "kind", .value = "object"},
	};

	struct counter_worker_set_list *sets =
		yanet_get_counters_by_tags_per_worker(
			dp_config, tags, 3, NULL, NULL
		);
	TEST_ASSERT_NOT_NULL(
		sets, "yanet_get_counters_by_tags_per_worker returned NULL"
	);
	TEST_ASSERT_EQUAL(
		sets->worker_count, CW_WORKER_COUNT, "unexpected worker count"
	);

	struct counter_worker_set *set0 = yanet_get_counter_worker_set(sets, 0);
	struct counter_worker_set *set1 = yanet_get_counter_worker_set(sets, 1);
	TEST_ASSERT_NOT_NULL(set0, "worker 0 set is missing");
	TEST_ASSERT_NOT_NULL(set1, "worker 1 set is missing");
	TEST_ASSERT_EQUAL(0, set0->groups->group_count, "worker 0 matched");
	TEST_ASSERT_EQUAL(
		1, set1->groups->group_count, "worker 1 matched group count"
	);

	struct counter_group *group = yanet_get_counter_group(set1->groups, 0);
	TEST_ASSERT_NOT_NULL(group, "worker 1 set has no group");
	TEST_ASSERT_EQUAL(1, group->count, "worker 1 match count");

	// The whole storage folds into one block stating its tags once:
	// every registered tag is there, in the group and not per handle.
	TEST_ASSERT_EQUAL(3, group->tag_count, "worker 1 group tag count");
	int seen_object_name = 0;
	for (size_t i = 0; i < group->tag_count; ++i) {
		if (strcmp(group->tags[i].key, "object_name") == 0) {
			TEST_ASSERT(
				strcmp(group->tags[i].value, "w1") == 0,
				"object_name tag value is '%s', expected 'w1'",
				group->tags[i].value
			);
			seen_object_name = 1;
		}
	}
	TEST_ASSERT(seen_object_name, "object_name tag missing from group");

	struct counter_handle *handle = yanet_get_group_counter(group, 0);
	TEST_ASSERT_NOT_NULL(handle, "worker 1 group has no handle");
	TEST_ASSERT(
		strcmp(handle->name, "w1_only") == 0,
		"counter name is '%s', expected 'w1_only'",
		handle->name
	);
	TEST_ASSERT_EQUAL(2, handle->size, "counter size");
	TEST_ASSERT_EQUAL(
		CW_W1_EXTRA_0,
		yanet_get_counter_value(handle->values, 0),
		"worker 1 extra counter slot 0"
	);
	TEST_ASSERT_EQUAL(
		CW_W1_EXTRA_1,
		yanet_get_counter_value(handle->values, 1),
		"worker 1 extra counter slot 1"
	);

	TEST_ASSERT_NULL(
		yanet_get_counter_worker_set(sets, CW_WORKER_COUNT),
		"out-of-range worker set must return NULL"
	);

	yanet_counter_worker_set_list_free(sets);
	return TEST_SUCCESS;
}

// Verifies that a counter present in every worker's registry keeps each
// worker's own value in that worker's set: one read over both workers
// returns distinct snapshots for the shared counter.
static int
test_per_worker_shared_counter(struct dp_config *dp_config) {
	struct counter_tag tags[] = {
		{.key = "device", .value = "dev0"},
		{.key = "kind", .value = "pipeline"},
	};

	struct counter_worker_set_list *sets =
		yanet_get_counters_by_tags_per_worker(
			dp_config, tags, 2, NULL, NULL
		);
	TEST_ASSERT_NOT_NULL(
		sets, "yanet_get_counters_by_tags_per_worker returned NULL"
	);

	const uint64_t expected[CW_WORKER_COUNT] = {CW_W0_INPUT, CW_W1_INPUT};
	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		struct counter_worker_set *set =
			yanet_get_counter_worker_set(sets, w_idx);
		TEST_ASSERT_NOT_NULL(set, "worker set is missing");

		// The pipeline storage carries several counters, and they
		// all fold into one block stating the storage's tags once.
		TEST_ASSERT_EQUAL(
			1,
			set->groups->group_count,
			"worker %lu pipeline storage group count",
			(unsigned long)w_idx
		);
		struct counter_group *only_group =
			yanet_get_counter_group(set->groups, 0);
		TEST_ASSERT_NOT_NULL(
			only_group,
			"worker %lu has no group",
			(unsigned long)w_idx
		);
		TEST_ASSERT(
			only_group->count > 1,
			"the pipeline storage must fold several counters "
			"into one group"
		);

		struct counter_handle *handle = NULL;
		for (uint64_t g_idx = 0;
		     g_idx < set->groups->group_count && handle == NULL;
		     ++g_idx) {
			struct counter_group *group =
				yanet_get_counter_group(set->groups, g_idx);
			if (group == NULL) {
				break;
			}
			for (uint64_t idx = 0; idx < group->count; ++idx) {
				struct counter_handle *cur =
					yanet_get_group_counter(group, idx);
				if (cur != NULL &&
				    strcmp(cur->name, "input") == 0) {
					handle = cur;
					break;
				}
			}
		}
		TEST_ASSERT_NOT_NULL(
			handle,
			"worker %lu set lacks the input counter",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			expected[w_idx],
			yanet_get_counter_value(handle->values, 0),
			"worker %lu input value",
			(unsigned long)w_idx
		);
	}

	yanet_counter_worker_set_list_free(sets);
	return TEST_SUCCESS;
}

// Verifies that the worker-counter read snapshots only the named
// worker's storage: each worker reports its own written value, every
// worker carries the shared registry's full counter set, and an
// out-of-range worker index is refused.
static int
test_worker_counters_per_worker(struct dp_config *dp_config) {
	const uint64_t expected[CW_WORKER_COUNT] = {CW_W0_WORKER, CW_W1_WORKER};
	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		TEST_ASSERT_SUCCESS(
			write_worker_counter(
				dp_config, w_idx, "iterations", expected[w_idx]
			),
			"failed to write worker %lu iterations counter",
			(unsigned long)w_idx
		);
	}

	uint64_t registry_count = 0;
	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		struct counter_handle_list *list =
			yanet_get_worker_counters(dp_config, w_idx);
		TEST_ASSERT_NOT_NULL(
			list,
			"worker %lu counter read returned NULL",
			(unsigned long)w_idx
		);
		if (w_idx == 0) {
			registry_count = list->count;
			TEST_ASSERT(
				registry_count > 0,
				"worker counter registry is empty"
			);
		} else {
			TEST_ASSERT_EQUAL(
				registry_count,
				list->count,
				"worker %lu counter count differs from worker "
				"0",
				(unsigned long)w_idx
			);
		}

		struct counter_handle *handle = NULL;
		for (size_t idx = 0; idx < list->count; ++idx) {
			struct counter_handle *cur =
				yanet_get_counter(list, idx);
			if (cur != NULL &&
			    strcmp(cur->name, "iterations") == 0) {
				handle = cur;
				break;
			}
		}
		TEST_ASSERT_NOT_NULL(
			handle,
			"worker %lu read lacks the iterations counter",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			expected[w_idx],
			yanet_get_counter_value(handle->values, 0),
			"worker %lu iterations value",
			(unsigned long)w_idx
		);
		yanet_counter_handle_list_free(list);
	}

	TEST_ASSERT_NULL(
		yanet_get_worker_counters(dp_config, CW_WORKER_COUNT),
		"out-of-range worker counter read must return NULL"
	);
	return TEST_SUCCESS;
}

// Verifies that the rx pool gauges flow through the worker-counter read
// like any shared-registry counter — each worker reports its own pair —
// while the metadata the same read serves stays on the pre-gauge
// layout, still reporting the values assigned at worker creation.
static int
test_worker_rx_mempool_gauges(struct dp_config *dp_config) {
	const uint64_t capacity[CW_WORKER_COUNT] = {4096, 16384};
	const uint64_t available[CW_WORKER_COUNT] = {4000, 0};
	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		TEST_ASSERT_SUCCESS(
			write_worker_counter(
				dp_config,
				w_idx,
				"rx_mempool_capacity",
				capacity[w_idx]
			),
			"failed to write worker %lu pool capacity",
			(unsigned long)w_idx
		);
		TEST_ASSERT_SUCCESS(
			write_worker_counter(
				dp_config,
				w_idx,
				"rx_mempool_available",
				available[w_idx]
			),
			"failed to write worker %lu pool availability",
			(unsigned long)w_idx
		);
	}

	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		struct counter_handle_list *list =
			yanet_get_worker_counters(dp_config, w_idx);
		TEST_ASSERT_NOT_NULL(
			list,
			"worker %lu counter read returned NULL",
			(unsigned long)w_idx
		);

		for (size_t idx = 0; idx < list->count; ++idx) {
			struct counter_handle *cur =
				yanet_get_counter(list, idx);
			if (cur == NULL) {
				continue;
			}

			if (strcmp(cur->name, "rx_mempool_capacity") == 0) {
				TEST_ASSERT_EQUAL(
					capacity[w_idx],
					yanet_get_counter_value(cur->values, 0),
					"worker %lu pool capacity",
					(unsigned long)w_idx
				);
			}
			if (strcmp(cur->name, "rx_mempool_available") == 0) {
				TEST_ASSERT_EQUAL(
					available[w_idx],
					yanet_get_counter_value(cur->values, 0),
					"worker %lu pool availability",
					(unsigned long)w_idx
				);
			}
		}

		yanet_counter_handle_list_free(list);
	}

	// The gauges must not widen the metadata the read serves: the
	// same fields still report the values assigned at worker creation
	// (core and queue equal the worker index, device zero).
	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		struct worker_counter_metadata metadata;
		TEST_ASSERT_SUCCESS(
			yanet_get_worker_counter_metadata(
				dp_config, w_idx, &metadata
			),
			"failed to read worker %lu metadata",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			w_idx,
			metadata.core_id,
			"worker %lu core id",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			0,
			metadata.device_id,
			"worker %lu device id",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			w_idx,
			metadata.queue_id,
			"worker %lu queue id",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			WORKER_RX_BURST_SIZE,
			metadata.rx_burst_size,
			"worker %lu burst size",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			1,
			metadata.assignment_count,
			"worker %lu assignment count",
			(unsigned long)w_idx
		);

		// The assignment list must carry the same pair the legacy
		// metadata fields report, with the default weight.
		struct worker_assignment_metadata assignments[1];
		int filled = yanet_get_worker_assignments(
			dp_config, w_idx, assignments, 1
		);
		TEST_ASSERT_EQUAL(
			1,
			filled,
			"worker %lu assignment read",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			metadata.device_id,
			assignments[0].device_id,
			"worker %lu assignment device id",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			metadata.queue_id,
			assignments[0].queue_id,
			"worker %lu assignment queue id",
			(unsigned long)w_idx
		);
		TEST_ASSERT_EQUAL(
			1,
			assignments[0].weight,
			"worker %lu assignment weight",
			(unsigned long)w_idx
		);
	}

	// An out-of-range worker index must refuse rather than fill.
	struct worker_assignment_metadata assignments[1];
	TEST_ASSERT_EQUAL(
		-1,
		yanet_get_worker_assignments(
			dp_config, CW_WORKER_COUNT, assignments, 1
		),
		"out-of-range worker assignment read"
	);

	return TEST_SUCCESS;
}

#define CW_GROWTH_ITEMS 20

// Verifies that the registry's exact resolution stays correct across
// item growth: every inserted tag set resolves to its own storage, sets
// from before the growth still resolve, and unknown, partial or
// predicate sets do not.
//
// The growth loop pushes the registry past its preallocation several
// times, so every resolution after it exercises the rehashed index. A
// duplicate insert must stay rejected, and the pattern query must keep
// matching every growth item the exact path cannot express.
static int
test_registry_exact_lookup(struct cp_config *cp_config) {
	yanet_error *err = NULL;
	struct memory_context *memory_context =
		&cp_config->counter_storage_memory_context;

	struct counter_registry *extra_registry = (struct counter_registry *)
		memory_balloc(memory_context, sizeof(*extra_registry));
	TEST_ASSERT_NOT_NULL(
		extra_registry, "failed to allocate the growth counter registry"
	);
	memset(extra_registry, 0, sizeof(*extra_registry));
	TEST_ASSERT_SUCCESS(
		counter_registry_init(extra_registry, memory_context),
		"failed to init the growth counter registry"
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_link(extra_registry, NULL, &err),
		"failed to link the growth counter registry: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct counter_storage *storage =
		counter_storage_spawn(memory_context, NULL, extra_registry);
	TEST_ASSERT_NOT_NULL(storage, "failed to spawn the growth storage");

	struct cp_config_gen *config_gen = cp_config_gen_acquire(cp_config);

	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(config_gen, 1);
	TEST_ASSERT_NOT_NULL(ectx, "worker 1 has no execution context");
	struct cp_config_counter_storage_registry *registry =
		ADDR_OF(&ectx->counter_storage_registry);

	// A pre-existing item must resolve to the very same storage once
	// the growth loop has rehashed the index under it.
	struct counter_storage *pipeline_before =
		cp_config_counter_storage_registry_lookup_pipeline(
			registry, "dev0", "pipe0"
		);
	TEST_ASSERT_NOT_NULL(
		pipeline_before, "no pipeline storage before the growth loop"
	);

	char item_value[COUNTER_TAG_VALUE_LEN];
	for (unsigned i = 0; i < CW_GROWTH_ITEMS; ++i) {
		snprintf(item_value, sizeof(item_value), "item%02u", i);
		struct counter_tag tags[] = {
			counter_tag_init("batch", "growth"),
			counter_tag_init("item", item_value),
			counter_tag_init("kind", "test_growth"),
		};
		TEST_ASSERT_SUCCESS(
			cp_config_counter_storage_registry_insert(
				registry, tags, 3, storage, &err
			),
			"failed to insert growth item %u: %s",
			i,
			err ? yanet_error_message(err) : "?"
		);

		// A different tag order resolves to the same set.
		struct counter_tag shuffled[] = {
			counter_tag_init("kind", "test_growth"),
			counter_tag_init("batch", "growth"),
			counter_tag_init("item", item_value),
		};
		TEST_ASSERT(
			cp_config_counter_storage_registry_lookup_exact(
				registry, shuffled, 3
			) == storage,
			"growth item %u does not resolve exactly",
			i
		);
	}

	TEST_ASSERT(
		cp_config_counter_storage_registry_lookup_pipeline(
			registry, "dev0", "pipe0"
		) == pipeline_before,
		"the pre-existing pipeline storage changed after the growth "
		"loop"
	);

	struct counter_tag unknown[] = {
		counter_tag_init("batch", "growth"),
		counter_tag_init("item", "nope"),
		counter_tag_init("kind", "test_growth"),
	};
	TEST_ASSERT_NULL(
		cp_config_counter_storage_registry_lookup_exact(
			registry, unknown, 3
		),
		"an unknown tag set must not resolve"
	);

	struct counter_tag partial[] = {
		counter_tag_init("batch", "growth"),
		counter_tag_init("kind", "test_growth"),
	};
	TEST_ASSERT_NULL(
		cp_config_counter_storage_registry_lookup_exact(
			registry, partial, 2
		),
		"a partial tag set must not resolve exactly"
	);

	struct counter_tag superset[] = {
		counter_tag_init("batch", "growth"),
		counter_tag_init("item", "item00"),
		counter_tag_init("kind", "test_growth"),
		counter_tag_init("extra", "tag"),
	};
	TEST_ASSERT_NULL(
		cp_config_counter_storage_registry_lookup_exact(
			registry, superset, 4
		),
		"a superset tag set must not resolve exactly"
	);

	struct counter_tag duplicate[] = {
		counter_tag_init("item", "item00"),
		counter_tag_init("kind", "test_growth"),
		counter_tag_init("batch", "growth"),
	};
	TEST_ASSERT(
		cp_config_counter_storage_registry_insert(
			registry, duplicate, 3, storage, &err
		) != 0,
		"a duplicate tag set must be rejected"
	);
	TEST_ASSERT_STR_CONTAINS(
		err ? yanet_error_message(err) : "",
		"already exists",
		"a duplicate insert must report its reason"
	);
	yanet_error_free(err);
	err = NULL;

	// The predicate the exact path cannot express still matches every
	// growth item through the pattern query.
	struct counter_tag predicate[] = {
		counter_tag_init("batch", "*"),
		counter_tag_init("kind", "test_growth"),
	};
	struct cp_counter_storage **matched =
		cp_config_counter_storage_registry_find(
			registry, predicate, 2, NULL
		);
	TEST_ASSERT_NOT_NULL(matched, "the pattern query returned NULL");
	size_t matched_count = 0;
	while (matched[matched_count] != NULL) {
		++matched_count;
	}
	free(matched);
	TEST_ASSERT_EQUAL(
		CW_GROWTH_ITEMS,
		matched_count,
		"the pattern query must match every growth item"
	);

	cp_config_gen_release(cp_config, config_gen);
	return TEST_SUCCESS;
}

// Verifies that the switch includes a removed function's last round
// and that the parent retains the final sample exactly once.
static int
test_stage_switch(struct cp_config *cp) {
	struct cp_config_gen *gen = cp_config_gen_acquire(cp);
	struct cp_config_counter_storage_registry stages[2] = {0};
	struct counter_storage *storage[2];
	for (size_t idx = 0; idx < 2; idx++) {
		struct config_gen_ectx *root =
			cp_config_gen_worker_ectx(gen, idx);
		storage[idx] =
			cp_config_counter_storage_registry_lookup_pipeline(
				ADDR_OF(&root->counter_storage_registry),
				"dev0",
				"pipe0"
			);
		TEST_ASSERT_NOT_NULL(storage[idx], "missing boundary storage");
		TEST_ASSERT_SUCCESS(
			cp_config_counter_storage_registry_init(
				&cp->counter_storage_memory_context,
				&stages[idx],
				NULL
			),
			"registry init"
		);
		TEST_ASSERT_SUCCESS(
			cp_config_counter_storage_registry_insert_pipeline(
				&stages[idx], "dev0", "pipe0", storage[0], NULL
			),
			"pipeline insert"
		);
	}
	// A function and a pipeline use the same input and output schema.
	TEST_ASSERT_SUCCESS(
		cp_config_counter_storage_registry_insert_function(
			&stages[0], "dev0", "pipe0", "removed", storage[1], NULL
		),
		"function insert"
	);
	// The second function becomes the first. Only arrivals after
	// the switch count toward the pipeline's input from this source.
	for (size_t idx = 0; idx < 2; idx++) {
		TEST_ASSERT_SUCCESS(
			cp_config_counter_storage_registry_insert_function(
				&stages[idx],
				"dev0",
				"pipe0",
				"kept",
				storage[0],
				NULL
			),
			"continuing function insert"
		);
	}
	stage_counters_prepare(&stages[0]);
	stage_counters_prepare(&stages[1]);
	stage_counters_carry(&stages[1], &stages[0], false);
	stage_counters_freeze(&stages[1]);
	uint64_t input = counter_index_by_name(storage[0], "input");
	uint64_t *live = counter_handle_get_value(counter_get_value_handle(
		counter_index_by_name(storage[1], "input"), storage[1]
	));
	uint64_t *kept = counter_handle_get_value(
		counter_get_value_handle(input, storage[0])
	);
	kept[0] += 2;
	kept[1] += 120;
	uint64_t pending[2] = {0};
	stage_counters_add(ADDR_OF(&stages[1].items), input, pending);
	TEST_ASSERT_EQUAL(pending[0], live[0], "early boundary packets");
	TEST_ASSERT_EQUAL(pending[1], live[1], "early boundary bytes");
	live[0] += 3;
	live[1] += 180;
	stage_counters_switch(&stages[1]);
	stage_counters_switch(&stages[1]);
	kept[0]++;
	kept[1] += 60;
	uint64_t added[2] = {0};
	stage_counters_add(ADDR_OF(&stages[1].items), input, added);
	TEST_ASSERT_EQUAL(added[0], live[0] + 1, "missing final packets");
	TEST_ASSERT_EQUAL(added[1], live[1] + 60, "missing final bytes");
	for (size_t idx = 0; idx < 2; idx++) {
		cp_config_counter_storage_registry_fini(&stages[idx]);
	}
	cp_config_gen_release(cp, gen);
	return TEST_SUCCESS;
}

// Verifies that a malformed tag query is refused for what it is before any
// generation has worker contexts, whose registries it would search.
static int
test_invalid_tags_without_contexts(
	struct dp_config *dp_config, struct cp_config *cp_config
) {
	TEST_ASSERT_NULL(
		cp_config_gen_worker_ectx(cp_config_current_gen(cp_config), 0),
		"the initial generation already has a worker context"
	);

	struct counter_tag tags[] = {
		{.key = "kind", .value = "pipeline"},
		{.key = "kind", .value = "device"},
	};
	yanet_error *err = NULL;
	TEST_ASSERT_NULL(
		yanet_get_counters_by_tags_per_worker(
			dp_config, tags, 2, NULL, &err
		),
		"a duplicate tag key must be refused"
	);
	TEST_ASSERT_STR_CONTAINS(
		err ? yanet_error_message(err) : "",
		"duplicate key",
		"the refusal must report its reason"
	);
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err),
		YANET_ERROR_NONE,
		"the refusal must not read as a retryable one"
	);
	yanet_error_free(err);
	return TEST_SUCCESS;
}

// The updates that overtake the counter walks of a read.
struct overtaking {
	struct agent *agent;
	// Updates left to publish, one per walk.
	unsigned updates;
	// Counters loaded so far.
	uint64_t loads;
	int result;
};

static struct overtaking overtaking;

void
__real_stage_counters_add(
	struct cp_counter_storage *item, uint64_t index, uint64_t *values
);

// Publish an update once a walk has loaded its last counter, the latest
// point at which it can be overtaken.
//
// Each update moves dev0 to the other pipeline. The walk is expected to
// load one counter per worker.
void
__wrap_stage_counters_add(
	struct cp_counter_storage *item, uint64_t index, uint64_t *values
) {
	__real_stage_counters_add(item, index, values);
	++overtaking.loads;
	if (overtaking.updates == 0 ||
	    overtaking.loads % CW_WORKER_COUNT != 0) {
		return;
	}
	--overtaking.updates;
	overtaking.result |= install_device(
		overtaking.agent,
		agent_dp_config(overtaking.agent),
		ADDR_OF(&overtaking.agent->cp_config),
		"dev0",
		overtaking.updates % 2 == 0 ? "pipe1" : "pipe0"
	);
}

// Read the input counter of dev0's pipeline while updates overtake as many
// walks, and check that the read leaves neither the generation it started
// on nor the published one pinned.
static int
read_overtaken(
	struct agent *agent,
	unsigned updates,
	struct counter_worker_set_list **sets,
	yanet_error **err
) {
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct counter_tag tags[] = {
		{.key = "device", .value = "dev0"},
		{.key = "kind", .value = "pipeline"},
	};
	const char *name = "input";
	struct counter_query *query = NULL;
	TEST_ASSERT_EQUAL(
		yanet_counter_query_compile(&name, 1, &query, NULL),
		YANET_COUNTER_QUERY_OK,
		"failed to compile the counter query"
	);

	struct cp_config_gen *first = cp_config_gen_acquire(cp_config);
	overtaking = (struct overtaking){.agent = agent, .updates = updates};
	*sets = yanet_get_counters_by_tags_per_worker(
		dp_config, tags, 2, query, err
	);
	overtaking.updates = 0;
	yanet_counter_query_free(query);

	TEST_ASSERT_SUCCESS(overtaking.result, "an overtaking update failed");
	TEST_ASSERT_EQUAL(
		cp_config_gen_pin_count(cp_config, first),
		1,
		"the read still pins the generation it started on"
	);
	cp_config_gen_release(cp_config, first);
	TEST_ASSERT_EQUAL(
		cp_config_gen_pin_count(
			cp_config, cp_config_current_gen(cp_config)
		),
		1,
		"the read still pins the published generation"
	);
	return TEST_SUCCESS;
}

// Verifies that a read an update overtakes starts over and returns the
// pipeline the device runs now, without the one it walked first.
static int
test_overtaken_read_restarts(struct agent *agent) {
	TEST_ASSERT_SUCCESS(
		install_empty_pipeline(
			agent_dp_config(agent),
			ADDR_OF(&agent->cp_config),
			"pipe1"
		),
		"failed to install pipe1"
	);

	struct counter_worker_set_list *sets = NULL;
	yanet_error *err = NULL;
	TEST_ASSERT_SUCCESS(
		read_overtaken(agent, 1, &sets, &err), "overtaken read"
	);
	TEST_ASSERT_NOT_NULL(
		sets,
		"the read failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		overtaking.loads, 2 * CW_WORKER_COUNT, "loads of two walks"
	);
	for (uint64_t w_idx = 0; w_idx < CW_WORKER_COUNT; ++w_idx) {
		struct counter_group_list *groups = sets->sets[w_idx].groups;
		TEST_ASSERT_EQUAL(
			groups->group_count,
			1,
			"worker %lu group count",
			(unsigned long)w_idx
		);
		const char *pipeline = "";
		for (size_t i = 0; i < groups->groups[0].tag_count; ++i) {
			struct counter_tag *tag = &groups->groups[0].tags[i];
			if (strcmp(tag->key, "pipeline") == 0) {
				pipeline = tag->value;
			}
		}
		TEST_ASSERT(
			strcmp(pipeline, "pipe1") == 0,
			"worker %lu reports pipeline '%s', expected 'pipe1'",
			(unsigned long)w_idx,
			pipeline
		);
	}
	yanet_counter_worker_set_list_free(sets);
	return TEST_SUCCESS;
}

// Verifies that a read overtaken on every attempt gives up after four
// walks, reporting that it can be retried.
static int
test_outpaced_read_aborts(struct agent *agent) {
	struct counter_worker_set_list *sets = NULL;
	yanet_error *err = NULL;
	TEST_ASSERT_SUCCESS(
		read_overtaken(agent, UINT_MAX, &sets, &err), "outpaced read"
	);
	TEST_ASSERT_NULL(sets, "an outpaced read must return no sets");
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err), YANET_ERROR_ABORTED, "error kind"
	);
	TEST_ASSERT_EQUAL(
		overtaking.loads, 4 * CW_WORKER_COUNT, "loads of four walks"
	);
	yanet_error_free(err);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const char *port_names[] = {"01:00.0"};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = CW_WORKER_COUNT,
		.devices = port_names,
		.device_count = 1,
		.modules = NULL,
		.module_count = 0,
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

	yanet_error *err = NULL;
	struct agent *agent =
		agent_attach(shm, 0, "cnt-workers", CW_TEST_MEMORY_LIMIT, &err);
	if (agent == NULL) {
		fprintf(stderr, "agent_attach failed\n");
		dataplane_ut_free(ut);
		return 1;
	}

	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	int res = test_invalid_tags_without_contexts(dp_config, cp_config);
	if (res == TEST_SUCCESS) {
		res = make_workers_diverge(agent, dp_config, cp_config);
	}
	if (res == TEST_SUCCESS) {
		res = test_per_worker_sets(dp_config);
	}
	if (res == TEST_SUCCESS) {
		res = test_per_worker_shared_counter(dp_config);
	}
	if (res == TEST_SUCCESS) {
		res = test_worker_counters_per_worker(dp_config);
	}
	if (res == TEST_SUCCESS) {
		res = test_worker_rx_mempool_gauges(dp_config);
	}
	if (res == TEST_SUCCESS) {
		res = test_registry_exact_lookup(cp_config);
	}

	if (res == TEST_SUCCESS) {
		res = test_stage_switch(cp_config);
	}
	if (res == TEST_SUCCESS) {
		res = test_overtaken_read_restarts(agent);
	}
	if (res == TEST_SUCCESS) {
		res = test_outpaced_read_aborts(agent);
	}
	agent_detach(agent);
	dataplane_ut_free(ut);

	return (res == TEST_SUCCESS) ? 0 : 1;
}
