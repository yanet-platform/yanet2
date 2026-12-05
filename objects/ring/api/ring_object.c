#include <stdint.h>
#include <stdlib.h>

#include "ring_object.h"

#include "common/container_of.h"
#include "common/memory_address.h"
#include "common/strutils.h"

#include "lib/dataplane/object/object.h"

struct ring_worker *
ring_object_worker(const struct cp_object *cp_object, uint64_t worker_idx) {
	const struct ring_object *self =
		container_of(cp_object, struct ring_object, cp_object);

	if (worker_idx >= self->worker_count) {
		return NULL;
	}

	struct ring_worker *workers = ADDR_OF(&self->workers);
	return &workers[worker_idx];
}

struct object *
new_object_ring() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name, RING_OBJECT_TYPE, sizeof(object->name));
	return object;
}
