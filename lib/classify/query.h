/**
 * @file query.h
 * @brief Join and decode helpers for classification results.
 *
 * The helpers combine the per attribute classes of a packet batch into
 * the final classes and resolve them into rule indices. They are packet
 * agnostic: the caller reads the attribute classes with its own
 * lookups, and passes absolute pointers to the join tables and decoder
 * lines embedded in its classifier.
 */

#pragma once

#include <stdint.h>

#include "classify.h"
#include "rule_table.h"

/*
 * Joins the classes of two classifier fields through one value table.
 *
 * A field pair resolves through the table the compiler built over the
 * ruleset, so the caller passes the joint of exactly the two sides the
 * classes came from.
 */
static inline void
classify_joint_lookup(
	const struct value_rows *joint,
	const uint32_t *left_classes,
	const uint32_t *right_classes,
	uint32_t *classes,
	uint32_t count
) {
	// The rows are copied, so the stores into the classes cannot reload
	// them.
	const struct value_rows rows = *joint;
	for (uint32_t idx = 0; idx < count; ++idx) {
		classes[idx] = value_rows_get(
			&rows, left_classes[idx], right_classes[idx]
		);
	}
}

// Resolves the first-match rule indices out of an immutable joint of
// rule rows: one class map read and one cell read per packet.
static inline void
classify_rule_table_lookup(
	const struct rule_rows *joint,
	const uint32_t *left_classes,
	const uint32_t *right_classes,
	uint32_t *rules,
	uint32_t count
) {
	// The rows are copied, so the stores into the rules cannot reload
	// them.
	const struct rule_rows rows = *joint;
	for (uint32_t idx = 0; idx < count; ++idx) {
		rules[idx] = rule_rows_get(
			&rows, left_classes[idx], right_classes[idx]
		);
	}
}

/*
 * Joins one constant class of a classifier field with the classes of
 * another through the row of a value table that holds that class.
 *
 * Some attributes resolve once for a whole execution context — the
 * device attribute of a module, for one — so one side of the join is a
 * single class for the entire batch, and its commit keeps that class's
 * row.
 */
static inline void
classify_row_lookup(
	const uint32_t *row,
	const uint32_t *right_classes,
	uint32_t *classes,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		classes[idx] = row[right_classes[idx]];
	}
}

/*
 * Joins the classes of two classifier fields and resolves the joint
 * classes into rule indices.
 *
 * The joint must be the root join of exactly the two sides the classes
 * came from and the line its decoder. A packet no rule of the
 * projection matches keeps the invalid rule mark.
 */
static inline void
classify_combine(
	const struct value_rows *root_joint,
	const struct vline *rule_map,
	const uint32_t *left_classes,
	const uint32_t *right_classes,
	uint32_t *results,
	uint32_t count
) {
	const struct value_rows rows = *root_joint;
	for (uint32_t idx = 0; idx < count; ++idx) {
		uint32_t cls = value_rows_get(
			&rows, left_classes[idx], right_classes[idx]
		);
		results[idx] = vline_get((struct vline *)rule_map, cls);
	}
}

/*
 * Resolves the final classes into rule indices through a decoder line.
 *
 * A packet no rule of the projection matches keeps the invalid rule
 * mark.
 */
static inline void
classify_resolve(
	const struct vline *rule_map,
	const uint32_t *classes,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		results[idx] =
			vline_get((struct vline *)rule_map, classes[idx]);
	}
}

/*
 * Merges a second decoding into the results, keeping the first match
 * by rule order: each decoder resolves its own projection to the
 * first rule covering the packet, so the global first match is the
 * smaller of the two rule indices. An invalid mark on either side
 * leaves the other untouched.
 */
static inline void
classify_results_min(uint32_t *results, const uint32_t *extra, uint32_t count) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		if (extra[idx] != FILTER_RULE_INVALID &&
		    (results[idx] == FILTER_RULE_INVALID ||
		     extra[idx] < results[idx])) {
			results[idx] = extra[idx];
		}
	}
}

/*
 * Translates the classes of one side into the compacted identifiers
 * of a joint built over coverage classes: uncovered classes read the
 * zero row, which the joint leaves at the empty value.
 */
static inline void
classify_compact_classes(
	const struct vline *compact_map,
	const uint32_t *classes,
	uint32_t *compacted,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		compacted[idx] =
			vline_get((struct vline *)compact_map, classes[idx]);
	}
}
