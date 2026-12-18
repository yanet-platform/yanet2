#include "vmap.h"

#include <errno.h>
#include <inttypes.h>
#include <pthread.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/resource.h>

#include "common/container_of.h"
#include "common/hugepages.h"
#include "common/memory_address.h"
#include "common/memory_block.h"

#include "lib/controlplane/config/cp_entity.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/controlplane/config/registry.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/logging/log.h"

#define DP_VMAP_FALLBACK_MAX_MAP_COUNT UINT64_C(65530)
#define DP_VMAP_FALLBACK_BASELINE_VMAS UINT64_C(1024)
#define DP_VMAP_PROCESS_VMA_MARGIN UINT64_C(4096)

// Contiguous virtual base of one mounted multi-extent descriptor.
struct dp_vmap_binding {
	const struct shm_vmap_desc *desc;
	void *vbase;
};

// One entity's virtual reservation and the bindings carved out of it.
//
// The entry keeps all it needs in process memory and never dereferences
// the entity or its descriptors after the mount. The control plane may
// therefore free or reuse them once a generation drops the entity.
struct dp_vmap_entity {
	struct dp_vmap_entity *next;
	// Lookup key. The monotonic identifier tells apart entities that
	// reuse a released address.
	const struct cp_entity *entity;
	uint64_t vmap_id;
	void *vbase;
	size_t reservation_bytes;
	uint64_t extent_count;
	// Whether the generation of the pass in progress carries the entity.
	//
	// Outside a pass every active entry is carried by the generation the
	// dataplane accepted last, since acceptance retires the others.
	bool carried;
	// Whether the pass in progress mounted the entry, which its refusal
	// releases.
	bool fresh;
	bool retired;
	uint64_t retired_at_gen;
	uint64_t desc_count;
	struct dp_vmap_binding bindings[];
};

// Backing storage and mounted entities of one dataplane instance.
struct dp_vmap_zone {
	struct dp_vmap_zone *next;
	struct dp_config *dp_config;
	int storage_fd;
	uintptr_t storage_base;
	uint64_t storage_file_offset;
	size_t storage_size;
	uint64_t page_size;
	uint64_t last_synced_gen;
	struct dp_vmap_entity *entities;
	struct dp_vmap_stats stats;
};

// Identity of a generation entity for lookups and the verdict.
struct dp_vmap_entity_info {
	// What a refusal of the entity names in the verdict.
	uint32_t verdict_kind;
	const char *type;
	const char *name;
	const struct cp_entity *entity;
};

// The pass syncing a generation and the verdict its refusal fills.
struct dp_vmap_pass {
	struct dp_vmap_zone *zone;
	struct cp_config_gen_verdict *verdict;
};

// Guards the process-local registry of attached instances and mounted entities.
static pthread_mutex_t vmap_lock = PTHREAD_MUTEX_INITIALIZER;
static struct dp_vmap_zone *vmap_zones;

// Names the entity whose mapping refuses the generation in the verdict and
// returns the negative errno.
//
// The refusal happens before any worker switches to the generation.
static int
dp_vmap_refuse(
	const struct dp_vmap_pass *pass,
	const struct dp_vmap_entity_info *info,
	int err
) {
	cp_config_gen_verdict_name(
		pass->verdict, info->verdict_kind, info->type, info->name
	);
	return -err;
}

static struct dp_vmap_zone *
dp_vmap_find_zone(const struct dp_config *dp_config) {
	struct dp_vmap_zone *zone = vmap_zones;
	while (zone != NULL && zone->dp_config != dp_config) {
		zone = zone->next;
	}
	return zone;
}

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

// Reads the kernel's per-process map limit, or Linux's default when procfs
// cannot tell.
static uint64_t
dp_vmap_read_max_map_count(void) {
	unsigned long long value = 0;
	FILE *fp = fopen("/proc/sys/vm/max_map_count", "r");
	if (fp == NULL) {
		LOG(WARN,
		    "dp_vmap: cannot open /proc/sys/vm/max_map_count: %s, "
		    "using %" PRIu64,
		    strerror(errno),
		    DP_VMAP_FALLBACK_MAX_MAP_COUNT);
		return DP_VMAP_FALLBACK_MAX_MAP_COUNT;
	}
	if (fscanf(fp, "%llu", &value) != 1) {
		value = 0;
	}
	fclose(fp);
	if (value == 0) {
		LOG(WARN,
		    "dp_vmap: cannot read /proc/sys/vm/max_map_count, using "
		    "%" PRIu64,
		    DP_VMAP_FALLBACK_MAX_MAP_COUNT);
		return DP_VMAP_FALLBACK_MAX_MAP_COUNT;
	}
	return (uint64_t)value;
}

