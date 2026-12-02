#include <stdlib.h>

#include "fwstate_map_nat64_object.h"
#include "fwstate_map_v4_object.h"
#include "fwstate_map_v6_object.h"

#include "common/container_of.h"
#include "common/strutils.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/dataplane/object/object.h"
#include "lib/fwstate/stash.h"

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

// --- object factories --------------------------------------------------------

struct object *
new_object_fwstate_map_v4() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name, FWSTATE_MAP_V4_OBJECT_TYPE, sizeof(object->name));
	return object;
}

struct object *
new_object_nat64state_map() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name,
		FWSTATE_MAP_NAT64_OBJECT_TYPE,
		sizeof(object->name));
	return object;
}

struct object *
new_object_fwstate_map_v6() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name, FWSTATE_MAP_V6_OBJECT_TYPE, sizeof(object->name));
	return object;
}
