#pragma once
#include "modules/acl/api/unconditional.h"
#include "modules/acl/dataplane/config.h"
#include "modules/l3b/dataplane/policy_counter.h"

struct native_policy_arena {
	struct l3b_allocation_header allocation;
	uint32_t tag, bytes;
	uint64_t input_offset, actions_offset, tags_offset;
	uint32_t rule_count;
	struct acl_unconditional compiled;
	struct acl_addresses networks;
	struct block_allocator allocator;
	struct memory_context context;
};

struct policy_record {
	struct l3b_allocation_header allocation;
	uint32_t tag, bytes;
	uint8_t data[];
};
_Static_assert(
	offsetof(struct policy_record, data) == 16, "policy record prefix"
);

// The explicit empty ACL has no targets. Every lookup takes ACL's no-match
// branch (one no-match counter increment and a drop, not a matched deny).
struct empty_policy_program {
	struct l3b_allocation_ref binding;
	uint32_t no_match_action, counter_words_per_worker;
};

static inline bool
compile_empty_policy(
	const struct policy_record *p,
	size_t extent,
	struct l3b_allocation_ref binding,
	struct empty_policy_program *out
) {
	if (extent >= sizeof(struct native_policy_arena) &&
	    p->tag == UINT32_C(0x50544c33)) {
		const struct native_policy_arena *a = (const void *)p;
		if (!a->rule_count || a->rule_count > (UINT32_MAX - 1) / 2 ||
		    a->actions_offset < sizeof(*a) ||
		    a->actions_offset % _Alignof(struct acl_target) ||
		    a->actions_offset > extent ||
		    a->rule_count > (extent - a->actions_offset) /
					    sizeof(struct acl_target) ||
		    a->tags_offset < sizeof(*a) ||
		    a->tags_offset % _Alignof(struct l3b_policy_tag) ||
		    a->tags_offset > extent ||
		    a->rule_count > (extent - a->tags_offset) /
					    sizeof(struct l3b_policy_tag)) {
			return false;
		}
		const struct l3b_policy_tag *tags =
			(const void *)((const uint8_t *)a + a->tags_offset);
		for (uint32_t i = 0; i < a->rule_count; i++) {
			if (!tags[i].value[0] ||
			    strnlen(tags[i].value, COUNTER_NAME_LEN) >=
				    COUNTER_NAME_LEN) {
				return false;
			}
		}
		// The classifier is embedded at a fixed offset within this
		// exact retained allocation.
		*out = (struct empty_policy_program
		){binding, ACTION_DENY, 1 + 2 * a->rule_count};
		return true;
	}
	if (extent < sizeof(*p) || p->tag != UINT32_C(0x50544c31) ||
	    p->bytes > extent - sizeof(*p)) {
		return false;
	}
	size_t n = p->bytes;
	const uint8_t *v = p->data;
	for (unsigned i = 0; i < 3; i++) {
		if (n < 2) {
			return false;
		}
		size_t len = ((size_t)v[0] << 8) | v[1];
		if (!len || len > 256 || len > n - 2) {
			return false;
		}
		v += 2 + len;
		n -= 2 + len;
	}
	if (n != 2 || v[0] != 1 || v[1] != 0) {
		return false;
	}
	*out = (struct empty_policy_program){binding, ACTION_DENY, 1};
	return true;
}

// Consume consecutive counts and return a terminal verdict if one follows.
//
// Otherwise return -1 and leave the cursor on the next action or at the end.
static inline int
l3b_policy_run_stateless(
	const struct acl_target *target,
	uint64_t *i,
	uint64_t *counters,
	uint64_t bytes
) {
	while (*i < target->action_count) {
		uint64_t action = target->actions[*i];
		if (action == ACTION_ALLOW || action == ACTION_DENY) {
			return (int)action;
		}
		if (action != ACTION_COUNT) {
			break;
		}
		counters[0]++;
		counters[1] += bytes;
		++*i;
	}
	return -1;
}