// Counts the mappings the process holds, or a conservative estimate when
// procfs cannot tell.
static uint64_t
dp_vmap_count_process_maps(void) {
	FILE *fp = fopen("/proc/self/maps", "r");
	if (fp == NULL) {
		LOG(WARN,
		    "dp_vmap: cannot open /proc/self/maps: %s, assuming "
		    "%" PRIu64 " mappings",
		    strerror(errno),
		    DP_VMAP_FALLBACK_BASELINE_VMAS);
		return DP_VMAP_FALLBACK_BASELINE_VMAS;
	}
	uint64_t count = 0;
	for (int ch = fgetc(fp); ch != EOF; ch = fgetc(fp)) {
		count += ch == '\n';
	}
	fclose(fp);
	return count;
}

// Warns when the address space limit leaves less than twofold blue-green
// headroom above the linear storage mapping.
static void
dp_vmap_check_rlimit_as(size_t storage_size) {
	struct rlimit rl;
	if (getrlimit(RLIMIT_AS, &rl) != 0) {
		LOG(WARN,
		    "dp_vmap: getrlimit(RLIMIT_AS) failed: %s",
		    strerror(errno));
		return;
	}
	if (rl.rlim_cur != RLIM_INFINITY &&
	    storage_size > (size_t)(rl.rlim_cur / 3)) {
		LOG(WARN,
		    "dp_vmap: RLIMIT_AS (%llu bytes) may be too small for "
		    "virtual mapping headroom over %zu-byte storage",
		    (unsigned long long)rl.rlim_cur,
		    storage_size);
	}
}

// Computes the per-instance budget of multi-extent mappings.
//
// The kernel map limit, less the mappings the process holds and a growth
// margin, is shared by every instance of the process and halved for
// blue-green replacement. Backing pages beyond the allocator's alignment
// guarantee disable stitching.
static uint64_t
dp_vmap_vma_budget(const struct dp_config *dp_config, uint64_t page_size) {
	if (page_size > MEMORY_BLOCK_ALLOCATOR_MAX_ALIGN) {
		LOG(WARN,
		    "dp_vmap: backing page size %" PRIu64
		    " exceeds allocator alignment %u, disabling multi-extent "
		    "stitching",
		    page_size,
		    (unsigned)MEMORY_BLOCK_ALLOCATOR_MAX_ALIGN);
		return 0;
	}
	uint64_t instances =
		dp_config->instance_count > 0 ? dp_config->instance_count : 1;
	uint64_t reserved =
		dp_vmap_count_process_maps() + DP_VMAP_PROCESS_VMA_MARGIN;
	uint64_t max_map_count = dp_vmap_read_max_map_count();
	uint64_t usable =
		max_map_count > reserved ? max_map_count - reserved : 0;
	return usable / (2 * instances);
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
		LOG(ERROR, "dp_vmap: invalid storage attachment arguments");
		return -1;
	}
	long page_size = file_page_size(storage_fd);
	if (page_size <= 0 || (page_size & (page_size - 1)) != 0) {
		LOG(ERROR, "dp_vmap: invalid backing page size %ld", page_size);
		return -1;
	}
	if ((uintptr_t)storage_base % (uintptr_t)page_size != 0 ||
	    storage_file_offset % (uint64_t)page_size != 0) {
		LOG(ERROR,
		    "dp_vmap: storage base %p or file offset %" PRIu64
		    " is not aligned to page size %ld",
		    storage_base,
		    storage_file_offset,
		    page_size);
		return -1;
	}
	dp_vmap_check_rlimit_as(storage_size);

	struct dp_vmap_zone *zone = calloc(1, sizeof(*zone));
	if (zone == NULL) {
		LOG(ERROR, "dp_vmap: failed to allocate zone state");
		return -1;
	}
	zone->dp_config = dp_config;
	zone->storage_fd = storage_fd;
	zone->storage_base = (uintptr_t)storage_base;
	zone->storage_file_offset = storage_file_offset;
	zone->storage_size = storage_size;
	zone->page_size = (uint64_t)page_size;

	pthread_mutex_lock(&vmap_lock);
	if (dp_vmap_find_zone(dp_config) != NULL) {
		pthread_mutex_unlock(&vmap_lock);
		free(zone);
		LOG(ERROR,
		    "dp_vmap: storage already attached for dp_config %p",
		    (void *)dp_config);
		return -1;
	}
	zone->next = vmap_zones;
	vmap_zones = zone;
	pthread_mutex_unlock(&vmap_lock);

	dp_config->vmap_page_size = zone->page_size;
	dp_config->vmap_vma_budget =
		dp_vmap_vma_budget(dp_config, zone->page_size);
	return 0;
}

