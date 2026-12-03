#pragma once

#include "l3b_accepted_snapshot.h"

#define L3B_ACCEPTED_SERVICE_ARENA_FORMAT UINT64_C(0x5356434152000001)
#define L3B_ACCEPTED_SERVICE_ARENA_ROLE UINT32_C(2)
#define L3B_ACCEPTED_SERVICE_FORMAT_V1 UINT32_C(0x53564301)
#define L3B_ACCEPTED_SERVICE_BLOCK 2u
#define L3B_ACCEPTED_SERVICE_CLAIM 2u

#define L3B_ACCEPTED_VIRTUAL_SERVICE_ARENA_FORMAT UINT64_C(0x56534152454e0001)
#define L3B_ACCEPTED_VIRTUAL_SERVICE_ARENA_ROLE UINT32_C(3)
#define L3B_ACCEPTED_VIRTUAL_SERVICE_FORMAT_V1 UINT32_C(0x56535201)
#define L3B_ACCEPTED_VIRTUAL_SERVICE_BLOCK 3u
#define L3B_ACCEPTED_VIRTUAL_SERVICE_CLAIM 3u

#define L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_ARENA_FORMAT                      \
	UINT64_C(0x5653504152000001)
#define L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_ARENA_ROLE UINT32_C(4)
#define L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_FORMAT_V1 UINT32_C(0x56535001)
#define L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_BLOCK 4u
#define L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_CLAIM 4u

#define L3B_ACCEPTED_MODULE_CONFIG_ARENA_FORMAT UINT64_C(0x4d43464152000001)
#define L3B_ACCEPTED_MODULE_CONFIG_ARENA_ROLE UINT32_C(5)
#define L3B_ACCEPTED_MODULE_CONFIG_FORMAT_V1 UINT32_C(0x4d434601)
#define L3B_ACCEPTED_MODULE_CONFIG_BLOCK 5u
#define L3B_ACCEPTED_MODULE_CONFIG_CLAIM 5u

#define L3B_ACCEPTED_RECORD_BUILDING UINT64_C(0)
#define L3B_ACCEPTED_RECORD_SEALED UINT64_C(1)
#define L3B_ACCEPTED_RECORD_ALIGNMENT 8u

struct l3b_accepted_service_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t incarnation;
	struct l3b_accepted_name name;
	struct l3b_allocation_ref compiled_policy;
	struct l3b_allocation_ref policy_counters;
	uint32_t export_offset;
	uint32_t export_bytes;
};

struct l3b_accepted_virtual_service_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t incarnation;
	struct l3b_accepted_name name;
	struct l3b_allocation_ref service;
	uint64_t service_incarnation;
	struct l3b_allocation_ref payload;
	struct l3b_allocation_ref session_front;
	struct l3b_allocation_ref session_back;
	struct l3b_allocation_ref health;
	struct l3b_allocation_ref wlc;
	struct l3b_allocation_ref counters;
	struct l3b_allocation_ref cleanup;
	uint64_t chain_generation;
	uint32_t accepted_slots;
	uint32_t reserved;
};

struct l3b_accepted_virtual_service_payload_v1 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t owner_incarnation;
	uint32_t export_offset;
	uint32_t export_bytes;
	uint32_t real_state_offset;
	uint32_t real_state_count;
	uint64_t reserved;
};

struct l3b_accepted_virtual_service_real_v1 {
	uint64_t incarnation;
	uint32_t configured_weight;
	uint8_t admin_enabled;
	uint8_t reserved[3];
};

struct l3b_accepted_module_config_v1 {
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

struct l3b_accepted_module_link_v1 {
	struct l3b_accepted_name name;
	uint64_t incarnation;
	struct l3b_allocation_ref virtual_service;
};

#define L3B_ACCEPTED_OFFSET_ASSERT(type, member, value)                        \
	_Static_assert(                                                        \
		offsetof(struct type, member) == (value), #type " " #member    \
	)

_Static_assert(sizeof(struct l3b_accepted_service_v1) == 184, "service size");
_Static_assert(
	_Alignof(struct l3b_accepted_service_v1) ==
		L3B_ACCEPTED_RECORD_ALIGNMENT,
	"service alignment"
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, record, 0);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, predecessor, 32);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, checksum, 48);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, incarnation, 56);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, name, 64);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, compiled_policy, 144);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, policy_counters, 160);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, export_offset, 176);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_service_v1, export_bytes, 180);

