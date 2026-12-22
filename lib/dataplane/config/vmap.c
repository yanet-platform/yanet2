#include "vmap.h"

#include <errno.h>
#include <pthread.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>

#include "common/hugepages.h"
#include "common/memory_address.h"

#include "lib/controlplane/config/cp_entity.h"
#include "lib/dataplane/config/zone.h"

// Contiguous virtual view of one mounted multi-extent descriptor.
//
// The view spans the sum of the descriptor's extents.
struct dp_vmap_binding {
	const struct shm_vmap_desc *desc;
	void *vbase;
	uint64_t bytes;
};

// Release needs only the reservation and counts saved at mount time.
struct dp_vmap_entity {
	void *vbase;
	size_t reservation_bytes;
	uint64_t extent_count;
	uint64_t desc_count;
	struct dp_vmap_binding bindings[];
};

// Attached before the assigner starts and detached after it stops.
struct dp_vmap_zone {
	pthread_mutex_t stats_lock;
	int storage_fd;
	uintptr_t storage_base;
	uint64_t storage_file_offset;
	size_t storage_size;
	uint64_t page_size;
	struct dp_vmap_stats stats;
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
	long page_size = file_page_size(storage_fd);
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
	int rc = pthread_mutex_init(&zone->stats_lock, NULL);
	if (rc != 0) {
		free(zone);
		return -rc;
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
dp_vmap_release(struct dp_config *dp, struct cp_entity *entity) {
	struct dp_vmap_entity *entry = entity->abs_vmap;
	if (entry == NULL) {
		return;
	}
	entity->abs_vmap = NULL;
	munmap(entry->vbase, entry->reservation_bytes);
	struct dp_vmap_zone *zone = dp->abs_vmap_zone;
	pthread_mutex_lock(&zone->stats_lock);
	zone->stats.munmap_calls++;
	zone->stats.active_entities--;
	zone->stats.active_descriptors -= entry->desc_count;
	zone->stats.active_extents -= entry->extent_count;
	zone->stats.active_bytes -= entry->reservation_bytes;
	pthread_mutex_unlock(&zone->stats_lock);
	free(entry);
}

void
dp_vmap_detach_storage(struct dp_config *dp) {
	struct dp_vmap_zone *zone = dp->abs_vmap_zone;
	if (zone == NULL) {
		return;
	}
	dp->abs_vmap_zone = NULL;
	dp->vmap_page_size = 0;
	pthread_mutex_destroy(&zone->stats_lock);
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

// Validates one extent of a multi-extent descriptor.
//
// Returns 0, or the negative errno refusing the generation.
static int
dp_vmap_check_extent(
	const struct dp_vmap_zone *zone, const struct shm_vmap_extent *extent
) {
	const void *block = ADDR_OF(&extent->block);
	uint64_t file_off = dp_vmap_file_offset(zone, extent);
	if (extent->bytes == 0 || extent->bytes % zone->page_size != 0 ||
	    file_off % zone->page_size != 0 ||
	    !dp_vmap_in_storage(zone, block, extent->bytes)) {
		return -EINVAL;
	}
	return 0;
}

// Validates an entity's descriptor list and stores its descriptor and extent
// counts and the bytes its reservation needs, with the descriptors packed at
// page alignment and no guard gaps.
//
// Distinct extents fit the storage together, so a reservation larger than the
// storage is refused. That also ends the walk of a cyclic list, since every
// descriptor adds whole pages. Returns 0, or the negative errno refusing the
// generation.
static int
dp_vmap_measure(
	const struct dp_vmap_zone *zone,
	const struct cp_entity *entity,
	uint64_t *desc_count,
	uint64_t *extent_count,
	size_t *reservation_bytes
) {
	size_t reservation = 0;
	*desc_count = 0;
	*extent_count = 0;
	for (const struct shm_vmap_desc *desc = ADDR_OF(&entity->vmaps.first);
	     desc != NULL;
	     desc = ADDR_OF(&desc->next)) {
		const struct shm_vmap_extent *extents = NULL;
		if (dp_vmap_in_storage(zone, desc, sizeof(*desc))) {
			extents = ADDR_OF(&desc->extents);
		}
		// The first entry holds the table's length, so it is checked
		// before the table is.
		if (extents == NULL ||
		    !dp_vmap_in_storage(zone, extents, sizeof(*extents))) {
			return -EINVAL;
		}
		const uint64_t table_count = extents[0].extent_count;
		if (table_count < 2 ||
		    !dp_vmap_in_storage(
			    zone, extents, table_count * sizeof(*extents)
		    )) {
			return -EINVAL;
		}
		for (uint64_t idx = 0; idx < table_count; ++idx) {
			int rc = dp_vmap_check_extent(zone, &extents[idx]);
			if (rc != 0) {
				return rc;
			}
			if (extents[idx].bytes >
			    zone->storage_size - reservation) {
				return -EINVAL;
			}
			reservation += extents[idx].bytes;
		}
		*extent_count += table_count;
		*desc_count += 1;
	}
	*reservation_bytes = reservation;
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

// Mounts an entity's multi-extent descriptors into one fresh reservation
// packed tightly at the backing page size.
//
// Returns 0, or the negative errno refusing the generation, which leaves
// no mapping of the entity behind.
int
dp_vmap_mount(struct dp_config *dp, struct cp_entity *entity) {
	if (ADDR_OF(&entity->vmaps.first) == NULL) {
		return 0;
	}
	struct dp_vmap_zone *zone = dp->abs_vmap_zone;
	if (zone == NULL || entity->abs_vmap != NULL) {
		return -EINVAL;
	}
	uint64_t desc_count = 0;
	uint64_t extent_count = 0;
	size_t bytes = 0;
	int rc = dp_vmap_measure(
		zone, entity, &desc_count, &extent_count, &bytes
	);
	if (rc != 0) {
		return rc;
	}
	struct dp_vmap_entity *entry = calloc(
		1, sizeof(*entry) + desc_count * sizeof(entry->bindings[0])
	);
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
	const uintptr_t vbase = (uintptr_t)reserve;

	// Map each run of a descriptor's extents over its slice of the
	// reservation in list order.
	uintptr_t cursor = vbase;
	uint64_t desc_idx = 0;
	uint64_t mmap_calls = 1;
	for (const struct shm_vmap_desc *desc = ADDR_OF(&entity->vmaps.first);
	     desc != NULL;
	     desc = ADDR_OF(&desc->next), ++desc_idx) {
		struct dp_vmap_binding *binding = &entry->bindings[desc_idx];
		binding->desc = desc;
		binding->vbase = (void *)cursor;
		const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
		const uint64_t table_count = extents[0].extent_count;
		for (uint64_t idx = 0; idx < table_count;) {
			size_t run_bytes = 0;
			off_t offset =
				(off_t)dp_vmap_file_offset(zone, &extents[idx]);
			idx += dp_vmap_run(
				zone,
				&extents[idx],
				table_count - idx,
				&run_bytes
			);
			void *mapped =
				mmap((void *)cursor,
				     run_bytes,
				     PROT_READ | PROT_WRITE,
				     MAP_SHARED | MAP_FIXED | MAP_POPULATE,
				     zone->storage_fd,
				     offset);
			if (mapped == MAP_FAILED) {
				int err = errno;
				munmap((void *)vbase, bytes);
				free(entry);
				return -err;
			}
			cursor += run_bytes;
			mmap_calls += 1;
		}
		binding->bytes = cursor - (uintptr_t)binding->vbase;
	}
	// Keeps this second view of the extents out of core dumps. A failure
	// costs only dump size.
	madvise((void *)vbase, bytes, MADV_DONTDUMP);

	entry->vbase = (void *)vbase;
	entry->reservation_bytes = bytes;
	entry->extent_count = extent_count;
	entry->desc_count = desc_count;
	entity->abs_vmap = entry;

	pthread_mutex_lock(&zone->stats_lock);
	zone->stats.active_entities += 1;
	zone->stats.active_descriptors += desc_count;
	zone->stats.active_extents += extent_count;
	zone->stats.active_bytes += bytes;
	zone->stats.mount_count += 1;
	zone->stats.mmap_calls += mmap_calls;
	pthread_mutex_unlock(&zone->stats_lock);
	return 0;
}

int
dp_vmap_resolve(
	const struct cp_entity *entity,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
) {
	*base = NULL;
	*bytes = 0;
	if (desc == NULL || desc->elem_len == 0) {
		return 0;
	}
	const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
	if (extents == NULL) {
		return -EINVAL;
	}
	if (extents[0].extent_count == 1) {
		*base = ADDR_OF(&extents[0].block);
		*bytes = extents[0].bytes;
		return 0;
	}

	const struct dp_vmap_entity *entry = entity ? entity->abs_vmap : NULL;
	if (entry != NULL) {
		for (uint64_t i = 0; i < entry->desc_count; ++i) {
			if (entry->bindings[i].desc == desc) {
				*base = entry->bindings[i].vbase;
				*bytes = entry->bindings[i].bytes;
				return 0;
			}
		}
	}
	return -EINVAL;
}

int
dp_vmap_stats(struct dp_config *dp_config, struct dp_vmap_stats *out) {
	if (out == NULL) {
		return -1;
	}
	memset(out, 0, sizeof(*out));
	struct dp_vmap_zone *zone = dp_config->abs_vmap_zone;
	if (zone == NULL) {
		return -1;
	}
	pthread_mutex_lock(&zone->stats_lock);
	*out = zone->stats;
	pthread_mutex_unlock(&zone->stats_lock);
	return 0;
}
