#include "vmap.h"

#include <errno.h>
#include <pthread.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>

#include "common/container_of.h"
#include "common/hugepages.h"
#include "common/memory_address.h"

#include "lib/controlplane/config/cp_entity.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/controlplane/config/registry.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"

// Contiguous virtual view of one mounted multi-extent descriptor.
//
// The view spans the sum of the descriptor's extents.
struct dp_vmap_binding {
	const struct shm_vmap_desc *desc;
	void *vbase;
	uint64_t bytes;
};

// Which generations an entry's mount serves.
//
// Outside a pass every entry is current or retired.
enum dp_vmap_entity_state {
	// Serves the accepted generation and, during a pass, the generation
	// in preparation too.
	DP_VMAP_ENTITY_CURRENT,
	// Serves only the accepted generation: the pass in progress has not
	// met the entity. Acceptance retires it and refusal makes it current
	// again.
	DP_VMAP_ENTITY_OLD,
	// Serves only the generation in preparation, whose refusal releases
	// it.
	DP_VMAP_ENTITY_NEW,
	// Serves no generation and stays mapped until every worker has moved
	// past the generation that dropped it.
	DP_VMAP_ENTITY_RETIRED,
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
	enum dp_vmap_entity_state state;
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
		return -EEXIST;
	}
	zone->next = vmap_zones;
	vmap_zones = zone;
	pthread_mutex_unlock(&vmap_lock);

	dp_config->vmap_page_size = zone->page_size;
	return 0;
}

// Unmaps an entry's whole reservation in one call and frees the entry.
//
// A failed unmap only leaks the range, which nothing refers to once the
// entry is freed.
static void
dp_vmap_release(struct dp_vmap_zone *zone, struct dp_vmap_entity *entry) {
	munmap(entry->vbase, entry->reservation_bytes);
	zone->stats.munmap_calls += 1;
	free(entry);
}

// Takes an entry that stops serving any generation out of the active counts.
static void
dp_vmap_deactivate(
	struct dp_vmap_zone *zone, const struct dp_vmap_entity *entry
) {
	zone->stats.active_entities -= 1;
	zone->stats.active_descriptors -= entry->desc_count;
	zone->stats.active_extents -= entry->extent_count;
	zone->stats.active_bytes -= entry->reservation_bytes;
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
		if (entry->state != DP_VMAP_ENTITY_RETIRED &&
		    entry->entity == entity &&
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
// The linked extents must sum to the entity's extent count exactly, which
// also bounds the walk. Their bytes, summed without overflow, size the
// reservation. Returns 0, or the negative errno refusing the generation.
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
		for (uint64_t idx = 0; idx < desc->extent_count; ++idx) {
			int rc =
				dp_vmap_check_extent(pass, info, &extents[idx]);
			if (rc != 0) {
				return rc;
			}
			if (extents[idx].bytes > SIZE_MAX - reservation) {
				return dp_vmap_refuse(pass, info, EINVAL);
			}
			reservation += (size_t)extents[idx].bytes;
		}
		extent_count += desc->extent_count;
		*desc_count += 1;
	}
	if (extent_count != declared) {
		return dp_vmap_refuse(pass, info, EINVAL);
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
		return dp_vmap_refuse(pass, info, err);
	}
	const uintptr_t vbase = (uintptr_t)reserve;

	// Map each run of a descriptor's extents over its slice of the
	// reservation in list order.
	uintptr_t cursor = vbase;
	uint64_t desc_idx = 0;
	uint64_t mmap_calls = 1;
	for (const struct shm_vmap_desc *desc = ADDR_OF(&info->entity->vmaps);
	     desc != NULL;
	     desc = ADDR_OF(&desc->next), ++desc_idx) {
		struct dp_vmap_binding *binding = &entry->bindings[desc_idx];
		binding->desc = desc;
		binding->vbase = (void *)cursor;
		const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
		for (uint64_t idx = 0; idx < desc->extent_count;) {
			size_t run_bytes = 0;
			off_t offset =
				(off_t)dp_vmap_file_offset(zone, &extents[idx]);
			idx += dp_vmap_run(
				zone,
				&extents[idx],
				desc->extent_count - idx,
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
				return dp_vmap_refuse(pass, info, err);
			}
			cursor += run_bytes;
			mmap_calls += 1;
		}
		binding->bytes = cursor - (uintptr_t)binding->vbase;
	}
	// Keeps this second view of the extents out of core dumps. A failure
	// costs only dump size.
	madvise((void *)vbase, bytes, MADV_DONTDUMP);

	entry->entity = info->entity;
	entry->vmap_id = info->entity->vmap_id;
	entry->vbase = (void *)vbase;
	entry->reservation_bytes = bytes;
	entry->extent_count = extent_count;
	entry->state = DP_VMAP_ENTITY_NEW;
	entry->desc_count = desc_count;
	entry->next = zone->entities;
	zone->entities = entry;

	zone->stats.active_entities += 1;
	zone->stats.active_descriptors += desc_count;
	zone->stats.active_extents += extent_count;
	zone->stats.active_bytes += bytes;
	zone->stats.mount_count += 1;
	zone->stats.mmap_calls += mmap_calls;
	return 0;
}

