#include "cp_counter.h"

#include "common/hash_index.h"
#include "common/memory.h"

#include "common/memory_address.h"
#include "common/str_index.h"
#include "lib/counters/counters.h"
#include "lib/errors/errors.h"
#include <stdlib.h>
#include <string.h>

#define COUNTER_REGISTRY_PREALLOC 8

// The equality probe context: the query tag set plus the registry whose
// items the probed positions index into.
struct tag_set_lookup {
	struct cp_config_counter_storage_registry *registry;
	const struct counter_tag *tags;
	size_t tag_count;
};

static int
compare_tags(const void *left, const void *right) {
	const struct counter_tag *left_tag = (const struct counter_tag *)left;
	const struct counter_tag *right_tag = (const struct counter_tag *)right;
	return strcmp(left_tag->key, right_tag->key);
}

// Hash of a normalized tag set: keys and values folded in sorted order,
// seeded with the count so sets differing only in length land apart.
static uint32_t
tags_hash(const struct counter_tag *tags, size_t tag_count) {
	uint64_t hash = str_index_fnv1a(&tag_count, sizeof(tag_count), 0);
	for (size_t i = 0; i < tag_count; ++i) {
		hash = str_index_fnv1a(
			tags[i].key,
			strnlen(tags[i].key, COUNTER_TAG_KEY_LEN),
			(uint32_t)hash
		);
		hash = str_index_fnv1a(
			tags[i].value,
			strnlen(tags[i].value, COUNTER_TAG_VALUE_LEN),
			(uint32_t)hash
		);
	}
	return (uint32_t)hash;
}

// Equality of a probed item's tag set against the query's, both already
// normalized; zero only when every key and value matches.
static int
tag_set_equal(uint32_t item_idx, const void *data) {
	const struct tag_set_lookup *lookup = data;
	struct cp_counter_storage *items = ADDR_OF(&lookup->registry->items);
	struct cp_counter_storage *item = items + item_idx;
	if (item->tag_count != lookup->tag_count) {
		return 1;
	}
	for (size_t i = 0; i < lookup->tag_count; ++i) {
		if (strcmp(item->tags[i].key, lookup->tags[i].key) != 0 ||
		    strcmp(item->tags[i].value, lookup->tags[i].value) != 0) {
			return 1;
		}
	}
	return 0;
}

// Position of the item registered under exactly the passed normalized
// tag set, or HASH_INDEX_INVALID when no item carries it.
static uint32_t
tag_index_lookup(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *tags,
	size_t tag_count
) {
	struct tag_set_lookup lookup = {
		.registry = registry,
		.tags = tags,
		.tag_count = tag_count,
	};
	return hash_index_lookup(
		&registry->tag_index,
		tags_hash(tags, tag_count),
		tag_set_equal,
		&lookup
	);
}

int
cp_config_counter_storage_registry_init(
	struct memory_context *memory_context,
	struct cp_config_counter_storage_registry *registry,
	yanet_error **err
) {
	struct cp_counter_storage *items = memory_balloc(
		memory_context,
		sizeof(struct cp_counter_storage) * COUNTER_REGISTRY_PREALLOC
	);
	if (items == NULL) {
		yanet_error_add(
			err, "failed to initialize registry for counter storage"
		);
		return -1;
	}

	if (hash_index_init(
		    &registry->tag_index,
		    memory_context,
		    COUNTER_REGISTRY_PREALLOC
	    )) {
		memory_bfree(
			memory_context,
			items,
			sizeof(struct cp_counter_storage) *
				COUNTER_REGISTRY_PREALLOC
		);
		yanet_error_add(
			err, "failed to initialize registry for counter storage"
		);
		return -1;
	}

	SET_OFFSET_OF(&registry->items, items);
	registry->capacity = COUNTER_REGISTRY_PREALLOC;
	registry->count = 0;
	registry->first_changed = 0;
	SET_OFFSET_OF(&registry->previous, NULL);
	SET_OFFSET_OF(&registry->memory_context, memory_context);
	return 0;
}