_Static_assert(
	sizeof(struct l3b_accepted_virtual_service_v1) == 296,
	"virtual service size"
);
_Static_assert(
	_Alignof(struct l3b_accepted_virtual_service_v1) ==
		L3B_ACCEPTED_RECORD_ALIGNMENT,
	"virtual service alignment"
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, record, 0);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, predecessor, 32);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, checksum, 48);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, incarnation, 56);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, name, 64);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, service, 144);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_v1, service_incarnation, 160
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, payload, 168);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, session_front, 184);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, session_back, 200);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, health, 216);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, wlc, 232);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, counters, 248);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, cleanup, 264);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_v1, chain_generation, 280
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_v1, accepted_slots, 288
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_v1, reserved, 292);

_Static_assert(
	sizeof(struct l3b_accepted_virtual_service_payload_v1) == 88,
	"virtual service payload size"
);
_Static_assert(
	_Alignof(struct l3b_accepted_virtual_service_payload_v1) ==
		L3B_ACCEPTED_RECORD_ALIGNMENT,
	"virtual service payload alignment"
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_payload_v1, record, 0);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, predecessor, 32
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, checksum, 48
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, owner_incarnation, 56
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, export_offset, 64
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, export_bytes, 68
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, real_state_offset, 72
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, real_state_count, 76
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_payload_v1, reserved, 80
);

_Static_assert(
	sizeof(struct l3b_accepted_virtual_service_real_v1) == 16,
	"virtual service real state size"
);
_Static_assert(
	_Alignof(struct l3b_accepted_virtual_service_real_v1) ==
		L3B_ACCEPTED_RECORD_ALIGNMENT,
	"virtual service real state alignment"
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_real_v1, incarnation, 0
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_real_v1, configured_weight, 8
);
L3B_ACCEPTED_OFFSET_ASSERT(
	l3b_accepted_virtual_service_real_v1, admin_enabled, 12
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_virtual_service_real_v1, reserved, 13);

_Static_assert(
	sizeof(struct l3b_accepted_module_config_v1) == 176,
	"module config size"
);
_Static_assert(
	_Alignof(struct l3b_accepted_module_config_v1) ==
		L3B_ACCEPTED_RECORD_ALIGNMENT,
	"module config alignment"
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, record, 0);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, predecessor, 32);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, checksum, 48);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, incarnation, 56);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, name, 64);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, target_head, 144);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, export_offset, 160);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, export_bytes, 164);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, links_offset, 168);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_config_v1, link_count, 172);

_Static_assert(
	sizeof(struct l3b_accepted_module_link_v1) == 104,
	"module config link size"
);
_Static_assert(
	_Alignof(struct l3b_accepted_module_link_v1) ==
		L3B_ACCEPTED_RECORD_ALIGNMENT,
	"module config link alignment"
);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_link_v1, name, 0);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_link_v1, incarnation, 80);
L3B_ACCEPTED_OFFSET_ASSERT(l3b_accepted_module_link_v1, virtual_service, 88);

#undef L3B_ACCEPTED_OFFSET_ASSERT

static inline bool
l3b_accepted_ref_whole(struct l3b_allocation_ref ref) {
	return (ref.location == 0) == (ref.identity == 0);
}

static inline bool
l3b_accepted_ref_present(struct l3b_allocation_ref ref) {
	return ref.location != 0 && ref.identity != 0;
}

static inline bool
l3b_accepted_u32_add(uint32_t left, uint32_t right, uint32_t *sum) {
	if (sum == NULL || right > UINT32_MAX - left) {
		return false;
	}
	*sum = left + right;
	return true;
}

static inline bool
l3b_accepted_u32_multiply(uint32_t left, uint32_t right, uint32_t *product) {
	if (product == NULL || (right != 0 && left > UINT32_MAX / right)) {
		return false;
	}
	*product = left * right;
	return true;
}

static inline bool
l3b_accepted_u32_align(uint32_t value, uint32_t *aligned) {
	uint32_t end = 0;
	if (aligned == NULL ||
	    !l3b_accepted_u32_add(
		    value, L3B_ACCEPTED_RECORD_ALIGNMENT - 1, &end
	    )) {
		return false;
	}
	*aligned = end & ~(L3B_ACCEPTED_RECORD_ALIGNMENT - 1);
	return true;
}

static inline bool
l3b_accepted_zero_bytes(const uint8_t *bytes, uint32_t first, uint32_t end) {
	for (uint32_t index = first; index < end; ++index) {
		if (bytes[index] != 0) {
			return false;
		}
	}
	return true;
}