// Unmaps an entry's whole reservation in one call and frees the entry.
static void
dp_vmap_release(struct dp_vmap_zone *zone, struct dp_vmap_entity *entry) {
	if (munmap(entry->vbase, entry->reservation_bytes) != 0) {
		LOG(WARN,
		    "dp_vmap: munmap(%p, %zu) failed for vmap_id=%" PRIu64
		    ": %s",
		    entry->vbase,
		    entry->reservation_bytes,
		    entry->vmap_id,
		    strerror(errno));
	}
	zone->stats.munmap_calls += 1;
	free(entry);
}

void
dp_vmap_detach_storage(struct dp_config *dp_config) {
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone **link = &vmap_zones;
	while (*link != NULL && (*link)->dp_config != dp_config) {
		link = &(*link)->next;
	}
	struct dp_vmap_zone *zone = *link;
	if (zone != NULL) {
		*link = zone->next;
	}
	pthread_mutex_unlock(&vmap_lock);

	// Unlinked, the zone is no longer reachable by any other caller.
	if (zone == NULL) {
		return;
	}
	while (zone->entities != NULL) {
		struct dp_vmap_entity *entry = zone->entities;
		zone->entities = entry->next;
		dp_vmap_release(zone, entry);
	}
	free(zone);
}

// Returns the active entry mounted for an entity, or NULL.
//
// Retired entries stay inert until their reap, so an entity a later
// generation carries again mounts afresh.
static struct dp_vmap_entity *
dp_vmap_find(const struct dp_vmap_zone *zone, const struct cp_entity *entity) {
	for (struct dp_vmap_entity *entry = zone->entities; entry != NULL;
	     entry = entry->next) {
		if (!entry->retired && entry->entity == entity &&
		    entry->vmap_id == entity->vmap_id) {
			return entry;
		}
	}
	return NULL;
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
	const struct dp_vmap_pass *pass,
	const struct dp_vmap_entity_info *info,
	const struct shm_vmap_extent *extent
) {
	const struct dp_vmap_zone *zone = pass->zone;
	const void *block = ADDR_OF(&extent->block);
	uint64_t file_off = dp_vmap_file_offset(zone, extent);
	if (extent->bytes == 0 || extent->bytes % zone->page_size != 0 ||
	    file_off % zone->page_size != 0 ||
	    !dp_vmap_in_storage(zone, block, extent->bytes)) {
		return dp_vmap_refuse(pass, info, EINVAL);
	}
	return 0;
}