static int
validate_tag(struct counter_tag *tag, bool predicate, yanet_error **err) {
	// The fixed-size fields cannot be NULL; the length checks only guard
	// against a struct built without NUL termination.
	if (strnlen(tag->key, COUNTER_TAG_KEY_LEN) == COUNTER_TAG_KEY_LEN) {
		yanet_error_add(
			err,
			"key length exceeds max %d",
			COUNTER_TAG_KEY_LEN - 1
		);
		return -1;
	}
	if (strnlen(tag->value, COUNTER_TAG_VALUE_LEN) ==
	    COUNTER_TAG_VALUE_LEN) {
		yanet_error_add(
			err,
			"value length exceeds max %d",
			COUNTER_TAG_VALUE_LEN - 1
		);
		return -1;
	}
	if (!predicate) {
		if (strcmp(tag->value, "") == 0) {
			yanet_error_add(
				err,
				"empty value is reserved for 'absent' predicate"
			);
			return -1;
		}
		if (strcmp(tag->value, "*") == 0) {
			yanet_error_add(
				err,
				"* value is reserved for 'present' predicate"
			);
			return -1;
		}
	}
	return 0;
}

static int
normalize_tags(
	struct counter_tag *tags,
	size_t tag_count,
	bool predicate,
	yanet_error **err
) {
	if (tag_count > MAX_TAG_COUNT) {
		yanet_error_add(err, "tag count exceeds max %d", MAX_TAG_COUNT);
		return -1;
	}

	for (size_t i = 0; i < tag_count; ++i) {
		if (validate_tag(tags + i, predicate, err) != 0) {
			yanet_error_add(err, "tag at index %zu", i);
			return -1;
		}
	}
	qsort(tags, tag_count, sizeof(*tags), compare_tags);
	for (size_t i = 0; i + 1 < tag_count; ++i) {
		if (strcmp(tags[i].key, tags[i + 1].key) == 0) {
			yanet_error_add(err, "duplicate key '%s'", tags[i].key);
			return -1;
		}
	}

	return 0;
}

int
cp_config_counter_storage_registry_insert(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *const_tags,
	size_t tag_count,
	struct counter_storage *storage,
	yanet_error **err
) {
	if (tag_count > MAX_TAG_COUNT) {
		yanet_error_add(err, "tag count exceeds max %d", MAX_TAG_COUNT);
		return -1;
	}
	struct counter_tag tags[MAX_TAG_COUNT];
	for (size_t i = 0; i < tag_count; ++i) {
		tags[i] = const_tags[i];
	}

	if (normalize_tags(tags, tag_count, false, err) != 0) {
		return -1;
	}

	if (tag_index_lookup(registry, tags, tag_count) != HASH_INDEX_INVALID) {
		yanet_error_add(err, "already exists");
		return -1;
	}

	if (registry->count == registry->capacity) {
		struct memory_context *mctx =
			ADDR_OF(&registry->memory_context);
		struct cp_counter_storage *items = memory_balloc(
			mctx, registry->capacity * 2 * sizeof(*items)
		);
		if (items == NULL) {
			yanet_error_add(err, "failed to allocate storage");
			return -1;
		}
		struct cp_counter_storage *prev_items =
			ADDR_OF(&registry->items);
		for (size_t i = 0; i < registry->count; ++i) {
			struct cp_counter_storage *dst = items + i;
			struct cp_counter_storage *src = prev_items + i;
			*dst = *src;
			EQUATE_OFFSET(&dst->storage, &src->storage);
		}
		memory_bfree(
			mctx, prev_items, registry->count * sizeof(*items)
		);
		SET_OFFSET_OF(&registry->items, items);
		registry->capacity *= 2;
	}

	// The guard, not the doubling above, decides: a failed index growth
	// on an earlier insert can leave the index one doubling behind, and
	// a failed array growth can leave it one ahead.
	if (registry->tag_index.capacity < registry->capacity) {
		if (hash_index_rehash(
			    &registry->tag_index, (uint32_t)registry->capacity
		    )) {
			yanet_error_add(
				err, "failed to allocate counter storage index"
			);
			return -1;
		}
	}

	struct cp_counter_storage *dst =
		ADDR_OF(&registry->items) + registry->count;
	memset(dst, 0, sizeof(*dst));
	SET_OFFSET_OF(&dst->storage, storage);
	dst->tag_count = tag_count;
	for (size_t i = 0; i < tag_count; ++i) {
		dst->tags[i] = tags[i];
	}

	if (hash_index_insert(
		    &registry->tag_index,
		    tags_hash(tags, tag_count),
		    (uint32_t)registry->count
	    )) {
		yanet_error_add(
			err, "failed to allocate counter storage index"
		);
		return -1;
	}

	registry->count += 1;

	return 0;
}

