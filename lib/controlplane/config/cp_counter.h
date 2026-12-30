#pragma once

#include "common/hash_index.h"

#include "api/counter.h"
#include "lib/counters/counters.h"

#include "lib/errors/errors.h"

struct memory_context;

#define MAX_TAG_COUNT 16

// Tag sets are stored by value: the fixed-size counter_tag keeps them
// copyable between the arena and plain heap memory without per-string
// allocation.
struct cp_counter_storage {
	struct counter_tag tags[MAX_TAG_COUNT];
	size_t tag_count;
	struct counter_storage *storage;

	// The builders append a stage immediately before its descendants,
	// with the input pipelines of a device before the output pipelines.
	uint64_t descendants;
	uint64_t input_descendants;
	uint8_t unbacked;
	uint8_t stage_depth;

	// For each ancestor depth, map the four raw counters of this stage
	// to one-based destination slots. Zero means no contribution.
	uint8_t stage_targets[4][4];

	// Registry positions plus one in drop, reschedule, input, output order.
	//
	// Devices have one row per direction and an entry alias for each
	// RX counter. History is private even when live pages are shared.
	uint32_t stage_slots[8];
	uint32_t entry_aliases[2];
	// Readers use a frozen subtotal until the first worker round
	// installs the final offsets for the generation.
	uint32_t pending_sample;
	uint64_t retired_values[16];

	// Only changed parents need a final sample at the worker switch.
	uint32_t previous_stage;
	uint32_t next_changed;

	// The assigner resolves the next position once before handing
	// the worker its new generation. Readers never use this field.
	uint32_t successor;
};

// Items are addressed by their position in the items array; the index
// stores those positions, so growing the array never invalidates it.
struct cp_config_counter_storage_registry {
	struct memory_context *memory_context;
	struct cp_counter_storage *items;
	size_t count;
	size_t capacity;

	// Hash index over each item's exact normalized tag set, serving
	// duplicate rejection on insert and exact lookups in constant time.
	//
	// Entries hold item positions, so growing the items array never
	// invalidates them. The index stays in lockstep with the array —
	// capacity and count equal the array's, and both grow together —
	// while pattern queries with predicate values still walk the array.
	struct hash_index tag_index;
	struct cp_config_counter_storage_registry *previous;
	uint32_t first_changed;
};

int
cp_config_counter_storage_registry_init(
	struct memory_context *memory_context,
	struct cp_config_counter_storage_registry *registry,
	yanet_error **err
);

int
cp_config_counter_storage_registry_insert(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *tags,
	size_t tag_count,
	struct counter_storage *counter_storage,
	yanet_error **err
);

// Refuses the tag predicates a find refuses, without a registry to search.
int
counter_tag_predicates_check(
	const struct counter_tag *tags, size_t tag_count, yanet_error **err
);

struct cp_counter_storage **
cp_config_counter_storage_registry_find(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *tags,
	size_t tag_count,
	yanet_error **err
);

// Resolve the storage registered under exactly the passed tag list, or
// NULL when no item carries precisely that tag set.
//
// The tags are normalized the same way insert normalizes them, so any
// permutation of a stored set resolves to its storage; a set that is a
// subset or superset of a stored one does not match. Predicate values
// cannot match: stored tag sets never carry them.
struct counter_storage *
cp_config_counter_storage_registry_lookup_exact(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *tags,
	size_t tag_count
);

void
cp_config_counter_storage_registry_fini(
	struct cp_config_counter_storage_registry *registry
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_device(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name
);

int
cp_config_counter_storage_registry_insert_device(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_pipeline(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name
);

int
cp_config_counter_storage_registry_insert_pipeline(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_function(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name
);

int
cp_config_counter_storage_registry_insert_function(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_chain(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name
);

int
cp_config_counter_storage_registry_insert_chain(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_module(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name
);

int
cp_config_counter_storage_registry_insert_module(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_module_tagged(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name,
	const char *registry_tag
);

int
cp_config_counter_storage_registry_insert_module_tagged(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name,
	const char *registry_tag,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_object(
	struct cp_config_counter_storage_registry *registry,
	const char *object_type,
	const char *object_name
);

int
cp_config_counter_storage_registry_insert_object(
	struct cp_config_counter_storage_registry *registry,
	const char *object_type,
	const char *object_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

struct counter_storage *
cp_config_counter_storage_registry_lookup_module_object_link(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name,
	const char *object_type,
	const char *object_name
);

int
cp_config_counter_storage_registry_insert_module_object_link(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name,
	const char *object_type,
	const char *object_name,
	struct counter_storage *counter_storage,
	yanet_error **err
);

void
stage_counters_prepare(struct cp_config_counter_storage_registry *registry);

void
stage_counters_carry(
	struct cp_config_counter_storage_registry *registry,
	struct cp_config_counter_storage_registry *previous,
	bool external
);

void
stage_counters_freeze(struct cp_config_counter_storage_registry *registry);

void
stage_counters_switch(struct cp_config_counter_storage_registry *registry);

void
stage_counters_add(
	struct cp_counter_storage *item, uint64_t index, uint64_t *values
);