static inline uint64_t
l3b_accepted_record_checksum(
	const struct l3b_arena_record *record, size_t checksum_offset
) {
	const uint8_t *bytes = (const void *)record;
	uint64_t checksum = UINT64_C(14695981039346656037);
	for (size_t index = 0; index < record->bytes; ++index) {
		const uint8_t byte =
			index >= checksum_offset &&
					index < checksum_offset +
							sizeof(uint64_t)
				? 0
				: bytes[index];
		checksum = (checksum ^ byte) * UINT64_C(1099511628211);
	}
	return checksum;
}

static inline bool
l3b_accepted_record_prefix_valid(
	const struct l3b_arena_record *record,
	struct l3b_allocation_ref ref,
	uint32_t format,
	uint32_t minimum_bytes,
	uint64_t operation
) {
	return record != NULL && ref.location != 0 && ref.identity != 0 &&
	       operation != 0 && record->allocation.identity == ref.identity &&
	       record->format == format && record->bytes >= minimum_bytes &&
	       record->bytes % L3B_ACCEPTED_RECORD_ALIGNMENT == 0 &&
	       record->operation == operation &&
	       record->state == L3B_ACCEPTED_RECORD_SEALED;
}

struct l3b_accepted_record_resolution {
	const struct l3b_instance_view *view;
	const struct l3b_instance_profile *profile;
	const struct l3b_layout_extent *blocks;
	const struct l3b_root_guard *guard;
	struct l3b_allocation_ref ref;
	uint64_t operation;
};

struct l3b_accepted_record_role {
	size_t block;
	size_t claim;
	uint64_t arena_format;
	uint32_t arena_role;
	uint32_t record_format;
	uint32_t minimum_bytes;
};

static inline const struct l3b_arena_record *
l3b_accepted_record_resolve(
	const struct l3b_accepted_record_resolution *resolution,
	const struct l3b_accepted_record_role *role
) {
	if (resolution == NULL || role == NULL || resolution->view == NULL ||
	    resolution->view->layout == NULL || resolution->profile == NULL ||
	    resolution->blocks == NULL || resolution->operation == 0 ||
	    resolution->ref.location == 0 || resolution->ref.identity == 0 ||
	    role->block >= resolution->profile->blocks ||
	    resolution->ref.location < resolution->blocks[role->block].offset ||
	    resolution->blocks[role->block].bytes <
		    sizeof(struct l3b_arena_record) ||
	    resolution->ref.location - resolution->blocks[role->block].offset >
		    resolution->blocks[role->block].bytes -
			    sizeof(struct l3b_arena_record) ||
	    resolution->ref.location % L3B_ACCEPTED_RECORD_ALIGNMENT != 0) {
		return NULL;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		resolution->view->layout,
		L3B_LAYOUT_POOLS,
		resolution->ref.location,
		sizeof(*prefix),
		L3B_ACCEPTED_RECORD_ALIGNMENT
	);
	if (prefix == NULL || prefix->bytes < role->minimum_bytes ||
	    prefix->bytes % L3B_ACCEPTED_RECORD_ALIGNMENT != 0) {
		return NULL;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = role->block,
		.claim_cell = role->claim,
		.arena_format = role->arena_format,
		.arena_role = role->arena_role,
		.record_format = role->record_format,
		.record_bytes = prefix->bytes,
		.record_operation = resolution->operation,
	};
	return resolution->guard == NULL ? l3b_arena_record_resolve_exact(
						   resolution->view,
						   resolution->profile,
						   resolution->blocks,
						   resolution->ref,
						   &expected
					   )
					 : l3b_arena_record_resolve_guarded(
						   resolution->view,
						   resolution->profile,
						   resolution->blocks,
						   resolution->guard,
						   resolution->ref,
						   &expected
					   );
}

static inline bool
l3b_accepted_service_valid(
	const struct l3b_accepted_service_v1 *service,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	uint32_t export_end = 0;
	uint32_t record_end = 0;
	if (!l3b_accepted_record_prefix_valid(
		    service == NULL ? NULL : &service->record,
		    ref,
		    L3B_ACCEPTED_SERVICE_FORMAT_V1,
		    sizeof(*service),
		    operation
	    ) ||
	    service->incarnation == 0 ||
	    !l3b_accepted_name_valid(&service->name) ||
	    !l3b_accepted_ref_whole(service->predecessor) ||
	    !l3b_accepted_ref_whole(service->compiled_policy) ||
	    !l3b_accepted_ref_whole(service->policy_counters) ||
	    (l3b_accepted_ref_present(service->compiled_policy) !=
	     l3b_accepted_ref_present(service->policy_counters)) ||
	    service->export_offset != sizeof(*service) ||
	    service->export_bytes == 0 ||
	    !l3b_accepted_u32_add(
		    service->export_offset, service->export_bytes, &export_end
	    ) ||
	    !l3b_accepted_u32_align(export_end, &record_end) ||
	    service->record.bytes != record_end ||
	    !l3b_accepted_zero_bytes(
		    (const void *)service, export_end, record_end
	    )) {
		return false;
	}
	return service->checksum ==
	       l3b_accepted_record_checksum(
		       &service->record,
		       offsetof(struct l3b_accepted_service_v1, checksum)
	       );
}

