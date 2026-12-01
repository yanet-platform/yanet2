#pragma once

/*
 * F22 native policy matcher core, callable from the l3b dataplane and
 * from publisher-side joint checks.
 *
 * Read-only consumer of the retained compiled policy record produced by
 * the Publisher direction: the record and arena types, the address
 * classifiers, and acl_match_addresses come from the producer headers
 * (modules/l3b/internal/authority/prepared_policy.h and
 * modules/acl/api/unconditional.h) — this header defines NO policy
 * format of its own. Network predicates resolve through the
 * producer-compiled lib/classify artifacts via the producer's own
 * acl_match_addresses; rule actions are the ACL module's struct
 * acl_target.
 *
 * Deliberately free of DPDK and packet dependencies: the core works on
 * an already-extracted (v6, src, dst) triple, so readers without mbuf
 * access — joint verification against a retained publication — enter
 * here. The packet wrapper lives in policy_match.h.
 *
 * Supported record content (what the current arena format carries):
 * the producer compiles one of two shapes under the native-arena tag —
 * address-differentiated rules (acl_compile_addresses fills
 * networks.has4/has6) or an unconditional policy projected onto L2
 * (acl_compile_unconditional fills compiled). The matcher dispatches
 * on the producer-written has4/has6 flags — never on memory content —
 * and resolves each shape through the producer's own projection
 * (acl_match_addresses / acl_match_l2_rule). No network/port
 * interpretation of its own.
 *
 * Fail closed everywhere: any malformed record, unknown tag,
 * out-of-range rule index, target with action_count past its bounded
 * actions array, or a shape mismatch yields NULL, which the caller
 * treats as no-match (deny).
 *
 * Precondition (the coordinator's guarded-acquire side): `record` is
 * the resolved allocation, held valid for the whole call; `extent` is
 * its confirmed byte size. All accesses to the returned acl_target
 * happen inside the same hold.
 */

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "objects/l3b/api/l3b_allocation.h"

#include "modules/acl/api/unconditional.h"
#include "modules/acl/dataplane/config.h"
// prepared_policy.h uses l3b_allocation_{header,ref} without including
// their header (the Publisher tree gets them transitively through the
// catalogue includes) — the dependency must precede it here.
#include "modules/l3b/internal/authority/prepared_policy.h"

// Record tags, unified with the Publisher direction
// (prepared_policy.h / the block-1 publication path — keep in sync).
#define L3B_POLICY_RECORD_COMPRESSED_EMPTY UINT32_C(0x50544C31)
#define L3B_POLICY_RECORD_NATIVE_ARENA UINT32_C(0x50544C33)

/*
 * l3b_acl_policy_match_addresses_hit selects the first-match native rule
 * target for one already-extracted address pair (v6 flag plus the
 * network-order source and destination addresses) and reports the index
 * of the rule it hit. Returns the rule's acl_target, or NULL for no
 * match (empty policy, address miss without fallback, malformed record)
 * — the caller denies on NULL. IPv6 addresses resolve through the net6
 * views when the policy has them; IPv6 against an IPv4-only policy falls
 * to the fallback, mirroring the native no-missing-family-wildcard rule.
 *
 * The hit is the rule's index in the arena: the rule's own field must
 * name it, so the caller can cross-check the two. The hit is written only
 * on a successful match: a NULL result leaves it untouched, so a caller
 * must not read it after a miss.
 */
static inline const struct acl_target *
l3b_acl_policy_match_addresses_hit(
	const struct policy_record *record,
	size_t extent,
	bool v6,
	const uint8_t *src,
	const uint8_t *dst,
	uint32_t *hit_out
) {
	if (record == NULL || extent < sizeof(*record)) {
		return NULL;
	}

	if (record->tag == L3B_POLICY_RECORD_COMPRESSED_EMPTY) {
		// The only supported compressed content is the explicit
		// empty policy: no targets exist (validated by the producer
		// at acceptance).
		return NULL;
	}

	if (record->tag != L3B_POLICY_RECORD_NATIVE_ARENA ||
	    extent < sizeof(struct native_policy_arena)) {
		return NULL;
	}
	const struct native_policy_arena *arena =
		(const struct native_policy_arena *)record;

	// The arena format requires a nonzero rule_count (validated by
	// the producer at acceptance); zero rules is not a valid record.
	if (arena->rule_count == 0 ||
	    arena->rule_count > (UINT32_MAX - 1) / 2) {
		return NULL;
	}
	// Same bounds the producer's acceptance checks
	// (prepared_policy.h): targets sit past the full arena inside the
	// same retained allocation.
	if (arena->actions_offset < sizeof(*arena) ||
	    arena->actions_offset % _Alignof(struct acl_target) != 0 ||
	    arena->actions_offset > extent ||
	    arena->rule_count > (extent - arena->actions_offset) /
					sizeof(struct acl_target)) {
		return NULL;
	}
	const struct acl_target *targets =
		(const struct acl_target *)((const uint8_t *)arena +
					    arena->actions_offset);

	// The producer knows its compile shape from the input grammar; the
	// reader only has the arena bytes, where has4/has6 are the flags
	// acl_compile_addresses sets when it fills the classifiers. An
	// arena with neither flag is the unconditional shape — resolve it
	// through the producer's L2 projection, exactly as the producer's
	// own acceptance preview does (policy_reservation_linux.c).
	//
	// The L2 projection is device-keyed in the ACL grammar, but the
	// device id here is irrelevant for a producer-compiled arena:
	// acl_compile_unconditional compiles WILDCARD rules (it discards the
	// authored predicates), so the projection resolves the first rule
	// for every device, and the approved l3b grammar rejects device and
	// vlan predicates before publication
	// (modules/l3b/controlplane/l3bpb/v2/native_rules.go). The id 0
	// matches the producer's acceptance preview and its reader twin
	// (prepared_pair_linux.go); the ACL runtime resolves the same
	// projection with the packet's module device id
	// (modules/acl/dataplane/filter_lookup.h) — irrelevant while every
	// unconditional rule is a wildcard.
	uint32_t hit;
	if (arena->networks.has4 || arena->networks.has6) {
		hit = acl_match_addresses(&arena->networks, v6, src, dst);
	} else {
		hit = acl_match_l2_rule(
			&arena->compiled.device, 0, &arena->compiled.rules
		);
	}
	if (hit == FILTER_RULE_INVALID || hit >= arena->rule_count) {
		return NULL;
	}
	// The matched target is consumed through its bounded actions array;
	// a corrupted count must not read past the retained record.
	if (targets[hit].action_count > ACL_MAX_ACTIONS) {
		return NULL;
	}
	if (hit_out != NULL) {
		*hit_out = hit;
	}
	return &targets[hit];
}

/*
 * l3b_acl_policy_match_addresses is the same match without the hit: the
 * publisher-side joint checks need only the target.
 */
static inline const struct acl_target *
l3b_acl_policy_match_addresses(
	const struct policy_record *record,
	size_t extent,
	bool v6,
	const uint8_t *src,
	const uint8_t *dst
) {
	return l3b_acl_policy_match_addresses_hit(
		record, extent, v6, src, dst, NULL
	);
}
