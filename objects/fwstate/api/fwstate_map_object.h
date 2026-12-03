#pragma once

#include "lib/fwstate/stash.h"
#include "lib/statemap/fwtable.h"

// A module's link to one linked map object for one worker: the object's
// state table and the worker's stash. A family without a linked object has
// a NULL table and an empty stash.
struct fwstate_map_link {
	fwtable_t *table;
	struct fwstate_stash_link stash;
};
