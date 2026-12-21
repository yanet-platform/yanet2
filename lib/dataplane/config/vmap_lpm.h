#pragma once

/*
 * Resolution of prefix trees, value tables, rule tables and network
 * classifiers for the commit handlers of their owning modules and objects.
 *
 * A tree's pages and a table's cells lie in a virtual slice of the entity
 * that owns it, which the dataplane maps before it commits a generation. A
 * handler resolves each tree and table once per worker and generation into
 * its prepared buffer, and every lookup reads from the base it keeps.
 */

#include "common/lpm.h"
#include "common/memory_address.h"
#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/rule_table.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_entity.h"
#include "lib/dataplane/config/vmap.h"

#include <errno.h>

/*
 * Resolves the first page of a tree its entity owns: the root of its first
 * tree and the base every lookup counts child pages from, a further root's
 * included.
 *
 * A zeroed tree resolves to no base, which a reader must not walk. Returns
 * zero, or the negative errno that refuses the generation: the resolve's,
 * or -EINVAL with no base when the tree's pages overrun the view.
 */
static inline int
lpm_resolve(
	const struct cp_entity *entity,
	const struct lpm *lpm,
	const struct lpm_page **base
) {
	struct agent *agent = ADDR_OF(&entity->agent);
	void *view = NULL;
	uint64_t bytes = 0;
	int rc = dp_vmap_resolve(
		ADDR_OF(&agent->dp_config), &lpm->pages, &view, &bytes
	);
	if (rc == 0 && lpm->pages.elem_len > bytes / sizeof(struct lpm_page)) {
		rc = -EINVAL;
		view = NULL;
	}
	*base = (const struct lpm_page *)view;
	return rc;
}

/*
 * Resolves the cells of a table its entity owns, row_count rows of h_dim
 * cells in one virtual slice, into the base of its cells and the length of
 * its rows.
 *
 * A zeroed slice resolves to no base. Returns zero, or the negative errno
 * that refuses the generation: the resolve's, or -EINVAL with no base when
 * the slice's cells are not the rows' or overrun the view.
 */
static inline int
table_rows_resolve(
	const struct cp_entity *entity,
	const struct shm_vmap_desc *cells,
	uint32_t row_count,
	uint32_t h_dim,
	struct value_rows *rows
) {
	struct agent *agent = ADDR_OF(&entity->agent);
	void *base = NULL;
	uint64_t bytes = 0;
	int rc = dp_vmap_resolve(
		ADDR_OF(&agent->dp_config), cells, &base, &bytes
	);
	const uint64_t count = (uint64_t)row_count * h_dim;
	if (rc == 0 &&
	    (cells->elem_len != count || count > bytes / sizeof(uint32_t))) {
		rc = -EINVAL;
		base = NULL;
	}
	rows->base = (const uint32_t *)base;
	rows->h_dim = h_dim;
	return rc;
}

/*
 * Resolves the rows of a value table its entity owns into the base of its
 * cells and the length of its rows.
 *
 * A zeroed table resolves to no base, which a reader must not read. Returns
 * zero, or the negative errno that refuses the generation: the resolve's,
 * or -EINVAL with no base when the table's cells are not its dimensions'
 * or overrun the view.
 */
static inline int
value_rows_resolve(
	const struct cp_entity *entity,
	const struct value_table *table,
	struct value_rows *rows
) {
	return table_rows_resolve(
		entity, &table->values, table->v_dim, table->h_dim, rows
	);
}

/*
 * Resolves a rule table its entity owns into its class map and the base
 * and the length of its rows, a row for each compact class.
 *
 * A zeroed table resolves to no classes and no base, which a reader must
 * not read. Returns zero, or the negative errno that refuses the
 * generation: the resolve's, or -EINVAL with no base when the table's
 * cells are not its rows' or overrun the view.
 */
static inline int
rule_rows_resolve(
	const struct cp_entity *entity,
	const struct rule_table *table,
	struct rule_rows *rows
) {
	rows->classes = ADDR_OF(&table->class_map.values);
	return table_rows_resolve(
		entity,
		&table->rows,
		table->class_count,
		table->h_dim,
		&rows->rows
	);
}

// Resolves the root of an IPv4 classifier its entity owns, as the tree's.
static inline int
classify_net4_resolve(
	const struct cp_entity *entity,
	const struct classify_attr_net4 *attr,
	struct classify_net4_root *root
) {
	return lpm_resolve(entity, &attr->lpm, &root->lpm);
}

/*
 * Resolves the roots of an IPv6 classifier its entity owns: the root of
 * each half and the rows of its join table.
 */
static inline int
classify_net6_resolve(
	const struct cp_entity *entity,
	const struct classify_attr_net6 *attr,
	struct classify_net6_roots *roots
) {
	int rc = value_rows_resolve(entity, &attr->comb, &roots->comb);
	if (rc != 0) {
		return rc;
	}
	rc = lpm_resolve(entity, &attr->hi, &roots->hi);
	if (rc != 0) {
		return rc;
	}
	return lpm_resolve(entity, &attr->lo, &roots->lo);
}
