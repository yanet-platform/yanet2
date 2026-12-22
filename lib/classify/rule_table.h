#pragma once

/*
 * Immutable joint of first-match rule rows over deduplicated left
 * classes: the builder joins the rule projection, interns every
 * distinct row as one compact class, and hands out the map from the
 * original left class space to the compact class list.
 *
 * A value_table holds a cell for every pair of classes. This one holds
 * only the distinct rows. The final join writes it once and it is only
 * read afterwards, so the duplicate left classes - the distinctions
 * shadowed by earlier rules - cost nothing but a map slot.
 *
 * The map and the rows after it lie in one virtual slice of the entity that
 * owns the table, none holding a pointer. The mount of the entity gives the
 * slice its address, the base of the map, and the rows start v_dim cells
 * after it. A lookup reads the compact class of its left class, then the cell
 * at compact * h_dim + h_idx from the first row.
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
	// The class map, then the rows.
	//
	// The first v_dim cells resolve the original left class of the packet
	// to its compact class - the interned row it shares with every class
	// of an equal first-match row. The class_count * h_dim cells after
	// them are the rules of the compact class rows, row after row, each
	// spanning the whole right class space.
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

// Returns the rule of an original left class and a right class.
static inline uint32_t
rule_rows_get(const struct rule_rows *rows, uint32_t v_idx, uint32_t h_idx) {
	return value_rows_get(&rows->rows, rows->classes[v_idx], h_idx);
}
