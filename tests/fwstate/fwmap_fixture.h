#pragma once

#include <stdint.h>

#include "lib/statemap/fwmap.h"

// Leave room for the single worker's flexible counter array.
union fwmap_test_header {
	uint8_t storage[sizeof(fwmap_t) + sizeof(fwmap_counter_t)];
	fwmap_t layer;
};

static const fwmap_t fwmap_test_defaults = {
	.worker_count = 1,
	.hash_seed = 0xdeadbeef,
	.hash_fn_id = FWMAP_HASH_FNV1A,
	.key_equal_fn_id = FWMAP_KEY_EQUAL_DEFAULT,
	.copy_key_fn_id = FWMAP_COPY_KEY_DEFAULT,
	.update_value_fn_id = FWMAP_UPDATE_VALUE_DEFAULT,
	.promote_value_fn_id = FWMAP_PROMOTE_VALUE_DEFAULT,
	.extra_free_idx = 1,
};

// Tests supply the three arrays that a worker would see after prepare.
static inline void
fwmap_test_bind(
	fwmap_t *map, fwmap_bucket_t *buckets, void *keys, void *values
) {
	uint32_t roots = map->index_size / FWMAP_BUCKET_ENTRIES;
	map->index_mask = roots - 1;
	map->buckets.abs_view = buckets;
	map->buckets.elem_len = (roots + map->extra_size) * sizeof(*buckets);
	map->key_store.abs_view = keys;
	map->key_store.elem_len = (uint64_t)map->index_size * map->key_size;
	map->value_store.abs_view = values;
	map->value_store.elem_len = (uint64_t)map->index_size * map->value_size;
}