// Validates an entity's descriptor list and stores the bytes its
// reservation needs, with the descriptors packed at page alignment and no
// guard gaps.
//
// The budget trusts the entity's extent count, so the linked extents must
// sum to it exactly. It also bounds the walk. Returns 0, or the negative
// errno refusing the generation.
static int
dp_vmap_measure(
	const struct dp_vmap_pass *pass,
	const struct dp_vmap_entity_info *info,
	uint64_t *desc_count,
	size_t *reservation_bytes
) {
	const struct dp_vmap_zone *zone = pass->zone;
	const uint64_t declared = info->entity->vmap_extent_count;
	uint64_t extent_count = 0;
	size_t reservation = 0;
	*desc_count = 0;
	for (const struct shm_vmap_desc *desc = ADDR_OF(&info->entity->vmaps);
	     desc != NULL;
	     desc = ADDR_OF(&desc->next)) {
		const struct shm_vmap_extent *extents = NULL;
		if (dp_vmap_in_storage(zone, desc, sizeof(*desc))) {
			extents = ADDR_OF(&desc->extents);
		}
		if (extents == NULL || desc->extent_count < 2 ||
		    desc->extent_count > declared - extent_count ||
		    desc->extent_count >
			    zone->storage_size / sizeof(*extents) ||
		    !dp_vmap_in_storage(
			    zone, extents, desc->extent_count * sizeof(*extents)
		    )) {
			return dp_vmap_refuse(pass, info, EINVAL);
		}
		if (desc->total_bytes >
		    SIZE_MAX - zone->page_size - reservation) {
			return dp_vmap_refuse(pass, info, EINVAL);
		}
		uint64_t bytes = 0;
		for (uint64_t idx = 0; idx < desc->extent_count; ++idx) {
			int rc =
				dp_vmap_check_extent(pass, info, &extents[idx]);
			if (rc != 0) {
				return rc;
			}
			if (extents[idx].bytes > desc->total_bytes - bytes) {
				return dp_vmap_refuse(pass, info, EINVAL);
			}
			bytes += extents[idx].bytes;
		}
		if (bytes != desc->total_bytes) {
			return dp_vmap_refuse(pass, info, EINVAL);
		}
		reservation += (size_t)bytes;
		extent_count += desc->extent_count;
		*desc_count += 1;
	}
	if (extent_count != declared) {
		return dp_vmap_refuse(pass, info, EINVAL);
	}
	*reservation_bytes = reservation;
	return 0;
}

// Mounts an entity's multi-extent descriptors into one fresh reservation
// packed tightly at the backing page size.
//
// Returns 0, or the negative errno refusing the generation, which leaves
// no mapping of the entity behind.
static int
dp_vmap_mount(
	const struct dp_vmap_pass *pass, const struct dp_vmap_entity_info *info
) {
	struct dp_vmap_zone *zone = pass->zone;
	uint64_t desc_count = 0;
	size_t bytes = 0;
	int rc = dp_vmap_measure(pass, info, &desc_count, &bytes);
	if (rc != 0) {
		return rc;
	}
	const uint64_t extent_count = info->entity->vmap_extent_count;
	struct dp_vmap_entity *entry = calloc(
		1, sizeof(*entry) + desc_count * sizeof(entry->bindings[0])
	);
	if (entry == NULL) {
		return dp_vmap_refuse(pass, info, ENOMEM);
	}

	// Over-reserve one page to align the base, then trim the slack.
	const size_t page = (size_t)zone->page_size;
	void *raw =
		mmap(NULL,
		     bytes + page,
		     PROT_NONE,
		     MAP_PRIVATE | MAP_ANONYMOUS,
		     -1,
		     0);
	if (raw == MAP_FAILED) {
		int err = errno;
		free(entry);
		return dp_vmap_refuse(pass, info, err);
	}
	uintptr_t vbase = ((uintptr_t)raw + page - 1) & ~(uintptr_t)(page - 1);
	size_t leading = (size_t)(vbase - (uintptr_t)raw);
	if (leading > 0) {
		munmap(raw, leading);
	}
	if (page - leading > 0) {
		munmap((void *)(vbase + bytes), page - leading);
	}

	// Map each extent over its slice of the reservation in list order.
	uintptr_t cursor = vbase;
	uint64_t desc_idx = 0;
	for (const struct shm_vmap_desc *desc = ADDR_OF(&info->entity->vmaps);
	     desc != NULL;
	     desc = ADDR_OF(&desc->next), ++desc_idx) {
		entry->bindings[desc_idx].desc = desc;
		entry->bindings[desc_idx].vbase = (void *)cursor;
		const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
		for (uint64_t idx = 0; idx < desc->extent_count; ++idx) {
			off_t offset =
				(off_t)dp_vmap_file_offset(zone, &extents[idx]);
			void *mapped =
				mmap((void *)cursor,
				     extents[idx].bytes,
				     PROT_READ | PROT_WRITE,
				     MAP_SHARED | MAP_FIXED | MAP_POPULATE,
				     zone->storage_fd,
				     offset);
			if (mapped == MAP_FAILED) {
				int err = errno;
				munmap((void *)vbase, bytes);
				free(entry);
				return dp_vmap_refuse(pass, info, err);
			}
			cursor += extents[idx].bytes;
		}
	}
	if (madvise((void *)vbase, bytes, MADV_DONTDUMP) != 0) {
		LOG(WARN,
		    "dp_vmap: madvise(MADV_DONTDUMP) failed for "
		    "vmap_id=%" PRIu64 ": %s",
		    info->entity->vmap_id,
		    strerror(errno));
	}

	entry->entity = info->entity;
	entry->vmap_id = info->entity->vmap_id;
	entry->vbase = (void *)vbase;
	entry->reservation_bytes = bytes;
	entry->extent_count = extent_count;
	entry->carried = true;
	entry->fresh = true;
	entry->desc_count = desc_count;
	entry->next = zone->entities;
	zone->entities = entry;

	zone->stats.active_entities += 1;
	zone->stats.active_descriptors += desc_count;
	zone->stats.active_extents += extent_count;
	zone->stats.active_bytes += bytes;
	zone->stats.mount_count += 1;
	zone->stats.mmap_calls += 1 + extent_count;
	return 0;
}