#define L3B_ACCEPTED_DEFINE_FIXED_RESOLVERS(                                   \
	name,                                                                  \
	type,                                                                  \
	block,                                                                 \
	claim,                                                                 \
	arena_format,                                                          \
	arena_role,                                                            \
	record_format,                                                         \
	validator                                                              \
)                                                                              \
	static inline const struct type *name##_resolve_exact(                 \
		const struct l3b_instance_view *view,                          \
		const struct l3b_instance_profile *profile,                    \
		const struct l3b_layout_extent *blocks,                        \
		struct l3b_allocation_ref ref,                                 \
		uint64_t operation                                             \
	) {                                                                    \
		const struct l3b_accepted_record_resolution resolution = {     \
			view, profile, blocks, NULL, ref, operation            \
		};                                                             \
		const struct l3b_accepted_record_role role = {                 \
			block,                                                 \
			claim,                                                 \
			arena_format,                                          \
			arena_role,                                            \
			record_format,                                         \
			sizeof(struct type)                                    \
		};                                                             \
		const struct type *record = (const void *)                     \
			l3b_accepted_record_resolve(&resolution, &role);       \
		return validator(record, ref, operation) ? record : NULL;      \
	}                                                                      \
	static inline const struct type *name##_resolve_guarded(               \
		const struct l3b_instance_view *view,                          \
		const struct l3b_instance_profile *profile,                    \
		const struct l3b_layout_extent *blocks,                        \
		const struct l3b_root_guard *guard,                            \
		struct l3b_allocation_ref ref,                                 \
		uint64_t operation                                             \
	) {                                                                    \
		const struct l3b_accepted_record_resolution resolution = {     \
			view, profile, blocks, guard, ref, operation           \
		};                                                             \
		const struct l3b_accepted_record_role role = {                 \
			block,                                                 \
			claim,                                                 \
			arena_format,                                          \
			arena_role,                                            \
			record_format,                                         \
			sizeof(struct type)                                    \
		};                                                             \
		const struct type *record = (const void *)                     \
			l3b_accepted_record_resolve(&resolution, &role);       \
		return validator(record, ref, operation) ? record : NULL;      \
	}

L3B_ACCEPTED_DEFINE_FIXED_RESOLVERS(
	l3b_accepted_service,
	l3b_accepted_service_v1,
	L3B_ACCEPTED_SERVICE_BLOCK,
	L3B_ACCEPTED_SERVICE_CLAIM,
	L3B_ACCEPTED_SERVICE_ARENA_FORMAT,
	L3B_ACCEPTED_SERVICE_ARENA_ROLE,
	L3B_ACCEPTED_SERVICE_FORMAT_V1,
	l3b_accepted_service_valid
)

static inline const uint8_t *
l3b_accepted_service_export(const struct l3b_accepted_service_v1 *service) {
	return (const uint8_t *)service + service->export_offset;
}

static inline bool
l3b_accepted_virtual_service_valid(
	const struct l3b_accepted_virtual_service_v1 *virtual_service,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	if (!l3b_accepted_record_prefix_valid(
		    virtual_service == NULL ? NULL : &virtual_service->record,
		    ref,
		    L3B_ACCEPTED_VIRTUAL_SERVICE_FORMAT_V1,
		    sizeof(*virtual_service),
		    operation
	    ) ||
	    virtual_service->record.bytes != sizeof(*virtual_service) ||
	    virtual_service->incarnation == 0 ||
	    !l3b_accepted_name_valid(&virtual_service->name) ||
	    !l3b_accepted_ref_whole(virtual_service->predecessor) ||
	    !l3b_accepted_ref_present(virtual_service->service) ||
	    virtual_service->service_incarnation == 0 ||
	    !l3b_accepted_ref_present(virtual_service->payload) ||
	    !l3b_accepted_ref_whole(virtual_service->session_front) ||
	    !l3b_accepted_ref_whole(virtual_service->session_back) ||
	    !l3b_accepted_ref_whole(virtual_service->health) ||
	    !l3b_accepted_ref_whole(virtual_service->wlc) ||
	    !l3b_accepted_ref_whole(virtual_service->counters) ||
	    !l3b_accepted_ref_whole(virtual_service->cleanup) ||
	    virtual_service->reserved != 0) {
		return false;
	}
	return virtual_service->checksum ==
	       l3b_accepted_record_checksum(
		       &virtual_service->record,
		       offsetof(
			       struct l3b_accepted_virtual_service_v1, checksum
		       )
	       );
}

