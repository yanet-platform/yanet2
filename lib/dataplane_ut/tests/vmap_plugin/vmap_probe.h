#pragma once

#include <stddef.h>
#include <stdint.h>

#include "common/shm_vmap.h"
#include "lib/controlplane/config/cp_object.h"

#define VMAP_PROBE_NAME "vmap_probe"
#define VMAP_PROBE_XOR_MASK UINT8_C(0x5A)
// Workers whose primary view the probe records, as many as the tests start.
#define VMAP_PROBE_WORKERS 2

// Deterministic test byte for one element index and inner byte offset.
//
// Shared by the dataplane probe plugin and the Go control-plane tests so
// straddling elements across block boundaries can be verified byte-for-byte.
static inline uint8_t
vmap_probe_expected_byte(uint64_t seed, uint64_t elem_idx, uint64_t byte_idx) {
	return (uint8_t)((seed * UINT64_C(31) + elem_idx * UINT64_C(17) +
			  byte_idx * UINT64_C(7) + UINT64_C(13)) &
			 UINT64_C(0xFF));
}

// Control-plane object layout exercised by the vmap probe plugin.
//
// Embeds the object header at offset zero followed by descriptors, input
// parameters, and dataplane observations written during prepare.
struct vmap_probe_object {
	struct cp_object header;

	struct shm_vmap_desc primary;
	struct shm_vmap_desc secondary;
	struct shm_vmap_desc single;
	struct shm_vmap_desc empty_desc;

	uint64_t elem_size;
	uint64_t seed;
	uint64_t write_back;
	// A nonzero errno the commit hook refuses with on the refusing worker.
	uint64_t refusal;
	uint64_t refusing_worker;
	// Nonzero to follow the self-relative pointer that starts the primary
	// view and record the value it leads to.
	uint64_t follow_pointer;

	uint64_t prepare_calls;
	// The address of the primary slice each worker's context prepared with.
	uint64_t primary_view[VMAP_PROBE_WORKERS];
	// The linear address of the first block of the single slice.
	uint64_t single_block;
	uint64_t primary_mismatches;
	uint64_t secondary_mismatches;
	uint64_t single_mismatches;
	uint64_t wrote_back;
	uint64_t pointed_value;
};

_Static_assert(
	offsetof(struct vmap_probe_object, header) == 0,
	"vmap_probe_object must embed cp_object at offset zero"
);
// The control-plane tests mirror this layout and check the same size.
_Static_assert(
	sizeof(struct vmap_probe_object) == 1200,
	"struct vmap_probe_object size mismatch"
);
