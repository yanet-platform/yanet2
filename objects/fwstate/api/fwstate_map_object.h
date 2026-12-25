#pragma once

#include "lib/fwstate/stash.h"
#include "lib/statemap/fwtable.h"

struct object_ectx;

// A NAT64 context mounts both directions as one unit. Firewall contexts
// use only the first table.
struct fwstate_map_prepared {
	fwtable_view_t tables[2];
};

// A module's link to one linked map object for one worker: the object's
// state table and the worker's stash. A family without a linked object has
// a NULL table and an empty stash.
struct fwstate_map_link {
	const fwtable_view_t *table;
	struct fwstate_stash_link stash;
};