L3B_ACCEPTED_DEFINE_FIXED_RESOLVERS(
	l3b_accepted_virtual_service,
	l3b_accepted_virtual_service_v1,
	L3B_ACCEPTED_VIRTUAL_SERVICE_BLOCK,
	L3B_ACCEPTED_VIRTUAL_SERVICE_CLAIM,
	L3B_ACCEPTED_VIRTUAL_SERVICE_ARENA_FORMAT,
	L3B_ACCEPTED_VIRTUAL_SERVICE_ARENA_ROLE,
	L3B_ACCEPTED_VIRTUAL_SERVICE_FORMAT_V1,
	l3b_accepted_virtual_service_valid
)

static inline bool
l3b_accepted_virtual_service_payload_valid(
	const struct l3b_accepted_virtual_service_payload_v1 *payload,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	uint32_t export_end = 0;
	uint32_t export_aligned = 0;
	uint32_t states_bytes = 0;
	uint32_t states_end = 0;
	uint32_t record_end = 0;
	if (!l3b_accepted_record_prefix_valid(
		    payload == NULL ? NULL : &payload->record,
		    ref,
		    L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_FORMAT_V1,
		    sizeof(*payload),
		    operation
	    ) ||
	    payload->owner_incarnation == 0 ||
	    !l3b_accepted_ref_whole(payload->predecessor) ||
	    payload->reserved != 0 ||
	    payload->export_offset != sizeof(*payload) ||
	    payload->export_bytes == 0 ||
	    !l3b_accepted_u32_add(
		    payload->export_offset, payload->export_bytes, &export_end
	    ) ||
	    !l3b_accepted_u32_align(export_end, &export_aligned) ||
	    ((payload->real_state_count == 0) !=
	     (payload->real_state_offset == 0)) ||
	    !l3b_accepted_u32_multiply(
		    payload->real_state_count,
		    sizeof(struct l3b_accepted_virtual_service_real_v1),
		    &states_bytes
	    )) {
		return false;
	}
	if (payload->real_state_count == 0) {
		record_end = export_aligned;
	} else if (payload->real_state_offset != export_aligned ||
		   !l3b_accepted_u32_add(
			   payload->real_state_offset, states_bytes, &states_end
		   ) ||
		   !l3b_accepted_u32_align(states_end, &record_end)) {
		return false;
	}
	if (payload->record.bytes != record_end ||
	    !l3b_accepted_zero_bytes(
		    (const void *)payload, export_end, export_aligned
	    ) ||
	    !l3b_accepted_zero_bytes(
		    (const void *)payload,
		    payload->real_state_count == 0 ? export_aligned
						   : states_end,
		    record_end
	    )) {
		return false;
	}
	const struct l3b_accepted_virtual_service_real_v1 *states =
		payload->real_state_count == 0
			? NULL
			: (const void *)((const uint8_t *)payload +
					 payload->real_state_offset);
	for (uint32_t index = 0; index < payload->real_state_count; ++index) {
		if (states[index].incarnation == 0 ||
		    states[index].admin_enabled > 1 ||
		    states[index].reserved[0] != 0 ||
		    states[index].reserved[1] != 0 ||
		    states[index].reserved[2] != 0) {
			return false;
		}
	}
	return payload->checksum ==
	       l3b_accepted_record_checksum(
		       &payload->record,
		       offsetof(
			       struct l3b_accepted_virtual_service_payload_v1,
			       checksum
		       )
	       );
}

L3B_ACCEPTED_DEFINE_FIXED_RESOLVERS(
	l3b_accepted_virtual_service_payload,
	l3b_accepted_virtual_service_payload_v1,
	L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_BLOCK,
	L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_CLAIM,
	L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_ARENA_FORMAT,
	L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_ARENA_ROLE,
	L3B_ACCEPTED_VIRTUAL_SERVICE_PAYLOAD_FORMAT_V1,
	l3b_accepted_virtual_service_payload_valid
)