static int
check_match(
	const struct counter_tag *filter,
	size_t filter_count,
	const struct counter_tag *present,
	size_t present_count
) {
	size_t j = 0;
	for (size_t i = 0; i < filter_count; ++i) {
		while (j < present_count &&
		       strcmp(filter[i].key, present[j].key) > 0) {
			++j;
		}
		bool key_present = j < present_count &&
				   strcmp(filter[i].key, present[j].key) == 0;
		bool ok;
		if (strcmp(filter[i].value, "") == 0) {
			ok = !key_present;
		} else if (strcmp(filter[i].value, "*") == 0) {
			ok = key_present;
		} else {
			ok = key_present &&
			     strcmp(filter[i].value, present[j].value) == 0;
		}
		if (!ok) {
			return 0;
		}
	}
	return 1;
}

struct cp_counter_storage **
cp_config_counter_storage_registry_find(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *const_tags,
	size_t tag_count,
	yanet_error **err
) {
	if (tag_count > MAX_TAG_COUNT) {
		yanet_error_add(err, "tag count exceeds max %d", MAX_TAG_COUNT);
		return NULL;
	}
	struct counter_tag tags[MAX_TAG_COUNT];
	for (size_t i = 0; i < tag_count; ++i) {
		tags[i] = const_tags[i];
	}

	if (normalize_tags(tags, tag_count, true, err) != 0) {
		return NULL;
	}

	size_t cnt = 0;
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	for (size_t i = 0; i < registry->count; ++i) {
		if (check_match(
			    tags, tag_count, items[i].tags, items[i].tag_count
		    ) == 1) {
			++cnt;
		}
	}

	struct cp_counter_storage **list = malloc((cnt + 1) * sizeof(*list));
	if (list == NULL) {
		yanet_error_add(err, "malloc failed");
		return NULL;
	}

	cnt = 0;
	for (size_t i = 0; i < registry->count; ++i) {
		if (check_match(
			    tags, tag_count, items[i].tags, items[i].tag_count
		    ) == 1) {
			list[cnt++] = items + i;
		}
	}

	list[cnt] = NULL;

	return list;
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_exact(
	struct cp_config_counter_storage_registry *registry,
	const struct counter_tag *const_tags,
	size_t tag_count
) {
	if (tag_count > MAX_TAG_COUNT) {
		return NULL;
	}
	struct counter_tag tags[MAX_TAG_COUNT];
	for (size_t i = 0; i < tag_count; ++i) {
		tags[i] = const_tags[i];
	}

	if (normalize_tags(tags, tag_count, true, NULL) != 0) {
		return NULL;
	}

	uint32_t item_idx = tag_index_lookup(registry, tags, tag_count);
	if (item_idx == HASH_INDEX_INVALID) {
		return NULL;
	}
	struct cp_counter_storage *item = ADDR_OF(&registry->items) + item_idx;
	return ADDR_OF(&item->storage);
}

void
cp_config_counter_storage_registry_fini(
	struct cp_config_counter_storage_registry *registry
) {
	struct memory_context *mctx = ADDR_OF(&registry->memory_context);
	if (mctx == NULL) {
		return;
	}
	hash_index_fini(&registry->tag_index);
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	memory_bfree(mctx, items, sizeof(*items) * registry->capacity);
	memset(registry, 0, sizeof(*registry));
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_device(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("kind", "device")
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 2
	);
}

int
cp_config_counter_storage_registry_insert_device(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	struct counter_storage *counter_storage,
	yanet_error **err
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("kind", "device"),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 2, counter_storage, err
	);
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_pipeline(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("kind", "pipeline")
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 3
	);
}