// Marks a retained entity as carried by the generation.
//
// A retained entity keeps the descriptors and extent count it was mounted
// with, since its mount is reused without remapping. Returns 0, or the
// negative errno refusing the generation.
static int
dp_vmap_mark(
	const struct dp_vmap_pass *pass, const struct dp_vmap_entity_info *info
) {
	struct dp_vmap_entity *entry = dp_vmap_find(pass->zone, info->entity);
	if (entry == NULL) {
		return 0;
	}
	const struct shm_vmap_desc *desc = ADDR_OF(&info->entity->vmaps);
	uint64_t idx = 0;
	while (desc != NULL && idx < entry->desc_count &&
	       desc == entry->bindings[idx].desc) {
		desc = ADDR_OF(&desc->next);
		++idx;
	}
	if (desc != NULL || idx != entry->desc_count ||
	    info->entity->vmap_extent_count != entry->extent_count) {
		return dp_vmap_refuse(pass, info, EINVAL);
	}
	entry->carried = true;
	pass->zone->stats.cache_hit_count += 1;
	return 0;
}

// Mounts an entity the generation adds.
static int
dp_vmap_mount_new(
	const struct dp_vmap_pass *pass, const struct dp_vmap_entity_info *info
) {
	if (dp_vmap_find(pass->zone, info->entity) != NULL) {
		return 0;
	}
	return dp_vmap_mount(pass, info);
}

typedef int (*dp_vmap_visit)(
	const struct dp_vmap_pass *pass, const struct dp_vmap_entity_info *info
);

// Hands an entity that links multi-extent descriptors to a sync pass.
static int
dp_vmap_visit_entity(
	const struct dp_vmap_pass *pass,
	const struct dp_vmap_entity_info *info,
	dp_vmap_visit visit
) {
	if (ADDR_OF(&info->entity->vmaps) == NULL) {
		return 0;
	}
	if (pass->zone == NULL) {
		return dp_vmap_refuse(pass, info, EINVAL);
	}
	if (info->entity->vmap_id == 0) {
		return dp_vmap_refuse(pass, info, EINVAL);
	}
	return visit(pass, info);
}

// Runs a sync pass over every object and module of a generation, stopping
// at the first refusal.
static int
dp_vmap_visit_gen(
	const struct dp_vmap_pass *pass,
	struct cp_config_gen *config_gen,
	dp_vmap_visit visit
) {
	struct registry *objects =
		&config_gen->object_registry.entity_registry.registry;
	for (uint64_t idx = 0;
	     ADDR_OF(&objects->items) != NULL && idx < objects->capacity;
	     ++idx) {
		struct registry_item *item = registry_get(objects, idx);
		if (item == NULL) {
			continue;
		}
		struct cp_object *object =
			container_of(item, struct cp_object, entity);
		struct dp_vmap_entity_info info = {
			.verdict_kind = CP_CONFIG_GEN_VERDICT_OBJECT,
			.type = object->type,
			.name = object->name,
			.entity = &object->entity,
		};
		int rc = dp_vmap_visit_entity(pass, &info, visit);
		if (rc != 0) {
			return rc;
		}
	}

	struct registry *modules =
		&config_gen->module_registry.entity_registry.registry;
	for (uint64_t idx = 0;
	     ADDR_OF(&modules->items) != NULL && idx < modules->capacity;
	     ++idx) {
		struct registry_item *item = registry_get(modules, idx);
		if (item == NULL) {
			continue;
		}
		struct cp_module *module =
			container_of(item, struct cp_module, entity);
		struct dp_vmap_entity_info info = {
			.verdict_kind = CP_CONFIG_GEN_VERDICT_MODULE,
			.type = module->type,
			.name = module->name,
			.entity = &module->entity,
		};
		int rc = dp_vmap_visit_entity(pass, &info, visit);
		if (rc != 0) {
			return rc;
		}
	}
	return 0;
}

