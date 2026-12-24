#include "vmap.h"

#include <errno.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <sys/mman.h>

#include "common/hugepages.h"
#include "common/memory_address.h"

#include "lib/controlplane/config/cp_entity.h"
#include "lib/dataplane/config/zone.h"

// The one reservation that an item's multi-extent slices share.
struct dp_vmap_entity {
	void *vbase;
	size_t reservation_bytes;
};

// Attached before the assigner starts and detached after it stops.
struct dp_vmap_zone {
	int storage_fd;
	uintptr_t storage_base;
	uint64_t storage_file_offset;
	size_t storage_size;
	uint64_t page_size;
};

// Reports whether a byte range lies within the attached storage.
static bool
dp_vmap_in_storage(
	const struct dp_vmap_zone *zone, const void *addr, size_t len
) {
	uintptr_t start = (uintptr_t)addr;
	return start >= zone->storage_base &&
	       start - zone->storage_base <= zone->storage_size &&
	       len <= zone->storage_size - (start - zone->storage_base);
}

int
dp_vmap_attach_storage(
	struct dp_config *dp_config,
	int storage_fd,
	void *storage_base,
	uint64_t storage_file_offset,
	size_t storage_size
) {
	if (dp_config == NULL || storage_fd < 0 || storage_base == NULL ||
	    storage_size == 0) {
		return -EINVAL;
	}
	int64_t page_size = file_page_size(storage_fd);
	if (page_size <= 0 || (page_size & (page_size - 1)) != 0) {
		return -EINVAL;
	}
	if ((uintptr_t)storage_base % (uintptr_t)page_size != 0 ||
	    storage_file_offset % (uint64_t)page_size != 0) {
		return -EINVAL;
	}

	struct dp_vmap_zone *zone = calloc(1, sizeof(*zone));
	if (zone == NULL) {
		return -ENOMEM;
	}
	if (dp_config->abs_vmap_zone != NULL) {
		free(zone);
		return -EEXIST;
	}
	zone->storage_fd = storage_fd;
	zone->storage_base = (uintptr_t)storage_base;
	zone->storage_file_offset = storage_file_offset;
	zone->storage_size = storage_size;
	zone->page_size = (uint64_t)page_size;

	dp_config->abs_vmap_zone = zone;
	dp_config->vmap_page_size = zone->page_size;
	return 0;
}

void
dp_vmap_detach_storage(struct dp_config *dp) {
	struct dp_vmap_zone *zone = dp->abs_vmap_zone;
	if (zone == NULL) {
		return;
	}
	dp->abs_vmap_zone = NULL;
	dp->vmap_page_size = 0;
	free(zone);
}

// The offset of an extent's block in the backing file.
static uint64_t
dp_vmap_file_offset(
	const struct dp_vmap_zone *zone, const struct shm_vmap_extent *extent
) {
	const void *block = ADDR_OF(&extent->block);
	return zone->storage_file_offset +
	       (uint64_t)((uintptr_t)block - zone->storage_base);
}

// Validates the extents of a listed descriptor and adds the bytes it takes to
// the item's reservation, none for a single extent.
//
// Without attached storage there are no bounds to check an address against,
// and a single extent is all that can be served. Returns 0, or the negative
// errno refusing the generation.
static int32_t
dp_vmap_measure_desc(
	const struct dp_vmap_zone *zone,
	const struct shm_vmap_desc *desc,
	size_t *reservation_bytes
) {
	const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
	if (extents == NULL) {
		return -EINVAL;
	}
	if (zone == NULL) {
		return extents[0].extent_count == 1 ? 0 : -EINVAL;
	}
	// The first entry holds the table's length, so it is checked before the
	// table is.
	if (!dp_vmap_in_storage(zone, extents, sizeof(*extents))) {
		return -EINVAL;
	}
	const uint64_t table_count = extents[0].extent_count;
	if (table_count == 0 ||
	    !dp_vmap_in_storage(
		    zone, extents, table_count * sizeof(*extents)
	    )) {
		return -EINVAL;
	}
	for (uint64_t idx = 0; idx < table_count; ++idx) {
		const struct shm_vmap_extent *extent = &extents[idx];
		const void *block = ADDR_OF(&extent->block);
		if (extent->bytes == 0 ||
		    !dp_vmap_in_storage(zone, block, extent->bytes)) {
			return -EINVAL;
		}
		// A single extent is read where it lies.
		if (table_count == 1) {
			continue;
		}
		// Only whole pages of the backing file map. Distinct extents
		// fit the storage together, so a larger reservation is refused.
		if (extent->bytes % zone->page_size != 0 ||
		    dp_vmap_file_offset(zone, extent) % zone->page_size != 0 ||
		    extent->bytes > zone->storage_size - *reservation_bytes) {
			return -EINVAL;
		}
		*reservation_bytes += extent->bytes;
	}
	return 0;
}

// Validates an entity's descriptor list and stores the bytes its reservation
// needs, with the multi-extent descriptors packed at page alignment and no
// guard gaps.
//
// A descriptor names the one link that leads to it. A cyclic list reaches
// some descriptor through a second link, which ends the walk there. Returns
// 0, or the negative errno refusing the generation.
static int32_t
dp_vmap_measure(
	const struct dp_vmap_zone *zone,
	struct shm_vmap_list *list,
	size_t *reservation_bytes
) {
	*reservation_bytes = 0;
	struct shm_vmap_desc **link = &list->first;
	for (struct shm_vmap_desc *desc = ADDR_OF(link); desc != NULL;
	     desc = ADDR_OF(link)) {
		if (zone != NULL &&
		    !dp_vmap_in_storage(zone, desc, sizeof(*desc))) {
			return -EINVAL;
		}
		if (ADDR_OF(&desc->back) != link) {
			return -EINVAL;
		}
		int32_t rc =
			dp_vmap_measure_desc(zone, desc, reservation_bytes);
		if (rc != 0) {
			return rc;
		}
		link = &desc->next;
	}
	return 0;
}

