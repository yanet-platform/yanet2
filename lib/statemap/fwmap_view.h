#pragma once

#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"
#include "lib/statemap/fwmap.h"

// A standalone dataplane has no file bounds to check.
static inline bool
fwmap_has_backing(
	const struct dp_vmap_zone *zone, const void *ptr, size_t bytes
) {
	return ptr != NULL &&
	       (zone == NULL || dp_vmap_in_storage(zone, ptr, bytes));
}

// Check the byte span before any worker indexes the store.
static inline int
fwmap_check_store(
	const struct shm_vmap_desc *store,
	uint64_t count,
	uint32_t width,
	const struct dp_vmap_zone *zone
) {
	if (store->elem_len != count * width) {
		return -EINVAL;
	}
	if (store->abs_view != NULL) {
		return dp_vmap_check(store, 1);
	}

	// An unlisted store has whole records in each backing block.
	// Its blocks never passed through the mapping checks.
	const struct shm_vmap_extent *blocks = ADDR_OF(&store->extents);
	if (store->back != NULL ||
	    !fwmap_has_backing(zone, blocks, sizeof(*blocks)) ||
	    blocks[0].bytes < width || blocks[0].bytes % width != 0) {
		return -EINVAL;
	}
	uint32_t per_block = blocks[0].bytes / width;
	uint64_t parts = (count + per_block - 1) / per_block;
	if (parts != blocks[0].extent_count ||
	    !fwmap_has_backing(zone, blocks, parts * sizeof(*blocks))) {
		return -EINVAL;
	}
	for (uint32_t i = 0; i < parts; i++) {
		uint32_t n = count < per_block ? count : per_block;
		if (blocks[i].bytes != n * width ||
		    !fwmap_has_backing(
			    zone, ADDR_OF(&blocks[i].block), blocks[i].bytes
		    )) {
			return -EINVAL;
		}
		count -= n;
	}
	return 0;
}

static inline int
fwmap_mount(struct dp_config *dp, fwmap_t *layer) {
	int rc = dp_vmap_mount_list(dp, &layer->vmaps, &layer->abs_vmap);
	if (rc != 0) {
		return rc;
	}
	const struct dp_vmap_zone *zone = dp->abs_vmap_zone;
	uint64_t buckets = (uint64_t)layer->index_mask + 1 + layer->extra_size;
	if (layer->key_size == 0 || layer->value_size == 0 ||
	    fwmap_check_store(
		    &layer->buckets, buckets, sizeof(fwmap_bucket_t), zone
	    ) != 0 ||
	    fwmap_check_store(
		    &layer->key_store, layer->index_size, layer->key_size, zone
	    ) != 0 ||
	    fwmap_check_store(
		    &layer->value_store,
		    layer->index_size,
		    layer->value_size,
		    zone
	    ) != 0) {
		dp_vmap_release_list(&layer->vmaps, &layer->abs_vmap);
		return -EINVAL;
	}
	return 0;
}

// Several active contexts can share a mounted layer. The first user
// maps its stores and the last releases them.
static inline int
fwmap_acquire_view(struct dp_config *dp, fwmap_t *layer) {
	if (layer->dp_refcnt == 0) {
		int rc = fwmap_mount(dp, layer);
		if (rc != 0) {
			return rc;
		}
	}
	++layer->dp_refcnt;
	return 0;
}

static inline void
fwmap_release_view(fwmap_t *layer) {
	if (--layer->dp_refcnt == 0) {
		dp_vmap_release_list(&layer->vmaps, &layer->abs_vmap);
	}
}