// Refuses a generation whose entities declare more extents than the
// budget admits, before any of them maps.
//
// The budget belongs to the whole generation, so the refusal names no
// entity. Returns 0, or the negative errno refusing the generation.
static int
dp_vmap_check_budget(
	const struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	const uint64_t budget = dp_config->vmap_vma_budget;
	uint64_t total = 0;
	bool overflow = false;
	struct registry *objects =
		&config_gen->object_registry.entity_registry.registry;
	for (uint64_t idx = 0;
	     ADDR_OF(&objects->items) != NULL && idx < objects->capacity;
	     ++idx) {
		struct registry_item *item = registry_get(objects, idx);
		if (item != NULL) {
			struct cp_object *object =
				container_of(item, struct cp_object, entity);
			uint64_t count = object->entity.vmap_extent_count;
			overflow = overflow || count > UINT64_MAX - total;
			total += count;
		}
	}
	struct registry *modules =
		&config_gen->module_registry.entity_registry.registry;
	for (uint64_t idx = 0;
	     ADDR_OF(&modules->items) != NULL && idx < modules->capacity;
	     ++idx) {
		struct registry_item *item = registry_get(modules, idx);
		if (item != NULL) {
			struct cp_module *module =
				container_of(item, struct cp_module, entity);
			uint64_t count = module->entity.vmap_extent_count;
			overflow = overflow || count > UINT64_MAX - total;
			total += count;
		}
	}
	if (!overflow && total <= budget) {
		return 0;
	}
	return -ENOSPC;
}

// Releases the mounts the pass in progress made and marks every other
// active entry carried again.
static void
dp_vmap_unwind(struct dp_vmap_zone *zone) {
	struct dp_vmap_entity **link = &zone->entities;
	while (*link != NULL) {
		struct dp_vmap_entity *entry = *link;
		if (!entry->fresh) {
			entry->carried = !entry->retired;
			link = &entry->next;
			continue;
		}
		*link = entry->next;
		zone->stats.active_entities -= 1;
		zone->stats.active_descriptors -= entry->desc_count;
		zone->stats.active_extents -= entry->extent_count;
		zone->stats.active_bytes -= entry->reservation_bytes;
		dp_vmap_release(zone, entry);
	}
}

int
dp_vmap_sync_gen(
	struct dp_config *dp_config,
	struct cp_config_gen *config_gen,
	struct cp_config_gen_verdict *verdict
) {
	if (dp_config == NULL || config_gen == NULL) {
		return 0;
	}
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	const struct dp_vmap_pass pass = {.zone = zone, .verdict = verdict};

	// Mounts are found by entity and identifier, never by descriptor
	// address, and a lookup binds a descriptor to an entity the
	// generation carries. So the mounts of entities the generation drops
	// may stay active until the generation is accepted.
	for (struct dp_vmap_entity *entry = zone ? zone->entities : NULL;
	     entry != NULL;
	     entry = entry->next) {
		entry->carried = false;
		entry->fresh = false;
	}
	int rc = dp_vmap_visit_gen(&pass, config_gen, dp_vmap_mark);
	if (rc == 0) {
		rc = dp_vmap_check_budget(dp_config, config_gen);
	}
	if (rc == 0) {
		rc = dp_vmap_visit_gen(&pass, config_gen, dp_vmap_mount_new);
	}
	if (rc != 0 && zone != NULL) {
		dp_vmap_unwind(zone);
	}
	pthread_mutex_unlock(&vmap_lock);
	return rc;
}

void
dp_vmap_refuse_gen(struct dp_config *dp_config) {
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	if (zone != NULL) {
		dp_vmap_unwind(zone);
	}
	pthread_mutex_unlock(&vmap_lock);
}