int
cp_config_counter_storage_registry_insert_pipeline(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	struct counter_storage *counter_storage,
	yanet_error **err
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("kind", "pipeline"),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 3, counter_storage, err
	);
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_function(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("kind", "function")
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 4
	);
}

int
cp_config_counter_storage_registry_insert_function(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	struct counter_storage *counter_storage,
	yanet_error **err
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("kind", "function"),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 4, counter_storage, err
	);
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_chain(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("kind", "chain")
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 5
	);
}

int
cp_config_counter_storage_registry_insert_chain(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	struct counter_storage *counter_storage,
	yanet_error **err
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("kind", "chain"),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 5, counter_storage, err
	);
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_module(
	struct cp_config_counter_storage_registry *registry,
	const char *device_name,
	const char *pipeline_name,
	const char *function_name,
	const char *chain_name,
	const char *module_type,
	const char *module_name
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("module_type", module_type),
		counter_tag_init("module_name", module_name),
		counter_tag_init("kind", "module"),
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 7
	);
}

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
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("module_type", module_type),
		counter_tag_init("module_name", module_name),
		counter_tag_init("kind", "module"),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 7, counter_storage, err
	);
}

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
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("module_type", module_type),
		counter_tag_init("module_name", module_name),
		counter_tag_init("kind", "runtime"),
		counter_tag_init("config", registry_tag),
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 8
	);
}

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
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("module_type", module_type),
		counter_tag_init("module_name", module_name),
		counter_tag_init("kind", "runtime"),
		counter_tag_init("config", registry_tag),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 8, counter_storage, err
	);
}

struct counter_storage *
cp_config_counter_storage_registry_lookup_object(
	struct cp_config_counter_storage_registry *registry,
	const char *object_type,
	const char *object_name
) {
	struct counter_tag tags[] = {
		counter_tag_init("object_type", object_type),
		counter_tag_init("object_name", object_name),
		counter_tag_init("kind", "object")
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 3
	);
}

int
cp_config_counter_storage_registry_insert_object(
	struct cp_config_counter_storage_registry *registry,
	const char *object_type,
	const char *object_name,
	struct counter_storage *counter_storage,
	yanet_error **err
) {
	struct counter_tag tags[] = {
		counter_tag_init("object_type", object_type),
		counter_tag_init("object_name", object_name),
		counter_tag_init("kind", "object"),
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 3, counter_storage, err
	);
}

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
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("module_type", module_type),
		counter_tag_init("module_name", module_name),
		counter_tag_init("object_type", object_type),
		counter_tag_init("object_name", object_name),
		counter_tag_init("kind", "module_object_link")
	};
	return cp_config_counter_storage_registry_lookup_exact(
		registry, tags, 9
	);
}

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
) {
	struct counter_tag tags[] = {
		counter_tag_init("device", device_name),
		counter_tag_init("pipeline", pipeline_name),
		counter_tag_init("function", function_name),
		counter_tag_init("chain", chain_name),
		counter_tag_init("module_type", module_type),
		counter_tag_init("module_name", module_name),
		counter_tag_init("object_type", object_type),
		counter_tag_init("object_name", object_name),
		counter_tag_init("kind", "module_object_link")
	};
	return cp_config_counter_storage_registry_insert(
		registry, tags, 9, counter_storage, err
	);
}

enum stage_level {
	device_level = 1,
	pipeline_level,
	function_level,
	chain_level,
	module_level
};
enum stage_slot {
	stage_drop,
	stage_reschedule,
	stage_input,
	stage_output,
	stage_count
};

