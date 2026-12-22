#pragma once

#include <stddef.h>
#include <stdint.h>

#include "memory_block.h"

// One contiguous backing block within a virtually stitched buffer.
//
// The block pointer is stored as a self-relative shared-memory offset. For
// multi-extent buffers, both the backing file offset and the byte length must
// be positive multiples of the dataplane's virtual mapping page size.
struct shm_vmap_extent {
	void *block;
	uint32_t bytes;
	// The number of extents of the whole table in its first entry, zero in
	// the others.
	uint32_t extent_count;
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
_Static_assert(
	offsetof(struct shm_vmap_extent, extent_count) == 12,
	"struct shm_vmap_extent.extent_count offset mismatch"
);
// An extent is one block, and a table of extents is one block too.
_Static_assert(
	MEMORY_BLOCK_ALLOCATOR_MAX_SIZE <= UINT32_MAX,
	"struct shm_vmap_extent.bytes cannot hold the largest block"
);
_Static_assert(
	MEMORY_BLOCK_ALLOCATOR_MAX_SIZE / sizeof(struct shm_vmap_extent) <=
		UINT32_MAX,
	"struct shm_vmap_extent.extent_count cannot count a full extent table"
);

// Shared-memory descriptor for a virtually contiguous buffer over zero, one, or
// several discontiguous backing blocks.
//
// The pointer fields but the last store self-relative offsets. An empty
// descriptor keeps no extent table and links to nothing. Any other finds the
// number of its extents in the table's first entry and links into the list of
// its configuration item. While an execution context holds the item, the
// dataplane keeps the address of the first element in the descriptor: in
// linear shared memory for a single extent, and in a view mounted away from
// the extents for several.
//
// A self-relative pointer resolves only in a view that keeps its distance to
// its target. Every contiguous view lays a descriptor's extents back to back
// in list order, which keeps the distances within the descriptor, and linear
// memory keeps them only inside one block. Elements therefore hold no
// pointers or owned handles, except a self-relative pointer into the same
// descriptor written through a contiguous view. Other such data belongs in a
// single-block slice, whose one block keeps it valid.
struct shm_vmap_desc {
	struct shm_vmap_desc *next;
	// The word that points at this descriptor, in the list or in the
	// descriptor before it. Null while the descriptor is unlinked.
	struct shm_vmap_desc **back;
	struct shm_vmap_extent *extents;
	uint64_t elem_len;
	// The dataplane's address of the first element. Null while the item is
	// unmounted, and for an empty descriptor. The control plane never
	// follows it.
	void *abs_view;
};

_Static_assert(
	sizeof(struct shm_vmap_desc) == 40, "struct shm_vmap_desc size mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, next) == 0,
	"struct shm_vmap_desc.next offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, back) == 8,
	"struct shm_vmap_desc.back offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, extents) == 16,
	"struct shm_vmap_desc.extents offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, elem_len) == 24,
	"struct shm_vmap_desc.elem_len offset mismatch"
);
_Static_assert(
	offsetof(struct shm_vmap_desc, abs_view) == 32,
	"struct shm_vmap_desc.abs_view offset mismatch"
);

// The non-empty slices of one configuration item, which holds the list.
//
// The page size is the one the dataplane maps extents at, copied when the item
// is initialized, and zero when it maps none.
struct shm_vmap_list {
	struct shm_vmap_desc *first;
	uint64_t page_size;
};

_Static_assert(
	sizeof(struct shm_vmap_list) == 16, "struct shm_vmap_list size mismatch"
);
