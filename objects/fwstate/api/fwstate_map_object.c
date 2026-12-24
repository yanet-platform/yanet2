#include <stdlib.h>

#include "fwstate_map_nat64_object.h"
#include "fwstate_map_v4_object.h"
#include "fwstate_map_v6_object.h"

#include "common/container_of.h"
#include "common/strutils.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/fwstate/stash.h"
#include "lib/statemap/fwmap_view.h"

static struct fwstate_stash_slot *
map_stash_slot(const struct fwstate_stash *stash, uint16_t worker_idx) {
	struct fwstate_stash_slot *slots = ADDR_OF(&stash->slots);
	if (slots == NULL) {
		return NULL;
	}
	return slots + worker_idx;
}

static void
map_stash_link(
	const struct fwstate_stash *stash,
	uint64_t worker_idx,
	struct fwstate_stash_link *link
) {
	if (worker_idx >= stash->worker_count) {
		fwstate_stash_link_set(link, NULL, 0);
		return;
	}
	fwstate_stash_link_set(
		link, map_stash_slot(stash, (uint16_t)worker_idx), stash->size
	);
}

void
fwstate_map_v4_object_link(
	const struct object_ectx *ctx,
	uint64_t worker_idx,
	struct fwstate_map_link *link
) {
	if (ctx == NULL) {
		link->table = NULL;
		fwstate_stash_link_set(&link->stash, NULL, 0);
		return;
	}
	struct fwstate_map_v4_object *self = container_of(
		ctx->abs_cp_object, struct fwstate_map_v4_object, cp_object
	);
	const struct fwstate_map_prepared *prepared = ctx->abs_object_prepared;
	link->table = &prepared->tables[0];
	map_stash_link(&self->stash, worker_idx, &link->stash);
}

void
fwstate_map_v6_object_link(
	const struct object_ectx *ctx,
	uint64_t worker_idx,
	struct fwstate_map_link *link
) {
	if (ctx == NULL) {
		link->table = NULL;
		fwstate_stash_link_set(&link->stash, NULL, 0);
		return;
	}
	struct fwstate_map_v6_object *self = container_of(
		ctx->abs_cp_object, struct fwstate_map_v6_object, cp_object
	);
	const struct fwstate_map_prepared *prepared = ctx->abs_object_prepared;
	link->table = &prepared->tables[0];
	map_stash_link(&self->stash, worker_idx, &link->stash);
}

void
fwstate_map_nat64_object_link(
	const struct object_ectx *ctx,
	uint64_t worker_idx,
	struct fwstate_map_link *lan,
	struct fwstate_map_link *wan
) {
	if (ctx == NULL) {
		lan->table = NULL;
		fwstate_stash_link_set(&lan->stash, NULL, 0);
		wan->table = NULL;
		fwstate_stash_link_set(&wan->stash, NULL, 0);
		return;
	}
	struct fwstate_map_nat64_object *self = container_of(
		ctx->abs_cp_object, struct fwstate_map_nat64_object, cp_object
	);
	const struct fwstate_map_prepared *prepared = ctx->abs_object_prepared;
	lan->table = &prepared->tables[0];
	wan->table = &prepared->tables[1];
	map_stash_link(&self->stash, worker_idx, &lan->stash);
	map_stash_link(&self->stash, worker_idx, &wan->stash);
}

// Release exactly the layers mounted by this context, even after a tail
// has been unlinked or a later rotation has advanced the head.
static void
map_release_ectx(struct object_ectx *ctx, struct cp_object *object) {
	(void)object;
	struct fwstate_map_prepared *prepared = ctx->abs_object_prepared;
	for (size_t idx = 0; idx < 2; ++idx) {
		fwmap_t **layers = prepared->tables[idx].layers;
		if (layers != NULL) {
			for (; *layers != NULL; ++layers) {
				fwmap_release_view(*layers);
			}
		}
	}
	free(prepared->tables[0].layers);
	*prepared = (struct fwstate_map_prepared){0};
}

