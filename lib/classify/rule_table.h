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
 * The rows lie one after another in one virtual slice of the entity that
 * owns the table, none holding a pointer. A commit resolves the slice and
 * the class map once per worker and generation into the table's rule rows,
 * and a lookup reads the compact class of its left class, then the cell at
 * compact * h_dim + h_idx from their base.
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
	// The original left class of the packet resolved to its compact
	// class - the interned row it shares with every class of an equal
	// first-match row.
	struct vline class_map;
	// The class_count * h_dim cells of the compact class rows, row after
	// row, each spanning the whole right class space.
	struct shm_vmap_desc rows;
	uint32_t class_count;
};

/*
 * The class map and the rows of a rule table at the base its commit
 * resolved.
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
