// Dataplane fixture plugin reading mounted slices across the plugin boundary.
//
// Exports an object type named vmap_probe so nativetest can verify the
// address each worker prepares with, straddling reads and writes through it,
// self-relative pointers within a slice, and what a refusal of either commit
// hook leaves mounted.

#include <errno.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "common/memory_address.h"
#include "common/strutils.h"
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

// Refuses an object with a slice whose elements overrun its extents, or which
// has no address.
static int
vmap_probe_object_commit(
	struct dp_config *dp_config, struct cp_object *cp_object
) {
	(void)dp_config;
	const struct vmap_probe_object *obj =
		(const struct vmap_probe_object *)cp_object;
	const struct shm_vmap_desc *slices[] = {
		&obj->primary,
		&obj->secondary,
		&obj->single,
		&obj->empty_desc,
	};
	for (size_t idx = 0; idx < sizeof(slices) / sizeof(slices[0]); ++idx) {
		int rc = dp_vmap_check(slices[idx], obj->elem_size);
		if (rc != 0) {
			return rc;
		}
	}
	return 0;
}

static int
vmap_probe_object_commit_ectx(
	struct object_ectx *object_ectx, struct cp_object *cp_object
) {
	struct vmap_probe_object *obj = (struct vmap_probe_object *)cp_object;

	__atomic_fetch_add(&obj->prepare_calls, 1, __ATOMIC_RELAXED);
	if (obj->refusal != 0 &&
	    object_ectx->worker_idx == obj->refusing_worker) {
		return -(int)obj->refusal;
	}
	uint8_t *primary = obj->primary.abs_view;
	if (object_ectx->worker_idx < VMAP_PROBE_WORKERS) {
		obj->primary_view[object_ectx->worker_idx] = (uintptr_t)primary;
	}
	if (object_ectx->worker_idx != 0) {
		return 0;
	}

	const struct shm_vmap_extent *extents = ADDR_OF(&obj->single.extents);
	if (extents != NULL) {
		obj->single_block = (uintptr_t)ADDR_OF(&extents[0].block);
	}

	if (obj->follow_pointer != 0) {
		int rc = vmap_probe_follow_pointer(
			primary,
			obj->primary.elem_len * obj->elem_size,
			&obj->pointed_value
		);
		if (rc != 0) {
			return rc;
		}
	}

	if (obj->wrote_back == 0) {
		obj->primary_mismatches = vmap_probe_verify_buffer(
			primary,
			obj->primary.elem_len,
			obj->elem_size,
			obj->seed
		);
		obj->secondary_mismatches = vmap_probe_verify_buffer(
			obj->secondary.abs_view,
			obj->secondary.elem_len,
			obj->elem_size,
			obj->seed + 1
		);
		obj->single_mismatches = vmap_probe_verify_buffer(
			obj->single.abs_view,
			obj->single.elem_len,
			obj->elem_size,
			obj->seed + 2
		);
		if (obj->write_back != 0 && primary != NULL &&
		    obj->primary.elem_len > 0 && obj->elem_size > 0) {
			vmap_probe_xor_buffer(
				primary, obj->primary.elem_len * obj->elem_size
			);
			obj->wrote_back = 1;
		}
	}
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
	object->commit_handler = vmap_probe_object_commit;
	object->commit_ectx_handler = vmap_probe_object_commit_ectx;
	return object;
}
