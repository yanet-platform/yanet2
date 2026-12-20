#pragma once

#include <stddef.h>
#include <stdint.h>

// One contiguous backing block within a virtually stitched buffer.
//
// The block pointer is stored as a self-relative shared-memory offset. For
// multi-extent buffers, both the backing file offset and the byte length must
// be positive multiples of the dataplane's virtual mapping page size.
struct shm_vmap_extent {
	void *block;
	uint64_t bytes;
};

_Static_assert(
	sizeof(struct shm_vmap_extent) == 16,
	"struct shm_vmap_extent size mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_extent, block) == 0,
	"struct shm_vmap_extent.block offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_extent, bytes) == 8,
	"struct shm_vmap_extent.bytes offset mismatch"
);

// Shared-memory descriptor for a virtually contiguous buffer over zero, one, or
// several discontiguous backing blocks.
//
// Both pointer fields store self-relative offsets. An empty descriptor keeps
// no extents. A single-extent one stays unlinked from its owning entity and
// resolves to linear shared memory. A multi-extent one links into the entity,
// and the dataplane reads it through a view mounted away from its extents.
// A self-relative pointer resolves only in a view that keeps its distance to
// its target. Every contiguous view lays a descriptor's extents back to back
// in list order, which keeps the distances within the descriptor, and linear
// memory keeps them only inside one block. Elements therefore hold no
// pointers or owned handles, except a self-relative pointer into the same
// descriptor written through a contiguous view. Other such data belongs in a
// single-block slice, whose one block keeps it valid.
struct shm_vmap_desc {
	struct shm_vmap_desc *next;
	struct shm_vmap_extent *extents;
	uint64_t extent_count;
	uint64_t total_bytes;
	uint64_t elem_len;
};

_Static_assert(
	sizeof(struct shm_vmap_desc) == 40, "struct shm_vmap_desc size mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, next) == 0,
	"struct shm_vmap_desc.next offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, extents) == 8,
	"struct shm_vmap_desc.extents offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, extent_count) == 16,
	"struct shm_vmap_desc.extent_count offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, total_bytes) == 24,
	"struct shm_vmap_desc.total_bytes offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, elem_len) == 32,
	"struct shm_vmap_desc.elem_len offset mismatch"
);
