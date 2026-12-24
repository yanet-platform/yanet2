#pragma once

#include <errno.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "common/memory_address.h"
#include "common/shm_vmap.h"

struct cp_entity;
struct dp_config;
struct dp_vmap_entity;
struct dp_vmap_zone;

// Reports whether a range lies in the attached shared-memory storage.
bool
dp_vmap_in_storage(
	const struct dp_vmap_zone *zone, const void *addr, size_t len
);

// Mount a list whose lifetime is independent of its enclosing entity.
int
dp_vmap_mount_list(
	struct dp_config *dp,
	struct shm_vmap_list *list,
	struct dp_vmap_entity **reservation
);

// Release only after the last reader of this list has left.
void
dp_vmap_release_list(
	struct shm_vmap_list *list, struct dp_vmap_entity **reservation
);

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

// Give every slice of an item its address, before the first item commit.
//
// A slice of one block is read where it lies and takes no system call. The
// others share one reservation, for which the instance needs attached
// storage. On error every address is null, no reservation survives and the
// negative errno refuses the item.
int
dp_vmap_mount(struct dp_config *dp, struct cp_entity *entity);

// Take the addresses back and unmap the whole reservation, after the last
// item release.
//
// It walks the item's slices in shared memory, which the control plane frees
// only once no execution context holds the item.
void
dp_vmap_release(struct cp_entity *entity);

// Check that a slice of a mounted item holds its elements, of the given size.
//
// An empty slice passes. Returns -EINVAL for elements that overrun the
// extents, and for a slice without an address, which its item does not list.
static inline int
dp_vmap_check(const struct shm_vmap_desc *desc, uint64_t elem_size) {
	if (desc->elem_len == 0) {
		return 0;
	}
	if (desc->abs_view == NULL) {
		return -EINVAL;
	}
	// The mount gives an address only after it checked the extent table.
	const struct shm_vmap_extent *extents = ADDR_OF(&desc->extents);
	uint64_t bytes = 0;
	for (uint64_t idx = 0; idx < extents[0].extent_count; ++idx) {
		bytes += extents[idx].bytes;
	}
	return desc->elem_len <= bytes / elem_size ? 0 : -EINVAL;
}
