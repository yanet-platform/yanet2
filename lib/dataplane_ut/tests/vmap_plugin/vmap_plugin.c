// Dataplane fixture plugin exercising dp_vmap across the plugin boundary.
//
// Exports an object type named vmap_probe so nativetest can verify
// multi-extent mounting, straddling reads and writes, tight packing, the
// bytes each view spans, one mount shared by all workers, self-relative
// pointers within a slice, mount reuse, batched release, and
// recycled-address remounts.

#include <errno.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "common/memory_address.h"
#include "common/strutils.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "vmap_probe.h"

static uint64_t
vmap_probe_verify_buffer(
	const uint8_t *bytes,
	uint64_t elem_len,
	uint64_t elem_size,
	uint64_t seed
) {
	if (elem_len == 0 || elem_size == 0) {
		return 0;
	}
	if (bytes == NULL) {
		return elem_len * elem_size;
	}
	uint64_t mismatches = 0;
	for (uint64_t elem_idx = 0; elem_idx < elem_len; ++elem_idx) {
		const uint8_t *elem = bytes + elem_idx * elem_size;
		for (uint64_t byte_idx = 0; byte_idx < elem_size; ++byte_idx) {
			uint8_t want = vmap_probe_expected_byte(
				seed, elem_idx, byte_idx
			);
			if (elem[byte_idx] != want) {
				mismatches += 1;
			}
		}
	}
	return mismatches;
}

static void
vmap_probe_xor_buffer(uint8_t *bytes, uint64_t total_bytes) {
	for (uint64_t idx = 0; idx < total_bytes; ++idx) {
		bytes[idx] ^= VMAP_PROBE_XOR_MASK;
	}
}

// Reads the value that the self-relative pointer starting a view leads to.
//
// Returns 0, or -ERANGE without reading when the pointer leaves the view.
static int
vmap_probe_follow_pointer(uint8_t *view, uint64_t view_bytes, uint64_t *value) {
	if (view == NULL || view_bytes < sizeof(*value)) {
		return -ERANGE;
	}
	uint64_t **slot = (uint64_t **)view;
	const uintptr_t start = (uintptr_t)view;
	const uintptr_t target = (uintptr_t)ADDR_OF(slot);
	if (target < start || target - start > view_bytes - sizeof(*value)) {
		return -ERANGE;
	}
	memcpy(value, (const void *)target, sizeof(*value));
	return 0;
}

// Resolves a descriptor of elements of the given size and stores the bytes
// its view spans.
//
// Returns the resolve's refusal, or -EINVAL when the elements overrun the
// view.
static int
vmap_probe_resolve(
	const struct cp_entity *entity,
	const struct shm_vmap_desc *desc,
	uint64_t elem_size,
	void **base,
	uint64_t *bytes
) {
	int rc = dp_vmap_resolve(entity, desc, base, bytes);
	if (rc != 0) {
		return rc;
	}
	if (elem_size != 0 && desc->elem_len > *bytes / elem_size) {
		return -EINVAL;
	}
	return 0;
}

static int
vmap_probe_object_commit_ectx(
	struct object_ectx *object_ectx, struct cp_object *cp_object
) {
	struct vmap_probe_object *obj = (struct vmap_probe_object *)cp_object;
	struct agent *agent = ADDR_OF(&cp_object->entity.agent);
	struct dp_config *dp_config = ADDR_OF(&agent->dp_config);
	const uint64_t elem_size = obj->elem_size;

	// A descriptor the object does not own, or whose elements overrun its
	// view, refuses before anything is written.
	void *primary = NULL;
	void *secondary = NULL;
	void *single = NULL;
	void *empty_desc = NULL;
	uint64_t primary_bytes = 0;
	uint64_t secondary_bytes = 0;
	uint64_t single_bytes = 0;
	uint64_t empty_bytes = 0;
	int rc = vmap_probe_resolve(
		&cp_object->entity,
		&obj->primary,
		elem_size,
		&primary,
		&primary_bytes
	);
	if (rc == 0) {
		rc = vmap_probe_resolve(
			&cp_object->entity,
			&obj->secondary,
			elem_size,
			&secondary,
			&secondary_bytes
		);
	}
	if (rc == 0) {
		rc = vmap_probe_resolve(
			&cp_object->entity,
			&obj->single,
			elem_size,
			&single,
			&single_bytes
		);
	}
	if (rc == 0) {
		rc = vmap_probe_resolve(
			&cp_object->entity,
			&obj->empty_desc,
			elem_size,
			&empty_desc,
			&empty_bytes
		);
	}
	if (rc != 0) {
		return rc;
	}

	struct vmap_probe_object_prepared *prepared =
		(struct vmap_probe_object_prepared *)
			object_ectx->abs_object_prepared;
	if (prepared != NULL) {
		prepared->primary = primary;
		prepared->secondary = secondary;
		prepared->single = single;
		prepared->empty_desc = empty_desc;
	}

	__atomic_fetch_add(&obj->prepare_calls, 1, __ATOMIC_RELAXED);
	if (obj->refusal != 0 &&
	    object_ectx->worker_idx == obj->refusing_worker) {
		return -(int)obj->refusal;
	}
	if (object_ectx->worker_idx < VMAP_PROBE_WORKERS) {
		obj->primary_vbase[object_ectx->worker_idx] =
			(uintptr_t)primary;
	}
	if (object_ectx->worker_idx != 0) {
		return 0;
	}

	obj->secondary_vbase = (uintptr_t)secondary;
	obj->single_vbase = (uintptr_t)single;
	obj->primary_bytes = primary_bytes;
	obj->single_bytes = single_bytes;
	obj->empty_was_null = (empty_desc == NULL && empty_bytes == 0) ? 1 : 0;

	struct shm_vmap_extent *extents = ADDR_OF(&obj->single.extents);
	if (extents != NULL && extents[0].extent_count == 1) {
		obj->single_expected_linear =
			(uintptr_t)ADDR_OF(&extents[0].block);
	} else {
		obj->single_expected_linear = 0;
	}

	if (obj->follow_pointer != 0) {
		rc = vmap_probe_follow_pointer(
			(uint8_t *)primary, primary_bytes, &obj->pointed_value
		);
		if (rc != 0) {
			return rc;
		}
	}

	if (obj->wrote_back == 0) {
		obj->primary_mismatches = vmap_probe_verify_buffer(
			(const uint8_t *)primary,
			obj->primary.elem_len,
			obj->elem_size,
			obj->seed
		);
		obj->secondary_mismatches = vmap_probe_verify_buffer(
			(const uint8_t *)secondary,
			obj->secondary.elem_len,
			obj->elem_size,
			obj->seed + 1
		);
		obj->single_mismatches = vmap_probe_verify_buffer(
			(const uint8_t *)single,
			obj->single.elem_len,
			obj->elem_size,
			obj->seed + 2
		);
		if (obj->write_back != 0 && primary != NULL &&
		    obj->primary.elem_len > 0 && obj->elem_size > 0) {
			vmap_probe_xor_buffer(
				(uint8_t *)primary,
				obj->primary.elem_len * obj->elem_size
			);
			obj->wrote_back = 1;
		}
	}

	dp_vmap_stats(dp_config, &obj->stats_at_prepare);
	return 0;
}

__attribute__((visibility("default"))) struct object *
new_object_vmap_probe(void) {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}
	strtcpy(object->name, VMAP_PROBE_NAME, sizeof(object->name));
	object->commit_ectx_handler = vmap_probe_object_commit_ectx;
	object->prepared_size = sizeof(struct vmap_probe_object_prepared);
	return object;
}
