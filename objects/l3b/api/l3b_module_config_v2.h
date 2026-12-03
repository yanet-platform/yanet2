#pragma once

#include "l3b_object_records.h"

#define L3B_MODULE_CONFIG_BLOCK 5u
#define L3B_MODULE_CONFIG_ARENA_FORMAT UINT64_C(0x4d43464152000001)
#define L3B_MODULE_CONFIG_RECORD_FORMAT UINT32_C(0x4d434601)

struct l3b_module_config_record_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t incarnation;
	struct l3b_accepted_name name;
	struct l3b_allocation_ref target_head;
	uint32_t export_offset;
	uint32_t export_bytes;
	uint32_t links_offset;
	uint32_t link_count;
};

struct l3b_module_config_link_v1 {
	struct l3b_accepted_name name;
	uint64_t incarnation;
	struct l3b_allocation_ref virtual_service;
};

_Static_assert(
	sizeof(struct l3b_module_config_record_v1) == 176, "ModuleConfig header"
);
_Static_assert(
	sizeof(struct l3b_module_config_link_v1) == 104, "ModuleConfig link"
);

enum {
	L3B_MODULE_CONFIG_LOCAL_BLOCK_BYTES =
		sizeof(struct l3b_role_arena) +
		((sizeof(struct l3b_module_config_record_v1) + 27 + 7) & ~7u) +
		sizeof(struct l3b_module_config_link_v1),
};
_Static_assert(
	L3B_MODULE_CONFIG_LOCAL_BLOCK_BYTES == 352, "local ModuleConfig extent"
);

/* Checked helpers for the current bytes only: no layout change, no second
 * writer. The accepted read resolves its records through the exact role-5
 * resolver, so a size, an operation or an identity that is not the record's
 * own is a refusal rather than a reinterpretation; staging keeps its own
 * existing resolution. The publish proof and the accepted read share these
 * helpers, so the two cannot drift. */

/* The canonical tail geometry of one module-config record.
 *
 * The export starts right after the fixed body and is never empty, the one
 * link starts at the eight-byte aligned offset after the export, the record
 * ends exactly after that link, and the padding between them is zero. The
 * bound is proved before any addition, so a declared length cannot wrap. */
static inline bool
l3b_module_config_record_tails_valid(
	const struct l3b_module_config_record_v1 *record, uint64_t bytes
) {
	if (record == NULL || bytes < sizeof(*record) ||
	    bytes != record->record.bytes ||
	    record->export_offset != sizeof(*record) ||
	    record->export_bytes == 0 || record->link_count != 1) {
		return false;
	}
	const uint64_t export_bytes = record->export_bytes;
	if (export_bytes > UINT64_MAX - sizeof(*record) - 7) {
		return false;
	}
	const uint64_t links_offset =
		(sizeof(*record) + export_bytes + 7) & ~UINT64_C(7);
	if (record->links_offset != links_offset ||
	    links_offset >
		    UINT64_MAX - sizeof(struct l3b_module_config_link_v1) ||
	    bytes != links_offset + sizeof(struct l3b_module_config_link_v1)) {
		return false;
	}
	const uint8_t *base = (const uint8_t *)record;
	for (uint64_t index = record->export_offset + export_bytes;
	     index < links_offset;
	     ++index) {
		if (base[index] != 0) {
			return false;
		}
	}
	const struct l3b_module_config_link_v1 *link =
		(const void *)(base + links_offset);
	if (!l3b_accepted_name_valid(&link->name) || link->incarnation == 0 ||
	    link->virtual_service.location == 0 ||
	    link->virtual_service.identity == 0) {
		return false;
	}

	return true;
}

/* Verify one sealed module-config record.
 *
 * The checksum convention is the one the stage sealed with: the sealed state
 * word is part of the hashed bytes and the checksum word is cleared, so a
 * reader that recomputes it over the released record gets the same number. */