// Makes the mount of an entity the generation retains current.
//
// A retained entity keeps the descriptors and extent count it was mounted
// with, since its mount is reused without remapping. Returns 0, or the
// negative errno refusing the generation.
static int
dp_vmap_carry(
	const struct dp_vmap_pass *pass,
	const struct dp_vmap_entity_info *info,
	struct dp_vmap_entity *entry
) {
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
	entry->state = DP_VMAP_ENTITY_CURRENT;
	pass->zone->stats.cache_hit_count += 1;
	return 0;
}

// Carries the mount of an entity that links multi-extent descriptors into
// the generation, mounting the entity when the generation adds it.
static int
dp_vmap_sync_entity(
	const struct dp_vmap_pass *pass, const struct dp_vmap_entity_info *info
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
	struct dp_vmap_entity *entry = dp_vmap_find(pass->zone, info->entity);
	if (entry == NULL) {
		return dp_vmap_mount(pass, info);
	}
	return dp_vmap_carry(pass, info, entry);
}

// Syncs every object and module of a generation in registry order,
// stopping at the first refusal.
static int
dp_vmap_visit_gen(
	const struct dp_vmap_pass *pass, struct cp_config_gen *config_gen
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
		int rc = dp_vmap_sync_entity(pass, &info);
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
		int rc = dp_vmap_sync_entity(pass, &info);
		if (rc != 0) {
			return rc;
		}
	}
	return 0;
}

// Releases the mounts the pass in progress made and makes the mounts of
// the accepted generation current again.
static void
dp_vmap_unwind(struct dp_vmap_zone *zone) {
	struct dp_vmap_entity **link = &zone->entities;
	while (*link != NULL) {
		struct dp_vmap_entity *entry = *link;
		if (entry->state != DP_VMAP_ENTITY_NEW) {
			if (entry->state == DP_VMAP_ENTITY_OLD) {
				entry->state = DP_VMAP_ENTITY_CURRENT;
			}
			link = &entry->next;
			continue;
		}
		*link = entry->next;
		dp_vmap_deactivate(zone, entry);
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
	// may stay active until the generation is accepted, and a pass that
	// meets each entity once both carries and mounts.
	for (struct dp_vmap_entity *entry = zone ? zone->entities : NULL;
	     entry != NULL;
	     entry = entry->next) {
		if (entry->state != DP_VMAP_ENTITY_RETIRED) {
			entry->state = DP_VMAP_ENTITY_OLD;
		}
	}
	int rc = dp_vmap_visit_gen(&pass, config_gen);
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
		if (entry->state == DP_VMAP_ENTITY_NEW) {
			entry->state = DP_VMAP_ENTITY_CURRENT;
		}
		if (entry->state != DP_VMAP_ENTITY_OLD) {
			continue;
		}
		entry->state = DP_VMAP_ENTITY_RETIRED;
		entry->retired_at_gen = config_gen->gen;
		dp_vmap_deactivate(zone, entry);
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
	void **base,
	uint64_t *bytes
) {
	*base = NULL;
	*bytes = 0;
	if (desc == NULL || desc->elem_len == 0) {
		return 0;
	}
	if (desc->extent_count == 1) {
		const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
		if (extents == NULL) {
			return -EINVAL;
		}
		*base = ADDR_OF(&extents[0].block);
		*bytes = extents[0].bytes;
		return 0;
	}

	// Only an entity the generation carries binds the descriptor: one the
	// generation drops may have handed it over or freed it for reuse.
	struct dp_vmap_binding found = {0};
	pthread_mutex_lock(&vmap_lock);
	struct dp_vmap_zone *zone = dp_vmap_find_zone(dp_config);
	for (struct dp_vmap_entity *entry = zone ? zone->entities : NULL;
	     entry != NULL && found.vbase == NULL;
	     entry = entry->next) {
		const bool serves = entry->state == DP_VMAP_ENTITY_CURRENT ||
				    entry->state == DP_VMAP_ENTITY_NEW;
		for (uint64_t idx = 0; serves && idx < entry->desc_count;
		     ++idx) {
			if (entry->bindings[idx].desc == desc) {
				found = entry->bindings[idx];
				break;
			}
		}
	}
	pthread_mutex_unlock(&vmap_lock);

	if (found.vbase == NULL) {
		return -EINVAL;
	}
	*base = found.vbase;
	*bytes = found.bytes;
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
		if (entry->state != DP_VMAP_ENTITY_RETIRED ||
		    entry->retired_at_gen > quiescent_gen) {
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
