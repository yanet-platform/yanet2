#pragma once

/*
 * F22 native policy matcher, callable from the l3b dataplane.
 *
 * Read-only consumer of the retained compiled policy record (Publisher
 * direction, D01): it interprets NOTHING itself — network predicates
 * resolve through the producer-compiled lib/classify artifacts
 * (classify_net4_lookup / classify_net6_lookup / rule_table_get), the
 * rule actions are the ACL module's own struct acl_target. This is the
 * read-side twin of the Publisher direction's acl_match_addresses
 * (modules/acl/api/unconditional.h there, which also carries the
 * compile side); reconcile on integration.
 *
 * Supported record formats (the retained-policy formats the current
 * arena actually carries):
 *
 *   - tag 0x50544C31, compressed: only the explicit-empty encoding is
 *     supported; the matcher returns NULL (no match — the caller's
 *     no-match semantics deny, which is the empty-program behavior);
 *   - tag 0x50544C33, native arena: address-differentiated rules only —
 *     the current arena format embeds the address classifiers and the
 *     rule target array, but no transport predicates. The producer's
 *     acceptance must guarantee embedded rules carry no proto/port/
 *     fragment predicates (contract section 14 subset) until the format
 *     grows; this matcher makes no network/port interpretation of its
 *     own.
 *
 * Fail closed everywhere: any malformed record, unknown tag, address
 * miss with no fallback, or out-of-range rule index yields NULL, which
 * the caller treats as no-match (deny).
 *
 * Precondition (the coordinator's guarded-acquire side): `record` is
 * the resolved allocation, held valid for the whole call; `extent` is
 * its confirmed byte size.
 */

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include <rte_byteorder.h>
#include <rte_ether.h>
#include <rte_ip.h>

#include "common/network.h"

#include "lib/classify/classify.h"
#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/rule_table.h"
#include "lib/dataplane/packet/packet.h"

#include "modules/acl/dataplane/config.h"

#include "objects/l3b/api/l3b_allocation.h"

// Retained policy record tags (Publisher direction, prepared_policy.h).
#define L3B_POLICY_RECORD_COMPRESSED_EMPTY UINT32_C(0x50544C31)
#define L3B_POLICY_RECORD_NATIVE_ARENA UINT32_C(0x50544C33)

/*
 * Compiled address-match view (mirror of struct acl_addresses in the
 * Publisher direction's modules/acl/api/unconditional.h; the producer
 * compiles the net4/net6 source/destination classifiers and the join
 * table, the fallback is the first fully source-less rule).
 */
struct l3b_policy_addresses {
	struct classify_attr_net4 src4;
	struct classify_attr_net4 dst4;
	struct classify_attr_net6 src6;
	struct classify_attr_net6 dst6;
	struct rule_table table4;
	struct rule_table table6;
	uint32_t fallback;
	bool has4;
	bool has6;
};

// Native L2 projection of an unconditional-only policy (unused by this
// matcher — kept so the arena layout matches the Publisher direction
// byte for byte).
struct l3b_policy_unconditional {
	struct classify_attr_device device;
	struct vline rules;
};

// Retained allocation prefix, every record (static-asserted at 16).
struct l3b_policy_record {
	struct l3b_allocation_header allocation;
	uint32_t tag;
	uint32_t bytes;
	uint8_t data[];
};

// Native arena: the prefix, the offsets, and the embedded compiled
// views; the acl_target rule array lives at actions_offset.
struct l3b_policy_arena {
	struct l3b_allocation_header allocation;
	uint32_t tag;
	uint32_t bytes;
	uint64_t input_offset;
	uint64_t actions_offset;
	uint32_t rule_count;
	uint32_t reserved;
	struct l3b_policy_unconditional compiled;
	struct l3b_policy_addresses networks;
	/*
	 * The Publisher direction continues with the arena's own allocator
	 * and memory context; this matcher never reaches past `networks`,
	 * so the trailing layout does not concern it.
	 */
};

_Static_assert(
	offsetof(struct l3b_policy_record, data) == 16,
	"policy record prefix size"
);