// Returns how many extents, from the first, follow one another in the
// backing file, storing the bytes of that run.
//
// A run takes one mapping and so one memory area, as huge page backing
// never merges adjacent mappings.
static uint64_t
dp_vmap_run(
	const struct dp_vmap_zone *zone,
	const struct shm_vmap_extent *extents,
	uint64_t extent_count,
	size_t *run_bytes
) {
	const uint64_t start = dp_vmap_file_offset(zone, &extents[0]);
	size_t bytes = extents[0].bytes;
	uint64_t idx = 1;
	while (idx < extent_count &&
	       dp_vmap_file_offset(zone, &extents[idx]) == start + bytes) {
		bytes += extents[idx].bytes;
		++idx;
	}
	*run_bytes = bytes;
	return idx;
}

// Maps each run of a descriptor's extents over the reservation in list
// order, from the address the cursor holds, and moves it past them.
//
// Returns 0, or the negative errno of the call that failed.
static int32_t
dp_vmap_map_extents(
	const struct dp_vmap_zone *zone,
	const struct shm_vmap_extent *extents,
	uintptr_t *cursor
) {
	const uint64_t table_count = extents[0].extent_count;
	for (uint64_t idx = 0; idx < table_count;) {
		size_t run_bytes = 0;
		off_t offset = (off_t)dp_vmap_file_offset(zone, &extents[idx]);
		idx += dp_vmap_run(
			zone, &extents[idx], table_count - idx, &run_bytes
		);
		void *mapped =
			mmap((void *)*cursor,
			     run_bytes,
			     PROT_READ | PROT_WRITE,
			     MAP_SHARED | MAP_FIXED | MAP_POPULATE,
			     zone->storage_fd,
			     offset);
		if (mapped == MAP_FAILED) {
			return -errno;
		}
		*cursor += run_bytes;
	}
	return 0;
}

// Reserves the address range of an item's multi-extent descriptors.
//
// Returns 0, or the negative errno refusing the generation.
static int32_t
dp_vmap_reserve(
	const struct dp_vmap_zone *zone,
	struct dp_vmap_entity **reservation,
	size_t bytes
) {
	struct dp_vmap_entity *entry = malloc(sizeof(*entry));
	if (entry == NULL) {
		return -ENOMEM;
	}
	// Reserve through the backing file, whose page size the kernel aligns
	// a mapping to. No reservation is charged to the huge page pool, and
	// the extents replace the whole range, so the reserve never faults.
	void *reserve =
		mmap(NULL,
		     bytes,
		     PROT_NONE,
		     MAP_PRIVATE | MAP_NORESERVE,
		     zone->storage_fd,
		     (off_t)zone->storage_file_offset);
	if (reserve == MAP_FAILED) {
		int err = errno;
		free(entry);
		return -err;
	}
	entry->vbase = reserve;
	entry->reservation_bytes = bytes;
	*reservation = entry;
	return 0;
}

int32_t
dp_vmap_mount_list(
	struct dp_config *dp,
	struct shm_vmap_list *list,
	struct dp_vmap_entity **reservation
) {
	const struct dp_vmap_zone *zone = dp->abs_vmap_zone;
	if (*reservation != NULL) {
		return -EINVAL;
	}
	size_t bytes = 0;
	int32_t rc = dp_vmap_measure(zone, list, &bytes);
	if (rc != 0) {
		return rc;
	}
	uintptr_t cursor = 0;
	if (bytes != 0) {
		rc = dp_vmap_reserve(zone, reservation, bytes);
		if (rc != 0) {
			return rc;
		}
		cursor = (uintptr_t)(*reservation)->vbase;
	}

	for (struct shm_vmap_desc *desc = ADDR_OF(&list->first); desc != NULL;
	     desc = ADDR_OF(&desc->next)) {
		const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
		if (extents[0].extent_count == 1) {
			desc->abs_view = ADDR_OF(&extents[0].block);
			continue;
		}
		desc->abs_view = (void *)cursor;
		rc = dp_vmap_map_extents(zone, extents, &cursor);
		if (rc != 0) {
			dp_vmap_release_list(list, reservation);
			return rc;
		}
	}
	if (bytes != 0) {
		// Keeps this second view of the extents out of core dumps. A
		// failure costs only dump size.
		madvise((*reservation)->vbase, bytes, MADV_DONTDUMP);
	}
	return 0;
}

void
dp_vmap_release_list(
	struct shm_vmap_list *list, struct dp_vmap_entity **reservation
) {
	for (struct shm_vmap_desc *desc = ADDR_OF(&list->first); desc != NULL;
	     desc = ADDR_OF(&desc->next)) {
		desc->abs_view = NULL;
	}
	struct dp_vmap_entity *entry = *reservation;
	if (entry == NULL) {
		return;
	}
	*reservation = NULL;
	munmap(entry->vbase, entry->reservation_bytes);
	free(entry);
}

int
dp_vmap_mount(struct dp_config *dp, struct cp_entity *entity) {
	return dp_vmap_mount_list(dp, &entity->vmaps, &entity->abs_vmap);
}

void
dp_vmap_release(struct cp_entity *entity) {
	dp_vmap_release_list(&entity->vmaps, &entity->abs_vmap);
}
