#pragma once

#include <stdint.h>

#include "lib/controlplane/config/cp_object.h"
#include "lib/statemap/fwtable.h"

// Shared-memory object type under which session tables are registered. A
// table is conventionally named after the service built over it; the distinct
// type keeps the two registry entries apart.
#define L3B_SESSION_TABLE_OBJECT_TYPE "l3b_session_table"

/*
 * A session table: a layered statemap table pinning client flows to real
 * servers (see lib/l3state).
 *
 * The cp_object header carries the (type, name) identity and the generation
 * accounting. The table is an object in its own right, outliving the virtual
 * services built over it; each of them holds the relative pointer through
 * which the dataplane reaches it.
 */
struct l3b_session_table_object {
	struct cp_object cp_object;
	fwtable_t table;
	// Each worker owns one position across all links and replacements.
	uint64_t *worker_cursors;
	uint16_t worker_count;
	uint32_t retirement;
};