static int32_t
map_commit_tables(
	struct object_ectx *ctx,
	struct cp_object *object,
	fwtable_t *first,
	fwtable_t *second,
	const uint64_t *generation
) {
	struct fwstate_map_prepared *prepared = ctx->abs_object_prepared;
	fwtable_t *tables[] = {first, second};
	size_t count = second == NULL ? 1 : 2;
	if (second != NULL &&
	    (first->pending == NULL) != (second->pending == NULL)) {
		return -EINVAL;
	}
	fwmap_t *heads[2];
	size_t slots = count;
	for (size_t idx = 0; idx < count; ++idx) {
		fwtable_t *table = tables[idx];
		heads[idx] = table->pending == NULL ? ADDR_OF(&table->head)
						    : ADDR_OF(&table->pending);
		for (fwmap_t *layer = heads[idx]; layer != NULL;
		     layer = ADDR_OF(&layer->next)) {
			++slots;
		}
	}

	// The zero terminator also bounds the unwind of a partial mount.
	fwmap_t **cursor = calloc(slots, sizeof(*cursor));
	if (cursor == NULL) {
		return -ENOMEM;
	}
	struct agent *owner = ADDR_OF(&object->entity.agent);
	struct dp_config *dp = ADDR_OF(&owner->dp_config);
	uint64_t activate_at = *generation;
	if (first->pending != NULL) {
		// The two NAT64 heads share a single seqlock publication.
		activate_at += second == NULL ? 1 : 2;
	}
	for (size_t idx = 0; idx < count; ++idx) {
		prepared->tables[idx] = (fwtable_view_t){
			.layers = cursor,
			.generation = generation,
			.activate_at = activate_at,
		};
		for (fwmap_t *layer = heads[idx]; layer != NULL;
		     layer = ADDR_OF(&layer->next)) {
			int32_t rc = fwmap_acquire_view(dp, layer);
			if (rc != 0) {
				map_release_ectx(ctx, object);
				return rc;
			}
			*cursor++ = layer;
		}
		++cursor;
	}
	return 0;
}

static int
map_v4_commit(struct object_ectx *ctx, struct cp_object *object) {
	struct fwstate_map_v4_object *map =
		container_of(object, struct fwstate_map_v4_object, cp_object);
	return map_commit_tables(
		ctx, object, &map->table, NULL, &map->generation
	);
}

static int
map_v6_commit(struct object_ectx *ctx, struct cp_object *object) {
	struct fwstate_map_v6_object *map =
		container_of(object, struct fwstate_map_v6_object, cp_object);
	return map_commit_tables(
		ctx, object, &map->table, NULL, &map->generation
	);
}

static int
map_nat64_commit(struct object_ectx *ctx, struct cp_object *object) {
	struct fwstate_map_nat64_object *map = container_of(
		object, struct fwstate_map_nat64_object, cp_object
	);
	return map_commit_tables(
		ctx, object, &map->lan, &map->wan, &map->generation
	);
}

static struct object *
map_object(const char *name, object_commit_ectx_handler commit) {
	struct object *object = calloc(1, sizeof(*object));
	if (object != NULL) {
		strtcpy(object->name, name, sizeof(object->name));
		object->commit_ectx_handler = commit;
		object->release_ectx_handler = map_release_ectx;
		object->prepared_size = sizeof(struct fwstate_map_prepared);
	}
	return object;
}

struct object *
new_object_fwstate_map_v4(void) {
	return map_object(FWSTATE_MAP_V4_OBJECT_TYPE, map_v4_commit);
}

struct object *
new_object_nat64state_map(void) {
	return map_object(FWSTATE_MAP_NAT64_OBJECT_TYPE, map_nat64_commit);
}

struct object *
new_object_fwstate_map_v6(void) {
	return map_object(FWSTATE_MAP_V6_OBJECT_TYPE, map_v6_commit);
}
