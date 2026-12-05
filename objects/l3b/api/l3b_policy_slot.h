#pragma once

#include "l3b_pool.h"

#define L3B_POLICY_GUARDS_PER_WORKER 6
#define L3B_POLICY_CONTROL_GUARDS 4

enum l3b_policy_slot_state {
	L3B_POLICY_SLOT_UNKNOWN = 0,
	L3B_POLICY_SLOT_ABSENT,
	L3B_POLICY_SLOT_BOUND,
};

struct l3b_policy_read_slot {
	enum l3b_policy_slot_state state;
	struct l3b_pool_view pool;
	struct l3b_allocation_ref vs;
	struct l3b_root_guard *guards[L3B_POLICY_GUARDS_PER_WORKER];
	uint64_t *adoption_receipt;
	uint64_t worker;
};
