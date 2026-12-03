#pragma once

/*
 * D01 allocation identity types (Publisher direction).
 *
 * This header intentionally carries ONLY the reference type embedded by
 * value into published objects. The resolution machinery
 * (l3b_layout_guards, l3b_allocation_resolve_guarded, pool geometry) lives
 * in the Publisher direction; do not extend this file locally — reconcile
 * with the Publisher copy on integration.
 *
 * A reference names one exact allocation: the (location, identity) pair
 * pins a block inside a pool. A reused location with a different identity
 * must not satisfy an old ref, which is what makes the reference safe to
 * hold across a separately mapped dataplane segment: it is resolved under
 * the generation guard for the whole read, never dereferenced as a raw
 * control-plane address.
 */

#include <stdint.h>

struct l3b_allocation_ref {
	uint64_t location;
	uint64_t identity;
};

/* The identity is immutable from publication through the last release. */
struct l3b_allocation_header {
	uint64_t identity;
};

_Static_assert(sizeof(struct l3b_allocation_ref) == 16, "l3b reference size");
_Static_assert(
	sizeof(struct l3b_allocation_header) == 8, "l3b allocation header size"
);
