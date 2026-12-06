#pragma once

/*
 * Run actions on a matched F22 Service policy while its guards are held.
 *
 * The packet path retains the exact policy and VS descriptor through action
 * execution and counter updates. It accounts for a missing match and denies
 * the packet before calling this runner.
 */

#include <stdbool.h>
#include <stdint.h>

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

struct policy_record;

#include "modules/acl/dataplane/config.h"

#include "modules/l3b/dataplane/policy_counter.h"

// Apply one matched rule to the counter row of the selected VS and worker.
//
// In the F22 compiled policy the target's counter field identifies a rule,
// not a legacy ACL registry entry. The target and match index must come from
// the same guarded match. Every rule requires a binding from the row's
// generation; a COUNT also requires the exact authored tag and room for
// both the packet and byte totals.
static inline bool
l3b_policy_apply(
	const struct acl_target *target,
	uint32_t hit,
	struct packet *packet,
	const struct l3b_counter_view *view,
	const struct l3b_counter_binding *bindings,
	uint64_t binding_count,
	const struct l3b_policy_tag *policy_tags,
	uint64_t policy_tag_count
) {
	if (target == NULL) {
		// No matched rule: the same verdict as a denial.
		return false;
	}
	// The rule's own field names the rule the matcher hit. A field
	// that names another rule would select that rule's binding row
	// and count into the wrong counter.
	if (target->counter_id != (uint64_t)hit) {
		return false;
	}
	// The publication must carry this rule, and the view must be the
	// generation the publication belongs to: a stale layout resolves
	// nothing.
	if (bindings == NULL || view == NULL ||
	    (uint64_t)hit >= binding_count ||
	    bindings[hit].generation != view->generation) {
		return false;
	}
	for (uint64_t idx = 0; idx < target->action_count; ++idx) {
		switch (target->actions[idx]) {
		case ACTION_COUNT: {
			// No binding for this COUNT: refuse without a write.
			uint64_t *slot = l3b_policy_counter_slot(
				view,
				bindings,
				binding_count,
				hit,
				policy_tags,
				policy_tag_count
			);
			if (slot == NULL) {
				return false;
			}
			slot[0] += 1;
			slot[1] += packet_data_len(packet);
			break;
		}
		case ACTION_ALLOW:
			return true;
		case ACTION_DENY:
			return false;
		default:
			// CHECK_STATE/CREATE_STATE/LOG are outside the F22
			// subset (fwstate/log contexts excluded by contract
			// section 14); fail closed.
			return false;
		}
	}
	// COUNT-only rule: does not continue to the next rule.
	return false;
}
