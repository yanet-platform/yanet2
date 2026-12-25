#pragma once

#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"
#include "lib/statemap/fwmap.h"

// Every store must cover its complete array before a worker can see it.
static inline bool
fwmap_store_valid(const struct shm_vmap_desc *store, uint64_t bytes) {
	return bytes != 0 && store->elem_len == bytes &&
	       dp_vmap_check(store, 1) == 0;
}

static inline int32_t
fwmap_mount(struct dp_config *dp, fwmap_t *layer) {
	int32_t rc = dp_vmap_mount_list(dp, &layer->vmaps, &layer->abs_vmap);
	if (rc != 0) {
		return rc;
	}
	uint64_t buckets = (uint64_t)layer->index_mask + 1 + layer->extra_size;
	uint64_t slots = layer->index_size;
	if (slots != ((uint64_t)layer->index_mask + 1) * FWMAP_BUCKET_ENTRIES ||
	    !fwmap_store_valid(
		    &layer->buckets, buckets * sizeof(fwmap_bucket_t)
	    ) ||
	    !fwmap_store_valid(&layer->key_store, slots * layer->key_size) ||
	    !fwmap_store_valid(
		    &layer->value_store, slots * layer->value_size
	    )) {
		dp_vmap_release_list(&layer->vmaps, &layer->abs_vmap);
		return -EINVAL;
	}
	return 0;
}

// Several active contexts can share a mounted layer. The first user
// maps its stores and the last releases them.
static inline int32_t
fwmap_acquire_view(struct dp_config *dp, fwmap_t *layer) {
	if (layer->dp_refcnt == 0) {
		int32_t rc = fwmap_mount(dp, layer);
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