static inline bool
l3b_module_config_record_valid(const struct l3b_module_config_record_v1 *record
) {
	if (record == NULL ||
	    record->record.format != L3B_MODULE_CONFIG_RECORD_FORMAT ||
	    record->record.allocation.identity == 0 ||
	    record->record.operation == 0 ||
	    __atomic_load_n(&record->record.state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED ||
	    record->incarnation == 0 ||
	    !l3b_accepted_name_valid(&record->name) ||
	    record->target_head.location == 0 ||
	    record->target_head.identity == 0 ||
	    !l3b_module_config_record_tails_valid(
		    record, record->record.bytes
	    )) {
		return false;
	}

	return record->checksum ==
	       l3b_object_checksum(
		       (const uint8_t *)record,
		       record->record.bytes,
		       offsetof(struct l3b_module_config_record_v1, checksum)
	       );
}

/* Resolve one sealed module-config record by its exact reference.
 *
 * The complete bounded size and the operation come from the record prefix
 * after its sealed state was seen, and the exact role-5 resolver then proves
 * the claim, the arena, the bounds and the identity against them. */
static inline const struct l3b_module_config_record_v1 *
l3b_module_config_record_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || ref.location == 0 || ref.identity == 0) {
		return NULL;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		ref.location,
		sizeof(*prefix),
		_Alignof(struct l3b_arena_record)
	);
	if (prefix == NULL ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED ||
	    prefix->format != L3B_MODULE_CONFIG_RECORD_FORMAT ||
	    prefix->bytes < sizeof(struct l3b_module_config_record_v1)) {
		return NULL;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_MODULE_CONFIG_BLOCK,
		.claim_cell = L3B_MODULE_CONFIG_BLOCK,
		.arena_format = L3B_MODULE_CONFIG_ARENA_FORMAT,
		.arena_role = L3B_MODULE_CONFIG_BLOCK,
		.record_format = L3B_MODULE_CONFIG_RECORD_FORMAT,
		.record_bytes = prefix->bytes,
		.record_operation = prefix->operation,
	};
	const struct l3b_arena_record *record = l3b_arena_record_resolve_exact(
		view, profile, blocks, ref, &expected
	);
	if (record == NULL ||
	    !l3b_module_config_record_valid(
		    (const struct l3b_module_config_record_v1 *)record
	    )) {
		return NULL;
	}

	return (const struct l3b_module_config_record_v1 *)record;
}

/* Check the link names one sealed virtual-service record at its exact
 * incarnation.
 *
 * The virtual-service identity is resolved through the exact arena resolver
 * and checked by l3b_vs_record_valid, so a reference of another kind, another
 * name or another incarnation is a refusal. This proves the record itself,
 * not its acceptance: membership is what the guarded journal row match in
 * the accept proof establishes. */
static inline bool
l3b_module_config_link_vs_valid(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_module_config_link_v1 *link
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || link == NULL ||
	    !l3b_accepted_name_valid(&link->name) || link->incarnation == 0 ||
	    link->virtual_service.location == 0 ||
	    link->virtual_service.identity == 0) {
		return false;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		link->virtual_service.location,
		sizeof(*prefix),
		_Alignof(struct l3b_arena_record)
	);
	if (prefix == NULL ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED ||
	    prefix->format != L3B_VS_RECORD_FORMAT ||
	    prefix->bytes != sizeof(struct l3b_vs_record_v1)) {
		return false;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_VS_BLOCK,
		.claim_cell = L3B_VS_CLAIM,
		.arena_format = L3B_VS_ARENA_FORMAT,
		.arena_role = L3B_VS_ROLE,
		.record_format = L3B_VS_RECORD_FORMAT,
		.record_bytes = sizeof(struct l3b_vs_record_v1),
		.record_operation = prefix->operation,
	};
	const struct l3b_arena_record *record = l3b_arena_record_resolve_exact(
		view, profile, blocks, link->virtual_service, &expected
	);
	const struct l3b_vs_record_v1 *vs = (const void *)record;
	if (record == NULL || !l3b_vs_record_valid(vs) ||
	    vs->incarnation != link->incarnation ||
	    l3b_accepted_name_compare(&vs->name, &link->name) != 0) {
		return false;
	}

	return true;
}
