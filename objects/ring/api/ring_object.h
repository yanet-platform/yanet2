#pragma once

#include <stdint.h>

#include "lib/controlplane/config/cp_object.h"

#include "common/ring.h"

#define RING_OBJECT_TYPE "ring"

struct cp_object;

// A named ring object in shared memory, of type "ring".
//
// It holds one ring per dataplane worker: the metadata and the data area.
// A module config can link the ring by name, and the link keeps the ring
// from being deleted.
struct ring_object {
	struct cp_object cp_object;

	// Number of per-worker rings, equal to the dataplane's worker count.
	//
	// Creation fails when the dataplane has UINT16_MAX workers or more.
	uint16_t worker_count;
	// Size of each worker's data area in bytes, fixed at creation.
	//
	// It is a power of two. It is at least the record frame size and at
	// most the allocator's largest block.
	uint32_t capacity;
	// Number of records a writer commits before it publishes them itself.
	//
	// It is the same for every worker and is fixed at creation.
	uint32_t publish_batch;

	struct ring_worker *workers;
};

// Metadata of one worker's ring.
//
// It finds the entry in the aligned array, so the caller does not compute
// the entry address itself. Returns NULL when the index is past the last
// worker. A caller can list all rings by asking for index 0, 1, 2, and so
// on until it gets NULL. The layout of the returned struct depends on
// YANET_CACHE_LINE_SIZE, so only code built with the same value as this
// archive may read its fields.
struct ring_worker *
ring_object_worker(const struct cp_object *cp_object, uint64_t worker_idx);
