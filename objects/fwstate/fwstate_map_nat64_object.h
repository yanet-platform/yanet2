#pragma once

#include <stdint.h>

#include "lib/controlplane/config/cp_object.h"

#include "lib/fwstate/nat64state.h"
#include "lib/fwstate/stash.h"

#include "fwstate_map_object.h"
#include "lib/statemap/fwtable.h"

#define FWSTATE_MAP_NAT64_OBJECT_TYPE "nat64state_map"

// Owns the session tables of exactly one stateful NAT64 instance as an
// independent shared-memory cp_object, registered under
// ("nat64state_map", name): the lan fwtable keyed by the original IPv6
// flow and the wan fwtable keyed by the translated IPv4 flow, one layer
// chain each, plus the per-worker sync stash both share. Two instances
// never share one object, so the session keys carry no instance
// discriminator.
//
// The nat64s module config references the object via
// cp_module_link_object and resolves both tables at ectx build time.
struct fwstate_map_nat64_object {
	struct cp_object cp_object;

	fwtable_t lan;
	fwtable_t wan;

	// The object's seqlock: writers bracket every publication — layer
	// inserts and stale-layer trims of either table — with a release
	// increment on each side. A stable state is even; a reader samples
	// before the walk, rejects odd values, and closes with the fenced
	// after-walk sample: the walk is stable exactly when both samples
	// are the same even value.
	uint64_t generation;

	// Per-worker sync records, created once with the map and freed with
	// the object.
	struct fwstate_stash stash;
};

// Link both of the map object's tables and one worker's stash for a
// module's execution context. A NULL cp_object links neither; the stash
// links stay empty when the object has no stash or worker_idx is outside
// its workers.
void
fwstate_map_nat64_object_link(
	const struct cp_object *cp_object,
	uint64_t worker_idx,
	struct fwstate_map_link *lan,
	struct fwstate_map_link *wan
);