void
dp_vmap_accept_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	if (dp_config == NULL || config_gen == NULL) {
		return;
	}
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	for (struct dp_vmap_entity *entry = zone ? zone->entities : NULL;
	     entry != NULL;
	     entry = entry->next) {
		entry->fresh = false;
		if (entry->retired || entry->carried) {
			continue;
		}
		entry->retired = true;
		entry->retired_at_gen = config_gen->gen;
		zone->stats.active_entities -= 1;
		zone->stats.active_descriptors -= entry->desc_count;
		zone->stats.active_extents -= entry->extent_count;
		zone->stats.active_bytes -= entry->reservation_bytes;
		zone->stats.retired_entities += 1;
	}
	if (zone != NULL) {
		zone->last_synced_gen = config_gen->gen;
	}
	pthread_mutex_unlock(&vmap_lock);
}

int
dp_vmap_resolve(
	struct dp_config *dp_config,
	const struct shm_vmap_desc *desc,
	void **base
) {
	*base = NULL;
	if (desc == NULL || desc->elem_len == 0) {
		return 0;
	}
	if (desc->extent_count == 1) {
		const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
		if (extents == NULL) {
			return -EINVAL;
		}
		*base = ADDR_OF(&extents[0].block);
		return 0;
	}

	// Only an entity the generation carries binds the descriptor: one the
	// generation drops may have handed it over or freed it for reuse.
	void *vbase = NULL;
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	for (struct dp_vmap_entity *entry = zone ? zone->entities : NULL;
	     entry != NULL && vbase == NULL;
	     entry = entry->next) {
		for (uint64_t idx = 0; !entry->retired && entry->carried &&
				       idx < entry->desc_count;
		     ++idx) {
			if (entry->bindings[idx].desc == desc) {
				vbase = entry->bindings[idx].vbase;
				break;
			}
		}
	}
	pthread_mutex_unlock(&vmap_lock);

	if (vbase == NULL) {
		return -EINVAL;
	}
	*base = vbase;
	return 0;
}

// Finds the oldest generation a worker may still run.
//
// The harness reaps only under its round lock, which no round runs
// without, so every synced generation is quiescent there. Returns false
// while the worker array is not wired.
static bool
dp_vmap_quiescent_gen(
	const struct dp_config *dp_config,
	const struct dp_vmap_zone *zone,
	uint64_t *gen
) {
	if (dp_config->external_worker_rounds) {
		*gen = zone->last_synced_gen;
		return true;
	}
	*gen = UINT64_MAX;
	struct dp_worker *const *workers = ADDR_OF(&dp_config->workers);
	for (uint64_t idx = 0; idx < dp_config->worker_count; ++idx) {
		struct dp_worker *worker =
			workers != NULL ? ADDR_OF(workers + idx) : NULL;
		if (worker == NULL) {
			return false;
		}
		uint64_t worker_gen =
			__atomic_load_n(&worker->gen, __ATOMIC_ACQUIRE);
		if (worker_gen < *gen) {
			*gen = worker_gen;
		}
	}
	return true;
}

void
dp_vmap_reap(struct dp_config *dp_config) {
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	uint64_t quiescent_gen = 0;
	if (zone == NULL || zone->stats.retired_entities == 0 ||
	    !dp_vmap_quiescent_gen(dp_config, zone, &quiescent_gen)) {
		pthread_mutex_unlock(&vmap_lock);
		return;
	}
	struct dp_vmap_entity **link = &zone->entities;
	while (*link != NULL) {
		struct dp_vmap_entity *entry = *link;
		if (!entry->retired || entry->retired_at_gen > quiescent_gen) {
			link = &entry->next;
			continue;
		}
		*link = entry->next;
		zone->stats.retired_entities -= 1;
		zone->stats.reap_count += 1;
		dp_vmap_release(zone, entry);
	}
	pthread_mutex_unlock(&vmap_lock);
}

int
dp_vmap_stats(struct dp_config *dp_config, struct dp_vmap_stats *out) {
	if (out == NULL) {
		return -1;
	}
	memset(out, 0, sizeof(*out));
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	if (zone != NULL) {
		*out = zone->stats;
	}
	pthread_mutex_unlock(&vmap_lock);
	return zone != NULL ? 0 : -1;
}
