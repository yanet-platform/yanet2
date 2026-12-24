#pragma once

/*
 * Readers of prefix trees, value tables, rule tables and network classifiers
 * for the modules and objects that own them.
 *
 * A tree's pages and a table's cells lie in a virtual slice of the entity
 * that owns it. The mount of the entity gives the slice one address, the same
 * for every worker and every generation that holds the entity. The commit
 * handler of the owner checks each tree and table once. A handler then reads
 * the address from the slice, so the readers here cannot fail.
 *
 * An owner may instead keep a copy per execution context, to read all its
 * addresses from one cache line. The resolves here check and store in one
 * call for it.
 */

#include "common/lpm.h"
#include "common/memory_address.h"
#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/rule_table.h"
#include "lib/dataplane/config/vmap.h"

#include <errno.h>

/*
 * Returns the first page of a tree: the root of its first tree and the base
 * every lookup counts child pages from, a further root's included.
 *
 * A zeroed tree has no root, which a reader must not walk.
 */
static inline const struct lpm_page *
lpm_root(const struct lpm *lpm) {
	return (const struct lpm_page *)lpm->pages.abs_view;
}

/*
 * Returns the rows of a value table.
 *
 * A zeroed table has no base, which a reader must not read.
 */
static inline struct value_rows
value_table_rows(const struct value_table *table) {
	return (struct value_rows){
		.base = (const uint32_t *)table->values.abs_view,
		.h_dim = table->h_dim,
	};
}

/*
 * Returns the class map of a rule table and the rows after it, a row for each
 * compact class.
 *
 * A zeroed table has no classes and no base, which a reader must not read.
 */
static inline struct rule_rows
rule_table_rows(const struct rule_table *table) {
	const uint32_t *cells = (const uint32_t *)table->cells.abs_view;
	return (struct rule_rows){
		.classes = cells,
		.rows =
			{
				.base = cells == NULL ? NULL
						      : cells + table->v_dim,
				.h_dim = table->h_dim,
			},
	};
}

// Returns the root of an IPv4 classifier.
static inline struct classify_net4_root
classify_net4_root_of(const struct classify_attr_net4 *attr) {
	return (struct classify_net4_root){.lpm = lpm_root(&attr->lpm)};
}

// Counts the directory entries, including the last partial page of each row.
static inline uint64_t
classify_net6_entries(const struct classify_attr_net6 *attr) {
	uint64_t columns = attr->columns;
	return attr->rows *
	       ((columns + FILTER_NET6_PAGE_SIZE - 1) / FILTER_NET6_PAGE_SIZE);
}

// Returns the word offset of the page pool after the padded directory.
static inline uint64_t
classify_net6_pool_offset(const struct classify_attr_net6 *attr) {
	uint64_t entries = classify_net6_entries(attr);
	uint64_t words = attr->wide_pages ? entries : (entries + 1) / 2;
	return (words + 15) & ~UINT64_C(15);
}

// Returns both interval indexes and the join table of an IPv6 classifier.
static inline struct classify_net6_roots
classify_net6_roots_of(const struct classify_attr_net6 *attr) {
	const uint32_t *cells = (const uint32_t *)attr->comb.words.abs_view;
	struct classify_net6_roots roots = {
		.hi = (const uint32_t *)attr->hi.words.abs_view,
		.lo = (const uint32_t *)attr->lo.words.abs_view,
		.cells = cells,
		.columns = attr->columns,
		.hi_shift = attr->hi_shift,
		.lo_shift = attr->lo_shift,
	};
	if (attr->page_count) {
		roots.pool_offset = classify_net6_pool_offset(attr);
		roots.page_bytes = attr->wide_pages ? 4 : 2;
		roots.class_bytes = attr->wide_classes ? 4 : 2;
	}
	return roots;
}

/*
 * Checks the pages of a tree. A zeroed tree passes.
 *
 * Returns zero, or -EINVAL to refuse the generation when the pages have no
 * address or overrun the slice's extents.
 */
static inline int
lpm_check(const struct lpm *lpm) {
	return dp_vmap_check(&lpm->pages, sizeof(struct lpm_page));
}

/*
 * Checks that the cells of a table are as many as its dimensions give it. A
 * zeroed table passes.
 *
 * Returns zero, or -EINVAL to refuse the generation when the cells are of
 * another count, have no address or overrun the slice's extents.
 */
static inline int
table_cells_check(const struct shm_vmap_desc *cells, uint64_t cell_count) {
	if (cells->elem_len != cell_count) {
		return -EINVAL;
	}
	return dp_vmap_check(cells, sizeof(uint32_t));
}

