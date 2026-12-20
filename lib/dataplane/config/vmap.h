#pragma once

#include <stddef.h>
#include <stdint.h>

#include "common/shm_vmap.h"

struct cp_config_gen;
struct cp_config_gen_verdict;
struct dp_config;

// Process-local virtual mapping counters for one dataplane instance.
//
// Active counts reflect currently live mounted entities. Mount, hit, mmap,
// munmap, and reap counts increase monotonically over the lifetime of the
// attached storage mapping. A completed mount counts one mapping call for
// its reservation and one for each run of a descriptor's extents that follow
// each other in the backing file. A refused mount counts none.
struct dp_vmap_stats {
	uint64_t active_entities;
	uint64_t retired_entities;
	uint64_t active_descriptors;
	uint64_t active_extents;
	uint64_t active_bytes;
	uint64_t mount_count;
	uint64_t cache_hit_count;
	uint64_t mmap_calls;
	uint64_t munmap_calls;
	uint64_t reap_count;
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

// Unmap all remaining virtual reservations owned by one dataplane instance and
// release its process-local registry state.
//
// Safe to call when no storage was attached. Does not close the backing file
// descriptor.
void
dp_vmap_detach_storage(struct dp_config *dp_config);

// Mount the multi-extent descriptors of the entities a generation adds, or
// refuse the generation.
//
// Carries the mounts of the entities the generation retains and mounts the
// entities it adds, in one walk of its objects and then its modules. Mounts
// are found by entity and mapping identifier, never by descriptor address,
// so a dropped entity's memory, its descriptors included, may return in a
// new entity of the same generation. A retained entity keeps its mount and
// must keep its descriptors and the extent count it declares, which its
// descriptors must hold exactly. Returns 0, or the negative errno of a
// refusal, after which none of the pass's mounts is left and the verdict
// names the first entity of the walk that refused. A mapping the kernel
// refuses, as past its map count limit, refuses with the mapping's errno.
// Runs once per generation under the commit lock, before any module commit
// or worker context preparation, and ends with an acceptance or a refusal.
int
dp_vmap_sync_gen(
	struct dp_config *dp_config,
	struct cp_config_gen *config_gen,
	struct cp_config_gen_verdict *verdict
);

// Release the mounts a successful sync made for a generation that a later
// step of its preparation refused.
//
// The mounts of the previous generation stay as they were.
void
dp_vmap_refuse_gen(struct dp_config *dp_config);

// Retire the entities a synced generation drops once it is accepted.
//
// Their mounts stay mapped until every worker has moved past the
// generation. An object cut from a published generation in place keeps its
// mount active until the next accepted generation retires it.
void
dp_vmap_accept_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
);

// Resolve a shared-memory virtual slice descriptor to a contiguous view in
// the dataplane address space and the bytes the view spans.
//
// Stores NULL and 0 for a NULL or empty descriptor, the linear shared-memory
// address and its extent's bytes for a single-extent descriptor, and the
// pre-mounted contiguous virtual base and the sum of its extents for a
// multi-extent descriptor, which binds to an entity the synced generation
// carries. A reader bounds the elements it reads by those bytes. The mount
// checked every extent of a multi-extent view against the storage, while a
// single extent's address and bytes are taken as written. Returns 0,
// or -EINVAL with NULL and 0 stored for a single-extent descriptor without
// extents or a multi-extent descriptor no carried entity binds. A commit
// handler refuses the generation with it.
int
dp_vmap_resolve(
	struct dp_config *dp_config,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
);

// Release retired virtual reservations once every worker has moved past their
// retirement generation.
//
// Each reaped entity releases its entire tightly packed reservation in one
// unmap.
void
dp_vmap_reap(struct dp_config *dp_config);

// Snapshot process-local virtual mapping counters for one dataplane instance.
//
// Returns 0 on success, or -1 (zeroing the output) when no backing storage is
// attached for the instance.
int
dp_vmap_stats(struct dp_config *dp_config, struct dp_vmap_stats *out);
