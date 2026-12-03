#pragma once

/*
 * F22 service-policy junction, consumer side.
 *
 * The compiled Service policy is produced and owned outside this module by
 * the Publisher direction (D01): a retained allocation whose common prefix
 * is `struct policy_record` (tag 0x50544C31, or 0x50544C33 for the native
 * arena embedding `struct acl_unconditional` + `struct acl_addresses` +
 * the `struct acl_target` rule array — see
 * modules/l3b/internal/authority/prepared_policy.h in the Publisher
 * worktree). This header deliberately defines NO rule/network/port format
 * of its own: the compiled root and its interpretation are ACL-native.
 *
 * The packet-path junction is the MISSING producer side (D01/OQ-8); its
 * exact contract is pinned in
 * yanet2-extra/reviews/l3b-f22-policy-junction-handoff-2026-11-24.md.
 * Schematically the packet path will be:
 *
 *	switch (l3b_policy_binding_state(virtual_service)) {
 *	case L3B_POLICY_BINDING_ABSENT:
 *		break; // proven legacy/unbound: continue without policy
 *	case L3B_POLICY_BINDING_PRESENT:
 *		const struct l3b_policy_record *policy =
 *			l3b_policy_acquire(&virtual_service->policy_ref);
 *		bool admitted = policy != NULL && l3b_policy_apply(
 *			l3b_acl_policy_match(policy, packet),
 *			packet, counters);
 *		l3b_policy_release(...);
 *		if (!admitted)
 *			return -1;
 *		break;
 *	case L3B_POLICY_BINDING_UNKNOWN:
 *		return -1; // fail closed: never process without the ACL
 *	}
 *
 * Lifetime invariant at the junction: `policy_ref` is written before the
 * object generation is published and never changed in place; the ref
 * (location, identity) names one exact allocation — a reused location
 * with a different identity never satisfies an old ref — and it is
 * resolved under the generation guard for the whole read, never
 * dereferenced as a raw control-plane address in the separately mapped
 * dataplane. Zero location means no policy binding — but only on objects
 * created by this layout. The binding query distinguishes three states
 * and MUST run before the first access to `policy_ref`: proven absent
 * (confirmed legacy layout or a zero ref on a confirmed-format object),
 * confirmed present (exact ref — proceed to acquire), and UNKNOWN —
 * fail closed (deny); an unconfirmed format is never treated as an
 * absent binding, because processing without the ACL is unacceptable
 * when a policy could have been assigned. An allocation extent alone
 * proves neither the layout generation nor field initialization. Reclamation goes only through the
 * generation-gated free after both Go readers and C generations drain
 * (the retainedHandle / `l3b_module_config_free` two-leg pattern).
 */

#include <stdbool.h>
#include <stdint.h>

#include "lib/counters/counters.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

// Producer-owned compiled policy record (Publisher direction, D01).
struct l3b_policy_record;

#include "modules/acl/dataplane/config.h"

// l3b_policy_apply runs the action sequence of one first-matched native
// rule against a packet, in the matched VS counter context. COUNT actions
// before the terminal add packets and bytes (packet_data_len, the ACL
// module's own convention) through the caller's counter storage at
// target->counter_id (COUNTER_INVALID never counts). ACTION_ALLOW admits;
// ACTION_DENY, a stateful/log action outside the F22 subset, or a
// sequence without a terminal (COUNT-only rule) all deny. The first
// terminal ends the sequence: actions after it are not executed.
//
// shortcut: this is the embedded-runner twin of acl_run_stateless from
// modules/acl/dataplane/actions.h in the Publisher direction; switch to
// that helper once the ACL embedded-invocation accessor (OQ-8) lands.
static inline bool
l3b_policy_apply(
	const struct acl_target *target,
	struct packet *packet,
	struct counter_storage *counters
) {
	for (uint64_t idx = 0; idx < target->action_count; ++idx) {
		switch (target->actions[idx]) {
		case ACTION_COUNT:
			if (target->counter_id != COUNTER_INVALID) {
				uint64_t *slot =
					counter_get_address(target->counter_id, counters);
				slot[0] += 1;
				slot[1] += packet_data_len(packet);
			}
			break;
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
