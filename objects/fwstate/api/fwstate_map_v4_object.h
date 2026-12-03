#pragma once

#include <stdint.h>

#include "lib/controlplane/config/cp_object.h"

#include "lib/fwstate/stash.h"

#include "fwstate_map_object.h"
#include "lib/statemap/fwtable.h"

#define FWSTATE_MAP_V4_OBJECT_TYPE "fwstate_map_v4"

// Owns a single IPv4 fwtable plus its layer chain as an independent
// shared-memory cp_object, registered under
// ("fwstate_map_v4", name). Module configs (fwstate, acl) reference the
// table via cp_module_link_object and resolve it at ectx build time.
struct fwstate_map_v4_object {
	struct cp_object cp_object;

	fwtable_t table;

	// Bumped on every layer insert and stale-layer trim, so a reader
	// batching over the table can detect that the chain it is walking
	// changed under it.
	uint64_t generation;

	// Per-worker sync records ACL appends and fwstate consumes, created
	// once with the map and freed with the object.
	struct fwstate_stash stash;
};

// Link a map object's table and one worker's stash for a module's
// execution context. A NULL cp_object links neither; the stash stays empty
// when the object has no stash or worker_idx is outside its workers.
void
fwstate_map_v4_object_link(
	const struct cp_object *cp_object,
	uint64_t worker_idx,
	struct fwstate_map_link *link
);