// Address match over the compiled views — the read-side twin of
// acl_match_addresses (same join, same fallback semantics).
static inline uint32_t
l3b_policy_match_addresses(
	const struct l3b_policy_addresses *addresses,
	bool v6,
	const uint8_t *src,
	const uint8_t *dst
) {
	uint32_t s, d, hit = FILTER_RULE_INVALID;
	if (v6 && addresses->has6) {
		classify_net6_lookup(&addresses->src6, src, &s, 1);
		classify_net6_lookup(&addresses->dst6, dst, &d, 1);
		hit = rule_table_get(&addresses->table6, s, d);
	} else if (!v6 && addresses->has4) {
		uint32_t a, b;
		memcpy(&a, src, NET4_LEN);
		memcpy(&b, dst, NET4_LEN);
		classify_net4_lookup(&addresses->src4, &a, &s, 1);
		classify_net4_lookup(&addresses->dst4, &b, &d, 1);
		hit = rule_table_get(&addresses->table4, s, d);
	}
	return hit < addresses->fallback ? hit : addresses->fallback;
}

// Validates the compressed explicit-empty encoding (the Publisher
// direction's compile_empty_policy compressed branch): three
// length-prefixed chunks of 1..256 bytes and a 1,0 trailer.
static inline bool
l3b_policy_compressed_is_empty(
	const struct l3b_policy_record *record,
	size_t extent
) {
	if (extent < sizeof(*record) ||
	    record->bytes > extent - sizeof(*record)) {
		return false;
	}
	size_t left = record->bytes;
	const uint8_t *cursor = record->data;
	for (unsigned idx = 0; idx < 3; ++idx) {
		if (left < 2) {
			return false;
		}
		size_t chunk = ((size_t)cursor[0] << 8) | cursor[1];
		if (chunk == 0 || chunk > 256 || chunk > left - 2) {
			return false;
		}
		cursor += 2 + chunk;
		left -= 2 + chunk;
	}
	return left == 2 && cursor[0] == 1 && cursor[1] == 0;
}

/*
 * l3b_acl_policy_match selects the first-match native rule target for
 * one packet. Returns the rule's acl_target, or NULL for no match
 * (empty policy, address miss without fallback, malformed record) —
 * the caller denies on NULL. IPv6 packets resolve through the net6
 * views when the policy has them; an IPv6 packet against an IPv4-only
 * policy falls to the fallback, mirroring the native no-missing-family-
 * wildcard rule.
 */
static inline const struct acl_target *
l3b_acl_policy_match(
	const struct l3b_policy_record *record,
	size_t extent,
	const struct packet *packet
) {
	if (record == NULL || extent < sizeof(*record)) {
		return NULL;
	}

	if (record->tag == L3B_POLICY_RECORD_COMPRESSED_EMPTY) {
		// The only supported compressed content is the explicit
		// empty policy: no targets exist. Malformed records deny
		// through the same NULL.
		(void)l3b_policy_compressed_is_empty(record, extent);
		return NULL;
	}

	if (record->tag != L3B_POLICY_RECORD_NATIVE_ARENA ||
	    extent < offsetof(struct l3b_policy_arena, networks) +
			     sizeof(struct l3b_policy_addresses)) {
		return NULL;
	}
	const struct l3b_policy_arena *arena =
		(const struct l3b_policy_arena *)record;

	// Empty arena: the explicit-empty program, deny-all.
	if (arena->rule_count == 0 ||
	    arena->rule_count > (UINT32_MAX - 1) / 2) {
		return NULL;
	}
	if (arena->actions_offset <
		    offsetof(struct l3b_policy_arena, networks) +
			    sizeof(struct l3b_policy_addresses) ||
	    arena->actions_offset % _Alignof(struct acl_target) != 0 ||
	    arena->actions_offset > extent ||
	    arena->rule_count >
		    (extent - arena->actions_offset) / sizeof(struct acl_target)) {
		return NULL;
	}
	const struct acl_target *targets =
		(const struct acl_target *)((const uint8_t *)arena +
					    arena->actions_offset);

	const struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);
	const uint8_t *network = rte_pktmbuf_mtod_offset(
		mbuf, const uint8_t *, packet->network_header.offset
	);

	bool v6;
	const uint8_t *src;
	const uint8_t *dst;
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		const struct rte_ipv4_hdr *ip4 =
			(const struct rte_ipv4_hdr *)network;
		v6 = false;
		src = (const uint8_t *)&ip4->src_addr;
		dst = (const uint8_t *)&ip4->dst_addr;
	} else if (packet->network_header.type ==
		   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		const struct rte_ipv6_hdr *ip6 =
			(const struct rte_ipv6_hdr *)network;
		v6 = true;
		src = (const uint8_t *)&ip6->src_addr;
		dst = (const uint8_t *)&ip6->dst_addr;
	} else {
		return NULL;
	}

	uint32_t hit =
		l3b_policy_match_addresses(&arena->networks, v6, src, dst);
	if (hit == FILTER_RULE_INVALID || hit >= arena->rule_count) {
		return NULL;
	}
	return &targets[hit];
}
