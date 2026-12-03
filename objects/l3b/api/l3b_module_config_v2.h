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
