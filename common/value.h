#pragma once

/*
 * Rectangular value table: a cell for each pair of a row and a column.
 *
 * The cells lie row after row in one virtual slice of the entity that owns
 * the table: v_dim rows of h_dim cells, none holding a pointer. A commit
 * resolves the slice once per worker and generation into the table's rows,
 * and a lookup reads the cell at v_idx * h_dim + h_idx from their base.
 */

#include <stdint.h>

#include "memory.h"
#include "memory_address.h"
#include "shm_vmap.h"

struct value_table {
	struct memory_context *memory_context;
	uint32_t v_dim;
	uint32_t h_dim;
	// The v_dim * h_dim cells, row after row. A table whose entity has no
	// agent keeps them in one block.
	struct shm_vmap_desc values;
};

/*
 * The cells of a table at the base its commit resolved, with the length of
 * its rows.
 *
 * A zeroed table has no base, which a reader must not read.
 */
struct value_rows {
	const uint32_t *base;
	uint32_t h_dim;
};

// Returns the first cell of a row.
static inline const uint32_t *
value_rows_row(const struct value_rows *rows, uint32_t v_idx) {
	return rows->base + (uint64_t)v_idx * rows->h_dim;
}

// Returns the cell of a row and a column.
static inline uint32_t
value_rows_get(const struct value_rows *rows, uint32_t v_idx, uint32_t h_idx) {
	return rows->base[(uint64_t)v_idx * rows->h_dim + h_idx];
}

/*
 * The rows of an IPv4 and an IPv6 table, their bases side by side and
 * then their row lengths. Two value_rows would leave 8 bytes of padding,
 * which a prepared buffer of a 64-byte block cannot spare.
 */
struct value_rows_pair {
	const uint32_t *base4;
	const uint32_t *base6;
	uint32_t h_dim4;
	uint32_t h_dim6;
};

// Returns the pair of the rows of an IPv4 and an IPv6 table.
static inline struct value_rows_pair
value_rows_pair_of(struct value_rows rows4, struct value_rows rows6) {
	return (struct value_rows_pair){
		.base4 = rows4.base,
		.base6 = rows6.base,
		.h_dim4 = rows4.h_dim,
		.h_dim6 = rows6.h_dim,
	};
}

// Returns the rows of the IPv4 table of a pair.
static inline struct value_rows
value_rows_pair_ip4(const struct value_rows_pair *pair) {
	return (struct value_rows){.base = pair->base4, .h_dim = pair->h_dim4};
}

// Returns the rows of the IPv6 table of a pair.
static inline struct value_rows
value_rows_pair_ip6(const struct value_rows_pair *pair) {
	return (struct value_rows){.base = pair->base6, .h_dim = pair->h_dim6};
}

/*
 * Single-dimensional value line: a value_table of one row, with the
 * values kept in one contiguous memory chunk.
 */
struct vline {
	struct memory_context *memory_context;
	uint32_t size;
	uint32_t *values;
};

static inline uint32_t
vline_get(struct vline *vline, uint32_t idx) {
	// The control plane writes the values before it publishes the line
	// and frees them only once no generation holds it, so on the query
	// path they are never NULL.
	uint32_t *values = ADDR_OF_NONNULL(&vline->values);
	return values[idx];
}
