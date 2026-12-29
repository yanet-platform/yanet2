#pragma once

/*
 * Immutable table of first-match rules or classification decisions.
 *
 * The class map and its distinct continuation rows share a single
 * virtual slice. An ordinary map selects a row by its compact number.
 * A tree map can also hold a terminal result or bypass an intermediate
 * stage. Check for a terminal before interpreting the bypass bit since
 * a rule number may contain that bit too.
 */

#include <stdint.h>

#include "common/memory.h"
#include "common/shm_vmap.h"
#include "common/value.h"

struct rule_table {
	struct memory_context *memory_context;
	// The original left class space the map is indexed by.
	uint32_t v_dim;
	uint32_t h_dim;
	// The compact classes, a stored row for each.
	uint32_t class_count;
	// One entry per original left class, then the stored rows.
	//
	// A final row contains rule numbers. An intermediate row contains
	// terminal results or leaf row numbers. Bounded rows append the
	// earliest possible winner to the right class entries.
	struct shm_vmap_desc cells;
};

/*
 * The class map of a rule table and its rows, both in the slice the table's
 * owner has mounted.
 *
 * A zeroed table has no classes and no base, which a reader must not
 * read.
 */
struct rule_rows {
	const uint32_t *classes;
	struct value_rows rows;
};

// For an untagged map, returns the rule of a left and a right class.
static inline uint32_t
rule_rows_get(const struct rule_rows *rows, uint32_t v_idx, uint32_t h_idx) {
	return value_rows_get(&rows->rows, rows->classes[v_idx], h_idx);
}
