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

#include <stdbool.h>
#include <stdint.h>

#include "classify.h"
#include "rule_table.h"

// Keep the entry encoded until the packet needs a terminal rule or
// a continuation row. Only a terminal writes the result.
static inline uint32_t
classify_tree_start(const struct rule_rows *tree, uint32_t root) {
	return tree->classes[root];
}

static inline bool
classify_tree_terminal(uint32_t decision, uint32_t *rule) {
	const uint32_t terminal = UINT32_C(1) << 31;
	if (!(decision & terminal)) {
		return false;
	}
	*rule = decision == CLASSIFY_RULE_INVALID ? decision
						  : decision & ~terminal;
	return true;
}

// A nonterminal entry of a three-stage root can bypass the child.
// Check for a terminal first, since rule numbers also use bit 30.
#define CLASSIFY_TREE_SKIP_CHILD (UINT32_C(1) << 30)

static inline bool
classify_tree_bypass(uint32_t decision) {
	return decision & CLASSIFY_TREE_SKIP_CHILD;
}

static inline uint32_t
classify_tree_leaf_row(uint32_t decision) {
	return decision & ~CLASSIFY_TREE_SKIP_CHILD;
}

static inline uint32_t
classify_tree_advance(
	const struct rule_rows *tree, uint32_t row, uint32_t child
) {
	return value_rows_get(&tree->rows, row, child);
}

// Only bounded rows carry a final cell with their earliest winner.
static inline uint32_t
classify_tree_bound(const struct rule_rows *tree, uint32_t row) {
	return value_rows_get(&tree->rows, row, tree->rows.h_dim - 1);
}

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