static inline const uint8_t *
l3b_accepted_virtual_service_payload_export(
	const struct l3b_accepted_virtual_service_payload_v1 *payload
) {
	return (const uint8_t *)payload + payload->export_offset;
}

static inline const struct l3b_accepted_virtual_service_real_v1 *
l3b_accepted_virtual_service_payload_real_states(
	const struct l3b_accepted_virtual_service_payload_v1 *payload
) {
	return payload->real_state_count == 0
		       ? NULL
		       : (const void *)((const uint8_t *)payload +
					payload->real_state_offset);
}

static inline bool
l3b_accepted_module_config_valid(
	const struct l3b_accepted_module_config_v1 *config,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	uint32_t export_end = 0;
	uint32_t export_aligned = 0;
	uint32_t links_bytes = 0;
	uint32_t links_end = 0;
	uint32_t record_end = 0;
	if (!l3b_accepted_record_prefix_valid(
		    config == NULL ? NULL : &config->record,
		    ref,
		    L3B_ACCEPTED_MODULE_CONFIG_FORMAT_V1,
		    sizeof(*config),
		    operation
	    ) ||
	    config->incarnation == 0 ||
	    !l3b_accepted_name_valid(&config->name) ||
	    !l3b_accepted_ref_whole(config->predecessor) ||
	    !l3b_accepted_ref_present(config->target_head) ||
	    config->export_offset != sizeof(*config) ||
	    config->export_bytes == 0 ||
	    !l3b_accepted_u32_add(
		    config->export_offset, config->export_bytes, &export_end
	    ) ||
	    !l3b_accepted_u32_align(export_end, &export_aligned) ||
	    ((config->link_count == 0) != (config->links_offset == 0)) ||
	    !l3b_accepted_u32_multiply(
		    config->link_count,
		    sizeof(struct l3b_accepted_module_link_v1),
		    &links_bytes
	    )) {
		return false;
	}
	if (config->link_count == 0) {
		record_end = export_aligned;
	} else if (config->links_offset != export_aligned ||
		   !l3b_accepted_u32_add(
			   config->links_offset, links_bytes, &links_end
		   ) ||
		   !l3b_accepted_u32_align(links_end, &record_end)) {
		return false;
	}
	if (config->record.bytes != record_end ||
	    !l3b_accepted_zero_bytes(
		    (const void *)config, export_end, export_aligned
	    ) ||
	    !l3b_accepted_zero_bytes(
		    (const void *)config,
		    config->link_count == 0 ? export_aligned : links_end,
		    record_end
	    )) {
		return false;
	}
	const struct l3b_accepted_module_link_v1 *links =
		config->link_count == 0
			? NULL
			: (const void *)((const uint8_t *)config +
					 config->links_offset);
	for (uint32_t index = 0; index < config->link_count; ++index) {
		if (!l3b_accepted_name_valid(&links[index].name) ||
		    links[index].incarnation == 0 ||
		    !l3b_accepted_ref_present(links[index].virtual_service)) {
			return false;
		}
	}
	return config->checksum ==
	       l3b_accepted_record_checksum(
		       &config->record,
		       offsetof(struct l3b_accepted_module_config_v1, checksum)
	       );
}

L3B_ACCEPTED_DEFINE_FIXED_RESOLVERS(
	l3b_accepted_module_config,
	l3b_accepted_module_config_v1,
	L3B_ACCEPTED_MODULE_CONFIG_BLOCK,
	L3B_ACCEPTED_MODULE_CONFIG_CLAIM,
	L3B_ACCEPTED_MODULE_CONFIG_ARENA_FORMAT,
	L3B_ACCEPTED_MODULE_CONFIG_ARENA_ROLE,
	L3B_ACCEPTED_MODULE_CONFIG_FORMAT_V1,
	l3b_accepted_module_config_valid
)

#undef L3B_ACCEPTED_DEFINE_FIXED_RESOLVERS

static inline const uint8_t *
l3b_accepted_module_config_export(
	const struct l3b_accepted_module_config_v1 *config
) {
	return (const uint8_t *)config + config->export_offset;
}

static inline const struct l3b_accepted_module_link_v1 *
l3b_accepted_module_config_links(
	const struct l3b_accepted_module_config_v1 *config
) {
	return config->link_count == 0
		       ? NULL
		       : (const void *)((const uint8_t *)config +
					config->links_offset);
}
