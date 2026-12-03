#pragma once

#include "l3b_object_records.h"

/* One local chain: one Service, one VS and its retained O09 successor.
 *
 * The VS F30 includes the actual slot count of the one-real chain.
 * They do not bound production requests. Larger appends still have to pass
 * exact planning against the provisioned arena.
 */
enum {
	L3B_V2_LOCAL_SERVICE_F30_BYTES = 18,
	L3B_V2_LOCAL_VS_F30_BYTES = 84,
	L3B_V2_LOCAL_REAL_COUNT = 1,
	L3B_V2_LOCAL_VS_VERSIONS = 2,
	L3B_V2_LOCAL_SERVICE_BYTES = sizeof(struct l3b_role_arena) +
				     ((sizeof(struct l3b_service_record_v1) +
				       L3B_V2_LOCAL_SERVICE_F30_BYTES + 7) &
				      ~7u),
	L3B_V2_LOCAL_VS_BYTES =
		sizeof(struct l3b_role_arena) +
		L3B_V2_LOCAL_VS_VERSIONS * sizeof(struct l3b_vs_record_v1),
	L3B_V2_LOCAL_PAYLOAD_BYTES =
		sizeof(struct l3b_role_arena) +
		L3B_V2_LOCAL_VS_VERSIONS *
			(((sizeof(struct l3b_vs_payload_v1) +
			   L3B_V2_LOCAL_VS_F30_BYTES + 7) &
			  ~7u) +
			 L3B_V2_LOCAL_REAL_COUNT *
				 sizeof(struct l3b_vs_real_state_row)),
};

_Static_assert(L3B_V2_LOCAL_SERVICE_BYTES == 248, "local Service extent");
_Static_assert(L3B_V2_LOCAL_VS_BYTES == 632, "local VS extent");
_Static_assert(L3B_V2_LOCAL_PAYLOAD_BYTES == 424, "local payload extent");
