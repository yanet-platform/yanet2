#pragma once

#include <stddef.h>
#include <stdint.h>

#include "common/shm_vmap.h"

struct cp_entity;
struct dp_config;

// Process-local virtual mapping counters for one dataplane instance.
//
// Active counts reflect currently live mounted entities. Mount, mmap,
// and munmap counts increase monotonically over the lifetime of the
// attached storage mapping. A completed mount counts one mapping call for
// its reservation and one for each run of a descriptor's extents that follow
// each other in the backing file. A refused mount counts none.
struct dp_vmap_stats {
	uint64_t active_entities;
	uint64_t active_descriptors;
	uint64_t active_extents;
	uint64_t active_bytes;
	uint64_t mount_count;
	uint64_t mmap_calls;
	uint64_t munmap_calls;
};

// Register the backing shared-memory file for one dataplane instance and
// publish its virtual mapping page size.
//
// The caller retains ownership of the backing file descriptor and keeps it
// open until after detaching the instance. Returns 0, -EINVAL for invalid
// arguments or storage not aligned to the backing page size, -ENOMEM when
// out of memory, or -EEXIST when the instance already has storage attached.
int
dp_vmap_attach_storage(
	struct dp_config *dp_config,
	int storage_fd,
	void *storage_base,
	uint64_t storage_file_offset,
	size_t storage_size
);

// Detach after all execution contexts have released their mappings.
// The backing file descriptor remains owned by the caller.
void
dp_vmap_detach_storage(struct dp_config *dp_config);

// Mount all multi-extent descriptors before the first item commit.
// On error no reservation survives and the negative errno refuses the item.
int
dp_vmap_mount(struct dp_config *dp, struct cp_entity *entity);

// Unmap the whole reservation after the last item release.
void
dp_vmap_release(struct dp_config *dp, struct cp_entity *entity);

// Resolve an empty or single-extent view directly. A multi-extent view
// must belong to the acquired entity. Its base stays valid until release.
// Returns -EINVAL with a null base and zero bytes for an unbound view.
int
dp_vmap_resolve(
	const struct cp_entity *entity,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
);

// Snapshot process-local virtual mapping counters for one dataplane instance.
//
// Returns 0 on success, or -1 (zeroing the output) when no backing storage is
// attached for the instance.
int
dp_vmap_stats(struct dp_config *dp_config, struct dp_vmap_stats *out);
