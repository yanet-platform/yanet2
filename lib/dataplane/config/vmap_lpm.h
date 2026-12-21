#pragma once

/*
 * Resolution of prefix trees and network classifiers for the commit
 * handlers of their owning modules and objects.
 *
 * A tree's pages lie in a virtual slice of the entity that owns it, which
 * the dataplane maps before it commits a generation. A handler resolves
 * each tree once per worker and generation into its prepared buffer, and
 * every lookup walks from the root it keeps.
 */

#include "common/lpm.h"
#include "common/memory_address.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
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
	roots->comb_rows = ADDR_OF(&attr->comb.values);
	int rc = lpm_resolve(entity, &attr->hi, &roots->hi);
	if (rc != 0) {
		return rc;
	}
	return lpm_resolve(entity, &attr->lo, &roots->lo);
}