// Checks the cells of a value table, as of any table.
static inline int
value_table_check(const struct value_table *table) {
	return table_cells_check(
		&table->values, (uint64_t)table->v_dim * table->h_dim
	);
}

// Checks the class map and the rows of a rule table, as the cells of any
// table.
static inline int
rule_table_check(const struct rule_table *table) {
	return table_cells_check(
		&table->cells,
		table->v_dim + (uint64_t)table->class_count * table->h_dim
	);
}

// Checks the tree of an IPv4 classifier.
static inline int
classify_net4_check(const struct classify_attr_net4 *attr) {
	return lpm_check(&attr->lpm);
}

// Checks that the first one or two key bytes fit in the root.
static inline int
classify_net6_index_check(
	const struct classify_net6_array *index, uint8_t shift
) {
	if ((shift != 56 && shift != 48) ||
	    index->words.elem_len < (UINT64_C(1) << (64 - shift))) {
		return -EINVAL;
	}
	return dp_vmap_check(&index->words, sizeof(uint32_t));
}

// Checks both interval indexes and the dimensions of the join table.
// A zeroed classifier passes.
static inline int
classify_net6_check(const struct classify_attr_net6 *attr) {
	if (attr->hi.words.elem_len == 0) {
		if (attr->lo.words.elem_len || attr->comb.words.elem_len ||
		    attr->rows || attr->columns || attr->page_count ||
		    attr->wide_pages || attr->wide_classes || attr->hi_shift ||
		    attr->lo_shift) {
			return -EINVAL;
		}
		return 0;
	}
	if (classify_net6_index_check(&attr->hi, attr->hi_shift) != 0 ||
	    classify_net6_index_check(&attr->lo, attr->lo_shift) != 0 ||
	    (attr->rows == 0) != (attr->columns == 0) ||
	    attr->rows > FILTER_NET6_ROW_MARK ||
	    attr->columns > FILTER_NET6_ROW_MARK) {
		return -EINVAL;
	}
	if (attr->page_count == 0) {
		if (attr->wide_pages || attr->wide_classes) {
			return -EINVAL;
		}
		return table_cells_check(
			&attr->comb.words, (uint64_t)attr->rows * attr->columns
		);
	}
	uint64_t entries = classify_net6_entries(attr);
	if (entries > FILTER_NET6_ROW_MARK || attr->page_count > entries ||
	    attr->wide_pages != (attr->page_count > UINT16_MAX + 1u) ||
	    attr->wide_classes > 1) {
		return -EINVAL;
	}
	uint64_t cells = (uint64_t)attr->page_count * FILTER_NET6_PAGE_SIZE;
	uint64_t words = attr->wide_classes ? cells : cells / 2;
	return table_cells_check(
		&attr->comb.words, classify_net6_pool_offset(attr) + words
	);
}

/*
 * Checks a value table and stores its rows, for an owner that keeps them in
 * the prepared buffer of each execution context.
 *
 * The entity is the table's owner, which holds it mounted. A zeroed table
 * stores no base, which a reader must not read. Returns zero, or -EINVAL to
 * refuse the generation, with no base, as value_table_check does.
 */
static inline int
value_rows_resolve(
	const struct cp_entity *entity,
	const struct value_table *table,
	struct value_rows *rows
) {
	(void)entity;
	int rc = value_table_check(table);
	*rows = rc == 0 ? value_table_rows(table) : (struct value_rows){0};
	return rc;
}

// Checks an IPv4 classifier and stores its root, as value_rows_resolve does
// the rows of a table.
static inline int
classify_net4_resolve(
	const struct cp_entity *entity,
	const struct classify_attr_net4 *attr,
	struct classify_net4_root *root
) {
	(void)entity;
	int rc = classify_net4_check(attr);
	*root = rc == 0 ? classify_net4_root_of(attr)
			: (struct classify_net4_root){0};
	return rc;
}

// Checks an IPv6 classifier and stores the root of each half and the rows of
// its join table, as value_rows_resolve does the rows of a table.
static inline int
classify_net6_resolve(
	const struct cp_entity *entity,
	const struct classify_attr_net6 *attr,
	struct classify_net6_roots *roots
) {
	(void)entity;
	int rc = classify_net6_check(attr);
	*roots = rc == 0 ? classify_net6_roots_of(attr)
			 : (struct classify_net6_roots){0};
	return rc;
}
