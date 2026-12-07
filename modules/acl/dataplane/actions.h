#pragma once
#include <stdint.h>

#define ACTION_ALLOW 0
#define ACTION_DENY 1
#define ACTION_COUNT 2
#define ACTION_CHECK_STATE 3
#define ACTION_CREATE_STATE 4
#define ACTION_LOG 5

#define ACL_MAX_ACTIONS 8
struct acl_target {
	uint64_t actions[ACL_MAX_ACTIONS];
	uint64_t action_count;
	uint64_t counter_id;
};

// Consume consecutive counts and return a terminal verdict if one follows.
//
// Otherwise return -1 and leave the cursor on the next action or at the end.
static inline int
acl_run_stateless(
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