// Runtime and object counters can have the same names as stage counters.
static int
stage_depth(struct cp_counter_storage *item) {
	for (size_t idx = 0; idx < item->tag_count; idx++) {
		if (strcmp(item->tags[idx].key, "kind") != 0) {
			continue;
		}
		const char *kind = item->tags[idx].value;
		if (!strcmp(kind, "pipeline")) {
			return pipeline_level;
		}
		if (!strcmp(kind, "function")) {
			return function_level;
		}
		if (!strcmp(kind, "chain")) {
			return chain_level;
		}
		if (!strcmp(kind, "module")) {
			return module_level;
		}
		if (!strcmp(kind, "device")) {
			return device_level;
		}
	}
	return -1;
}

// Only traffic crossing a stage boundary counts as input or output.
//
// Parallel children all contribute. In a series only the first receive
// and last transmit are boundaries. Drops and redirects always accumulate.
// Walk bottom up so each child supplies the raw sources of its own totals,
// without including any history that the parent already carries.
static void
stage_sources(struct cp_counter_storage *parent) {
	int depth = parent->stage_depth;
	for (size_t offset = 1; offset <= parent->descendants;) {
		struct cp_counter_storage *child = parent + offset;
		if (child->stage_depth != depth + 1) {
			offset++;
			continue;
		}
		bool output = depth == device_level &&
			      offset > parent->input_descendants;
		bool serial = depth == chain_level || depth == pipeline_level;
		size_t end = offset + child->descendants;
		for (size_t idx = offset; idx <= end; idx++) {
			struct cp_counter_storage *source = parent + idx;
			if (!source->stage_depth) {
				continue;
			}
			for (size_t slot = 0; slot < stage_count; slot++) {
				if (!source->stage_slots[slot]) {
					continue;
				}
				if (source != child &&
				    !source->stage_targets[depth][slot]) {
					continue;
				}
				if (serial &&
				    ((slot == stage_input && offset != 1) ||
				     (slot == stage_output &&
				      end != parent->descendants))) {
					continue;
				}
				size_t target = slot;
				if (output) {
					// A logical endpoint has no transmit
					// bucket.
					if (slot == stage_output &&
					    parent->unbacked) {
						target = stage_drop;
					}
					target += stage_count;
				}
				source->stage_targets[depth - 1][slot] =
					target + 1;
			}
		}
		offset = end + 1;
	}
}

static uint32_t
stage_position(struct counter_registry *schema, const char *name) {
	uint64_t id = counter_registry_lookup_index(schema, name);
	if (id >= schema->count ||
	    counter_registry_get(schema, id)->size != 2) {
		return 0;
	}
	return id + 1;
}

void
stage_counters_prepare(struct cp_config_counter_storage_registry *registry) {
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	struct cp_counter_storage *parents[module_level] = {0};
	registry->first_changed = 0;
	SET_OFFSET_OF(&registry->previous, NULL);
	for (size_t idx = 0; idx < registry->count; idx++) {
		struct cp_counter_storage *item = &items[idx];
		int depth = stage_depth(item);
		if (depth < 0) {
			continue;
		}
		for (int level = 1; level < module_level; level++) {
			if (level >= depth) {
				parents[level] = NULL;
			} else if (parents[level]) {
				parents[level]->descendants =
					item - parents[level];
			}
		}
		item->stage_depth = depth;
		if (depth < module_level) {
			parents[depth] = item;
		}
		struct counter_storage *storage = ADDR_OF(&item->storage);
		struct counter_registry *schema = ADDR_OF(&storage->registry);
		if (depth == device_level) {
			static const char *const names[] = {
				"input_drop",
				"input_reschedule",
				"input_rx",
				"input_tx",
				"output_drop",
				"output_reschedule",
				"output_rx",
				"output_tx"
			};
			for (size_t slot = 0; slot < 2 * stage_count; slot++) {
				item->stage_slots[slot] =
					stage_position(schema, names[slot]);
			}
			item->entry_aliases[0] =
				stage_position(schema, "input_entry");
			item->entry_aliases[1] =
				stage_position(schema, "output_entry");
		} else {
			item->stage_slots[stage_drop] =
				stage_position(schema, "drop");
			item->stage_slots[stage_reschedule] =
				stage_position(schema, "reschedule");
			item->stage_slots[stage_input] = stage_position(
				schema, depth == module_level ? "rx" : "input"
			);
			item->stage_slots[stage_output] = stage_position(
				schema, depth == module_level ? "tx" : "output"
			);
		}
	}
	for (size_t idx = registry->count; idx > 0; idx--) {
		struct cp_counter_storage *item = items + idx - 1;
		if (item->descendants) {
			stage_sources(item);
		}
	}
}

