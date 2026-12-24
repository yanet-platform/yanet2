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
	const struct cp_object *cp_object,
	uint64_t worker_idx,
	struct fwstate_map_link *link
) {
	if (cp_object == NULL) {
		link->table = NULL;
		fwstate_stash_link_set(&link->stash, NULL, 0);
		return;
	}
	struct fwstate_map_v4_object *self = container_of(
		cp_object, struct fwstate_map_v4_object, cp_object
	);
	link->table = &self->table;
	map_stash_link(&self->stash, worker_idx, &link->stash);
}

void
fwstate_map_v6_object_link(
	const struct cp_object *cp_object,
	uint64_t worker_idx,
	struct fwstate_map_link *link
) {
	if (cp_object == NULL) {
		link->table = NULL;
		fwstate_stash_link_set(&link->stash, NULL, 0);
		return;
	}
	struct fwstate_map_v6_object *self = container_of(
		cp_object, struct fwstate_map_v6_object, cp_object
	);
	link->table = &self->table;
	map_stash_link(&self->stash, worker_idx, &link->stash);
}

void
fwstate_map_nat64_object_link(
	const struct cp_object *cp_object,
	uint64_t worker_idx,
	struct fwstate_map_link *lan,
	struct fwstate_map_link *wan
) {
	if (cp_object == NULL) {
		lan->table = NULL;
		fwstate_stash_link_set(&lan->stash, NULL, 0);
		wan->table = NULL;
		fwstate_stash_link_set(&wan->stash, NULL, 0);
		return;
	}
	struct fwstate_map_nat64_object *self = container_of(
		cp_object, struct fwstate_map_nat64_object, cp_object
	);
	lan->table = &self->lan;
	wan->table = &self->wan;
	map_stash_link(&self->stash, worker_idx, &lan->stash);
	map_stash_link(&self->stash, worker_idx, &wan->stash);
}

// Keep the exact layers acquired by this context.
//
// The live chain can grow and unlink its tail before the context retires.
struct map_prepared {
	fwmap_t **layers;
	size_t count;
};

static void
map_release_ectx(struct object_ectx *ctx, struct cp_object *object) {
	(void)object;
	struct map_prepared *prepared = ctx->abs_object_prepared;
	while (prepared->count != 0) {
		fwmap_release_view(prepared->layers[--prepared->count]);
	}
	free(prepared->layers);
	prepared->layers = NULL;
}

// The pending layer already links to the current chain.
static fwmap_t *
map_candidate(fwtable_t *table) {
	fwmap_t *pending = ADDR_OF(&table->pending);
	return pending != NULL ? pending : ATOMIC_ADDR_OF(&table->head);
}

// The configuration lock keeps both chains stable while we size and
// populate the context's snapshot.
static int
map_commit_tables(
	struct object_ectx *ctx,
	struct cp_object *object,
	fwtable_t *first,
	fwtable_t *second
) {
	fwmap_t *heads[] = {
		map_candidate(first),
		second != NULL ? map_candidate(second) : NULL,
	};
	size_t count = (size_t)fwmap_layer_count(heads[0]) +
		       fwmap_layer_count(heads[1]);
	struct map_prepared *prepared = ctx->abs_object_prepared;
	prepared->count = 0;
	prepared->layers =
		count ? malloc(count * sizeof(*prepared->layers)) : NULL;
	if (count != 0 && prepared->layers == NULL) {
		return -ENOMEM;
	}

	struct agent *owner = ADDR_OF(&object->entity.agent);
	struct dp_config *dp = ADDR_OF(&owner->dp_config);
	for (size_t i = 0; i < 2; ++i) {
		for (fwmap_t *layer = heads[i]; layer != NULL;
		     layer = ATOMIC_ADDR_OF(&layer->next)) {
			int rc = fwmap_acquire_view(dp, layer);
			if (rc != 0) {
				map_release_ectx(ctx, object);
				return rc;
			}
			prepared->layers[prepared->count++] = layer;
		}
	}
	return 0;
}

static int
map_v4_commit(struct object_ectx *ctx, struct cp_object *object) {
	struct fwstate_map_v4_object *map =
		container_of(object, struct fwstate_map_v4_object, cp_object);
	return map_commit_tables(ctx, object, &map->table, NULL);
}

static int
map_v6_commit(struct object_ectx *ctx, struct cp_object *object) {
	struct fwstate_map_v6_object *map =
		container_of(object, struct fwstate_map_v6_object, cp_object);
	return map_commit_tables(ctx, object, &map->table, NULL);
}

static int
map_nat64_commit(struct object_ectx *ctx, struct cp_object *object) {
	struct fwstate_map_nat64_object *map = container_of(
		object, struct fwstate_map_nat64_object, cp_object
	);
	return map_commit_tables(ctx, object, &map->lan, &map->wan);
}

static struct object *
map_object(const char *name, object_commit_ectx_handler commit) {
	struct object *object = calloc(1, sizeof(*object));
	if (object != NULL) {
		strtcpy(object->name, name, sizeof(object->name));
		object->commit_ectx_handler = commit;
		object->release_ectx_handler = map_release_ectx;
		object->prepared_size = sizeof(struct map_prepared);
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