static void
add_stage_pair(
	struct cp_counter_storage *item,
	size_t slot,
	uint64_t *values,
	bool subtract
) {
	uint64_t id = item->stage_slots[slot];
	if (!id) {
		return;
	}
	struct counter_storage *storage = ADDR_OF(&item->storage);
	uint64_t *pair = counter_handle_get_value(
		counter_get_value_handle(id - 1, storage)
	);
	for (size_t idx = 0; idx < 2; idx++) {
		uint64_t value = __atomic_load_n(&pair[idx], __ATOMIC_RELAXED);
		values[idx] += subtract ? -value : value;
	}
}

// The new generation is visible before workers leave the old one.
// Until each worker switches, show the old subtree's last sampled total.
//
// A newly selected source may still be counting for a different
// boundary on the old worker. Exposing it before the final subtraction
// would briefly credit that traffic to the wrong parent.
static void
stage_freeze(
	struct cp_counter_storage *parent, struct cp_counter_storage *target
) {
	memcpy(target->retired_values,
	       parent->retired_values,
	       sizeof(target->retired_values));
	for (size_t idx = 1; idx <= parent->descendants; idx++) {
		struct cp_counter_storage *child = parent + idx;
		const uint8_t *targets =
			child->stage_targets[parent->stage_depth - 1];
		for (size_t slot = 0; slot < stage_count; slot++) {
			if (targets[slot]) {
				add_stage_pair(
					child,
					slot,
					&target->retired_values
						 [(targets[slot] - 1) * 2],
					false
				);
			}
		}
	}
	target->pending_sample = 1;
}

// Continuing positions share their live pages. Cancel a newly selected
// boundary's prior traffic and keep the final value of a deselected one.
//
// Unsigned offsets wrap just like the packet and byte counters.
static bool
stage_rebase(
	struct cp_config_counter_storage_registry *registry,
	struct cp_counter_storage *parent,
	struct cp_counter_storage *target,
	bool defer_sample
) {
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	uint64_t totals[stage_count * 4];
	memcpy(totals, parent->retired_values, sizeof(totals));

	for (size_t offset = 1; offset <= parent->descendants; offset++) {
		struct cp_counter_storage *child = parent + offset;
		if (!child->stage_depth) {
			continue;
		}
		uint32_t at = child->successor;
		int level = parent->stage_depth - 1;
		for (size_t slot = 0; slot < stage_count; slot++) {
			uint8_t before = child->stage_targets[level][slot];
			uint8_t after =
				at == HASH_INDEX_INVALID
					? 0
					: items[at].stage_targets[level][slot];
			if (before == after) {
				continue;
			}
			if (defer_sample) {
				return true;
			}
			if (before) {
				add_stage_pair(
					child,
					slot,
					totals + (before - 1) * 2,
					false
				);
			}
			if (after) {
				add_stage_pair(
					child,
					slot,
					totals + (after - 1) * 2,
					true
				);
			}
		}
	}
	if (!target->pending_sample) {
		memcpy(target->retired_values, totals, sizeof(totals));
		return false;
	}
	// A reader of the frozen subtotal retries only across this copy.
	__atomic_store_n(&target->pending_sample, 2, __ATOMIC_SEQ_CST);
	for (size_t idx = 0; idx < stage_count * 4; idx++) {
		__atomic_store_n(
			&target->retired_values[idx],
			totals[idx],
			__ATOMIC_RELEASE
		);
	}
	__atomic_store_n(&target->pending_sample, 0, __ATOMIC_RELEASE);
	return false;
}

void
stage_counters_carry(
	struct cp_config_counter_storage_registry *registry,
	struct cp_config_counter_storage_registry *previous,
	bool external
) {
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	struct cp_counter_storage *old = ADDR_OF(&previous->items);
	for (size_t idx = 0; idx < previous->count; idx++) {
		if (old[idx].stage_depth) {
			old[idx].successor = tag_index_lookup(
				registry, old[idx].tags, old[idx].tag_count
			);
		}
	}
	for (size_t idx = 0; idx < previous->count; idx++) {
		struct cp_counter_storage *parent = &old[idx];
		if (!parent->stage_depth ||
		    parent->stage_depth == module_level) {
			continue;
		}
		uint32_t at = parent->successor;
		if (at == HASH_INDEX_INVALID) {
			continue;
		}
		if (stage_rebase(registry, parent, &items[at], !external)) {
			items[at].previous_stage = idx;
			items[at].next_changed = registry->first_changed;
			registry->first_changed = at + 1;
		}
	}
	if (registry->first_changed) {
		SET_OFFSET_OF(&registry->previous, previous);
	}
}

// Hold the publication lock so a new reader cannot pin the old
// generation between sampling a changed subtree and publication.
void
stage_counters_freeze(struct cp_config_counter_storage_registry *registry) {
	if (!registry || !registry->first_changed) {
		return;
	}
	struct cp_config_counter_storage_registry *previous =
		ADDR_OF(&registry->previous);
	struct cp_counter_storage *old = ADDR_OF(&previous->items);
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	for (uint32_t at = registry->first_changed; at;) {
		struct cp_counter_storage *item = &items[at - 1];
		stage_freeze(old + item->previous_stage, item);
		at = item->next_changed;
	}
}

// The last old round has finished. Take the final sample before the
// worker acknowledges the switch or processes any new traffic.
void
stage_counters_switch(struct cp_config_counter_storage_registry *registry) {
	if (!registry || !registry->first_changed) {
		return;
	}
	struct cp_config_counter_storage_registry *previous =
		ADDR_OF(&registry->previous);
	struct cp_counter_storage *old = ADDR_OF(&previous->items);
	struct cp_counter_storage *items = ADDR_OF(&registry->items);
	while (registry->first_changed) {
		struct cp_counter_storage *item =
			&items[registry->first_changed - 1];
		stage_rebase(registry, old + item->previous_stage, item, false);
		registry->first_changed = item->next_changed;
	}
	SET_OFFSET_OF(&registry->previous, NULL);
}

void
stage_counters_add(
	struct cp_counter_storage *item, uint64_t index, uint64_t *values
) {
	if (!item->stage_depth || item->stage_depth == module_level) {
		return;
	}
	for (size_t slot = 0; slot < 2 * stage_count; slot++) {
		bool alias =
			slot % stage_count == stage_input &&
			item->entry_aliases[slot / stage_count] == index + 1;
		if (item->stage_slots[slot] != index + 1 && !alias) {
			continue;
		}
		uint64_t *pair = item->retired_values + slot * 2;
		while (__atomic_load_n(&item->pending_sample, __ATOMIC_ACQUIRE)
		) {
			uint64_t packets =
				__atomic_load_n(pair, __ATOMIC_ACQUIRE);
			uint64_t bytes =
				__atomic_load_n(pair + 1, __ATOMIC_ACQUIRE);
			if (__atomic_load_n(
				    &item->pending_sample, __ATOMIC_ACQUIRE
			    ) == 1) {
				values[0] += packets;
				values[1] += bytes;
				return;
			}
		}
		values[0] += pair[0];
		values[1] += pair[1];
		for (size_t offset = 1; offset <= item->descendants; offset++) {
			struct cp_counter_storage *child = item + offset;
			const uint8_t *targets =
				child->stage_targets[item->stage_depth - 1];
			for (size_t raw = 0; raw < stage_count; raw++) {
				if (targets[raw] == slot + 1) {
					add_stage_pair(
						child, raw, values, false
					);
				}
			}
		}
		return;
	}
}
