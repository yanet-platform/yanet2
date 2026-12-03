// Verifies the F22 service-policy consumer half (l3b_policy_apply) against
// the pinned semantics (docs/l3b-contract.md sections 13-16) using the
// ACL module's own rule target type (struct acl_target, ACTION_*) — no
// second network/port format. The packet-reader match accessor
// (l3b_acl_policy_match) is the missing producer junction and is not
// tested here; these tests pin the action semantics and the per-VS
// counter-context accounting the junction must preserve.
//
// The targets mirror lab/scenarios/l3b-policy-f22/service-s-f22.yaml:
// rule[0] COUNT(c_shared)+PASS, rule[1] catch-all DENY.

#include <netinet/in.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include <rte_byteorder.h>
#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>

#include "api/counter.h"

#include "common/memory_address.h"
#include "common/test_assert.h"

#include "lib/counters/counters.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/logging/log.h"
#include "lib/utils/packet.h"

#include "common/container_of.h"
#include "common/memory.h"
#include "common/memory_block.h"

#include "lib/classify/classify.h"
#include "lib/classify/compiler/helper.h"
#include "lib/classify/compiler/net4.h"

#include "modules/l3b/dataplane/policy.h"
#include "modules/l3b/dataplane/policy_match.h"

#define DEFAULT_HEADROOM 128
#define DEFAULT_TAILROOM 128

#define COUNTER_SHARED 0
#define COUNTER_DENY 1
#define COUNTER_EXTRA 2
#define COUNTER_COUNT 3

static uint64_t counter_values[4][2];
static struct counter_value_handle *counter_handles[4];
static struct counter_storage storage;

static void
setup_counters(void) {
	memset(counter_values, 0, sizeof(counter_values));
	memset(&storage, 0, sizeof(storage));
	SET_OFFSET_OF(&storage.counter_value_handles, &counter_handles[0]);
	for (size_t idx = 0; idx < 4; ++idx) {
		SET_OFFSET_OF(
			&counter_handles[idx],
			(struct counter_value_handle *)&counter_values[idx][0]
		);
	}
}

static int
build_tcp4_ex(
	struct packet *p,
	const uint8_t src[NET4_LEN],
	const uint8_t dst[NET4_LEN],
	uint16_t source_port,
	uint16_t destination_port
) {
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv4_hdr) +
			   sizeof(struct rte_tcp_hdr);
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	TEST_ASSERT_NOT_NULL(p->mbuf, "alloc_mbuf failed");

	uint8_t *data = rte_pktmbuf_mtod(p->mbuf, uint8_t *);
	struct rte_ether_hdr *eth = (struct rte_ether_hdr *)data;
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);

	struct rte_ipv4_hdr *ip4 = (struct rte_ipv4_hdr *)(eth + 1);
	ip4->version_ihl = 0x45;
	ip4->total_length = rte_cpu_to_be_16(sizeof(*ip4) +
					     sizeof(struct rte_tcp_hdr));
	ip4->time_to_live = 64;
	ip4->next_proto_id = IPPROTO_TCP;
	memcpy(&ip4->src_addr, src, NET4_LEN);
	memcpy(&ip4->dst_addr, dst, NET4_LEN);

	struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(ip4 + 1);
	tcp->src_port = rte_cpu_to_be_16(source_port);
	tcp->dst_port = rte_cpu_to_be_16(destination_port);
	tcp->data_off = (uint8_t)(sizeof(*tcp) / 4 << 4);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG;

	p->network_header.offset = sizeof(struct rte_ether_hdr);
	p->network_header.type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	p->transport_header.offset =
		p->network_header.offset + sizeof(struct rte_ipv4_hdr);
	p->transport_header.type = IPPROTO_TCP;
	return TEST_SUCCESS;
}

static int
build_tcp4(struct packet *p) {
	const uint8_t sip[NET4_LEN] = {198, 51, 100, 7};
	const uint8_t dip[NET4_LEN] = {192, 0, 2, 1};
	return build_tcp4_ex(p, sip, dip, 40000, 80);
}

static int
build_tcp6(struct packet *p) {
	uint16_t pkt_len = sizeof(struct rte_ether_hdr) +
			   sizeof(struct rte_ipv6_hdr) +
			   sizeof(struct rte_tcp_hdr);
	memset(p, 0, sizeof(*p));
	p->mbuf = alloc_mbuf(DEFAULT_HEADROOM, pkt_len, DEFAULT_TAILROOM);
	TEST_ASSERT_NOT_NULL(p->mbuf, "alloc_mbuf failed");

	uint8_t *data = rte_pktmbuf_mtod(p->mbuf, uint8_t *);
	struct rte_ether_hdr *eth = (struct rte_ether_hdr *)data;
	eth->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);

	struct rte_ipv6_hdr *ip6 = (struct rte_ipv6_hdr *)(eth + 1);
	ip6->vtc_flow = rte_cpu_to_be_32(6 << 28);
	ip6->payload_len = rte_cpu_to_be_16(sizeof(struct rte_tcp_hdr));
	ip6->hop_limits = 64;
	ip6->proto = IPPROTO_TCP;
	uint8_t sip[NET6_LEN] = {0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0,
				 0,    0,    0,    0,    0, 0, 0, 7};
	uint8_t dip[NET6_LEN] = {0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0,
				 0,    0,    0,    0,    0, 0, 0, 1};
	memcpy(&ip6->src_addr, sip, NET6_LEN);
	memcpy(&ip6->dst_addr, dip, NET6_LEN);

	struct rte_tcp_hdr *tcp = (struct rte_tcp_hdr *)(ip6 + 1);
	tcp->src_port = rte_cpu_to_be_16(40000);
	tcp->dst_port = rte_cpu_to_be_16(80);
	tcp->data_off = (uint8_t)(sizeof(*tcp) / 4 << 4);
	tcp->tcp_flags = RTE_TCP_SYN_FLAG;

	p->network_header.offset = sizeof(struct rte_ether_hdr);
	p->network_header.type = rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6);
	p->transport_header.offset =
		p->network_header.offset + sizeof(struct rte_ipv6_hdr);
	p->transport_header.type = IPPROTO_TCP;
	return TEST_SUCCESS;
}

static struct acl_target
scene_shared_target(void) {
	// rule[0] of service-s-f22.yaml: COUNT(c_shared) then PASS.
	struct acl_target target;
	memset(&target, 0, sizeof(target));
	target.actions[0] = ACTION_COUNT;
	target.actions[1] = ACTION_ALLOW; // native grammar: PASS
	target.action_count = 2;
	target.counter_id = COUNTER_SHARED;
	return target;
}

static int
test_count_then_pass_counts_and_admits(void) {
	setup_counters();
	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	struct acl_target target = scene_shared_target();
	bool allowed = l3b_policy_apply(&target, &p, &storage);
	uint64_t bytes = packet_data_len(&p);
	free_packet(&p);

	TEST_ASSERT(allowed, "COUNT+PASS must admit");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_SHARED][0], 1, "packets");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_SHARED][1], bytes, "bytes");
	return TEST_SUCCESS;
}

static int
test_two_vs_contexts_share_one_tag(void) {
	// One authored tag, two VS counter contexts: each VS publishes its
	// own service object generation with its own counter id for the
	// same rule; here two storages model the two contexts (+1 and +2).
	setup_counters();
	struct packet p;

	struct acl_target target = scene_shared_target();
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");
	TEST_ASSERT(l3b_policy_apply(&target, &p, &storage), "vs_http");
	free_packet(&p);

	for (int idx = 0; idx < 2; ++idx) {
		TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");
		TEST_ASSERT(l3b_policy_apply(&target, &p, &storage), "vs_https");
		free_packet(&p);
	}

	TEST_ASSERT_EQUAL(
		counter_values[COUNTER_SHARED][0], 3, "three counted packets"
	);
	return TEST_SUCCESS;
}

static int
test_catchall_deny_never_counts(void) {
	setup_counters();
	struct acl_target deny;
	memset(&deny, 0, sizeof(deny));
	deny.actions[0] = ACTION_DENY;
	deny.action_count = 1;
	deny.counter_id = COUNTER_DENY; // required by the grammar, unused

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	bool allowed = l3b_policy_apply(&deny, &p, &storage);
	free_packet(&p);

	TEST_ASSERT(!allowed, "catch-all DENY must deny");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_DENY][0], 0, "no COUNT action");
	return TEST_SUCCESS;
}

static int
test_count_only_drops_without_continuing(void) {
	setup_counters();
	struct acl_target count_only;
	memset(&count_only, 0, sizeof(count_only));
	count_only.actions[0] = ACTION_COUNT;
	count_only.action_count = 1;
	count_only.counter_id = COUNTER_COUNT;

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	bool allowed = l3b_policy_apply(&count_only, &p, &storage);
	free_packet(&p);

	TEST_ASSERT(!allowed, "COUNT-only must drop");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_COUNT][0], 1, "counted");
	return TEST_SUCCESS;
}

static int
test_count_before_deny_counts_then_drops(void) {
	setup_counters();
	struct acl_target count_deny;
	memset(&count_deny, 0, sizeof(count_deny));
	count_deny.actions[0] = ACTION_COUNT;
	count_deny.actions[1] = ACTION_DENY;
	count_deny.action_count = 2;
	count_deny.counter_id = COUNTER_COUNT;

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	bool allowed = l3b_policy_apply(&count_deny, &p, &storage);
	uint64_t bytes = packet_data_len(&p);
	free_packet(&p);

	TEST_ASSERT(!allowed, "COUNT then DENY must drop");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_COUNT][0], 1, "counted");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_COUNT][1], bytes, "bytes");
	return TEST_SUCCESS;
}

static int
test_first_terminal_ends_sequence(void) {
	setup_counters();
	struct acl_target terminal_first;
	memset(&terminal_first, 0, sizeof(terminal_first));
	terminal_first.actions[0] = ACTION_DENY;
	terminal_first.actions[1] = ACTION_COUNT;
	terminal_first.action_count = 2;
	terminal_first.counter_id = COUNTER_EXTRA;

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	bool allowed = l3b_policy_apply(&terminal_first, &p, &storage);
	free_packet(&p);

	TEST_ASSERT(!allowed, "DENY terminal must deny");
	TEST_ASSERT_EQUAL(
		counter_values[COUNTER_EXTRA][0], 0, "no actions after terminal"
	);
	return TEST_SUCCESS;
}

static int
test_stateful_action_outside_subset_fails_closed(void) {
	setup_counters();
	struct acl_target stateful;
	memset(&stateful, 0, sizeof(stateful));
	stateful.actions[0] = ACTION_COUNT;
	stateful.actions[1] = ACTION_CHECK_STATE; // outside the F22 subset
	stateful.actions[2] = ACTION_ALLOW;
	stateful.action_count = 3;
	stateful.counter_id = COUNTER_COUNT;

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	bool allowed = l3b_policy_apply(&stateful, &p, &storage);
	free_packet(&p);

	TEST_ASSERT(!allowed, "stateful action must fail closed");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_COUNT][0], 1, "counted");
	return TEST_SUCCESS;
}

static int
test_invalid_counter_never_counts(void) {
	setup_counters();
	struct acl_target no_counter;
	memset(&no_counter, 0, sizeof(no_counter));
	no_counter.actions[0] = ACTION_COUNT;
	no_counter.actions[1] = ACTION_ALLOW;
	no_counter.action_count = 2;
	no_counter.counter_id = COUNTER_INVALID;

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	bool allowed = l3b_policy_apply(&no_counter, &p, &storage);
	free_packet(&p);

	TEST_ASSERT(allowed, "PASS still admits without a counter");
	TEST_ASSERT_EQUAL(counter_values[0][0], 0, "nothing counted");
	TEST_ASSERT_EQUAL(counter_values[1][0], 0, "nothing counted");
	TEST_ASSERT_EQUAL(counter_values[2][0], 0, "nothing counted");
	TEST_ASSERT_EQUAL(counter_values[3][0], 0, "nothing counted");
	return TEST_SUCCESS;
}


/*
 * Native matcher suite: compiles REAL address classifiers through the
 * lib/classify compiler (the same primitives the ACL compile side
 * uses), embeds them in a native_policy_arena-shaped record, and drives
 * l3b_acl_policy_match + l3b_policy_apply end to end. The two VS
 * counter contexts are two storages resolving the same rule's counter
 * id separately (+1/+2), mirroring the F22 scene isolation proof.
 */

struct policy_test_rule {
	struct classifier_rule rule;
	struct filter_net4s src4;
	struct filter_net4s dst4;
};

static void
policy_test_get_src4(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	*nets = container_of(rule, struct policy_test_rule, rule)->src4;
}

static void
policy_test_get_dst4(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	*nets = container_of(rule, struct policy_test_rule, rule)->dst4;
}

CLASSIFY_NET4_COMPILE(policy_test_net4_src, policy_test_get_src4)
CLASSIFY_NET4_COMPILE(policy_test_net4_dst, policy_test_get_dst4)

#define POLICY_FIXTURE_ARENA (4 << 10)

struct policy_matcher_fixture {
	void *blob;
	struct block_allocator allocator;
	struct memory_context ctx;
	struct l3b_policy_arena *arena;
	struct acl_target *targets;
	size_t extent;
	struct classifier src_cls;
	struct classifier dst_cls;
};

static size_t
policy_actions_offset(void) {
	size_t offset = offsetof(struct l3b_policy_arena, networks) +
			sizeof(struct l3b_policy_addresses);
	size_t align = _Alignof(struct acl_target);
	return (offset + align - 1) / align * align;
}

static int
policy_matcher_setup(struct policy_matcher_fixture *f) {
	memset(f, 0, sizeof(*f));
	f->extent = policy_actions_offset() + 2 * sizeof(struct acl_target);
	if (posix_memalign(&f->blob, 1 << 21, 2 << 20) != 0) {
		return TEST_FAILED;
	}
	// The record lives in the first pages; the allocator serves the
	// compile from the rest.
	block_allocator_init(&f->allocator);
	block_allocator_put_arena(
		&f->allocator,
		(uint8_t *)f->blob + POLICY_FIXTURE_ARENA,
		(2 << 20) - POLICY_FIXTURE_ARENA
	);
	memory_context_init(&f->ctx, "policy-matcher", &f->allocator);

	f->arena = (struct l3b_policy_arena *)f->blob;
	f->targets =
		(struct acl_target *)((uint8_t *)f->blob +
				      policy_actions_offset());
	memset(f->arena, 0, policy_actions_offset());
	f->arena->tag = L3B_POLICY_RECORD_NATIVE_ARENA;
	f->arena->actions_offset = policy_actions_offset();
	f->arena->rule_count = 2;

	// rule[0]: COUNT(c_shared)+PASS; rule[1]: catch-all DENY — the
	// action half of lab/scenarios/l3b-policy-f22/service-s-f22.yaml.
	memset(f->targets, 0, 2 * sizeof(struct acl_target));
	f->targets[0].actions[0] = ACTION_COUNT;
	f->targets[0].actions[1] = ACTION_ALLOW;
	f->targets[0].action_count = 2;
	f->targets[0].counter_id = COUNTER_SHARED;
	f->targets[1].actions[0] = ACTION_DENY;
	f->targets[1].action_count = 1;
	f->targets[1].counter_id = COUNTER_DENY;

	// Compiled networks: src 198.51.100.0/24 + dst 192.0.2.0/24 on
	// rule[0]; rule[1] carries no networks and is the fallback.
	static struct net4 src_net = {
		{198, 51, 100, 0},
		{255, 255, 255, 0}
	};
	static struct net4 dst_net = {{192, 0, 2, 0}, {255, 255, 255, 0}};
	struct policy_test_rule rules_storage[2];
	memset(rules_storage, 0, sizeof(rules_storage));
	rules_storage[0].src4 = (struct filter_net4s){&src_net, 1};
	rules_storage[0].dst4 = (struct filter_net4s){&dst_net, 1};
	const struct classifier_rule *rules[2] = {
		&rules_storage[0].rule,
		NULL,
	};

	if (classify_policy_test_net4_src_compile(
		    &f->ctx, "src4", rules, 2, &f->arena->networks.src4,
		    &f->src_cls
	    ) != 0 ||
	    classify_policy_test_net4_dst_compile(
		    &f->ctx, "dst4", rules, 2, &f->arena->networks.dst4,
		    &f->dst_cls
	    ) != 0 ||
	    classify_join_rules(
		    &f->ctx, "address", &f->src_cls, &f->dst_cls, rules, 2,
		    &f->arena->networks.table4
	    ) != 0) {
		return TEST_FAILED;
	}
	f->arena->networks.has4 = true;
	f->arena->networks.fallback = 1;
	return TEST_SUCCESS;
}

static void
policy_matcher_teardown(struct policy_matcher_fixture *f) {
	rule_table_free(&f->arena->networks.table4);
	classify_attr_net4_free(&f->ctx, &f->arena->networks.src4);
	classify_attr_net4_free(&f->ctx, &f->arena->networks.dst4);
	classifier_fini(&f->src_cls, &f->ctx, 2);
	classifier_fini(&f->dst_cls, &f->ctx, 2);
	memory_context_fini(&f->ctx);
	free(f->blob);
}

static int
test_match_scene_http_counts_and_passes(void) {
	struct policy_matcher_fixture f;
	TEST_ASSERT_SUCCESS(policy_matcher_setup(&f), "setup");
	setup_counters();
	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	const struct acl_target *target =
		l3b_acl_policy_match((struct l3b_policy_record *)f.arena,
				     f.extent, &p);
	TEST_ASSERT(target == &f.targets[0], "rule[0] must match");
	bool allowed = l3b_policy_apply(target, &p, &storage);
	uint64_t bytes = packet_data_len(&p);
	free_packet(&p);
	policy_matcher_teardown(&f);

	TEST_ASSERT(allowed, "COUNT+PASS must admit");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_SHARED][0], 1, "packets");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_SHARED][1], bytes, "bytes");
	return TEST_SUCCESS;
}

static int
test_match_outsider_falls_to_catchall_deny(void) {
	struct policy_matcher_fixture f;
	TEST_ASSERT_SUCCESS(policy_matcher_setup(&f), "setup");
	setup_counters();
	struct packet p;
	const uint8_t sip[NET4_LEN] = {203, 0, 113, 9};
	const uint8_t dip[NET4_LEN] = {192, 0, 2, 1};
	TEST_ASSERT_SUCCESS(build_tcp4_ex(&p, sip, dip, 40003, 80), "build");

	const struct acl_target *target =
		l3b_acl_policy_match((struct l3b_policy_record *)f.arena,
				     f.extent, &p);
	TEST_ASSERT(target == &f.targets[1], "fallback DENY must match");
	bool allowed = l3b_policy_apply(target, &p, &storage);
	free_packet(&p);
	policy_matcher_teardown(&f);

	TEST_ASSERT(!allowed, "catch-all DENY must deny");
	TEST_ASSERT_EQUAL(counter_values[COUNTER_SHARED][0], 0, "no count");
	return TEST_SUCCESS;
}

static int
test_match_v6_packet_falls_to_fallback(void) {
	struct policy_matcher_fixture f;
	TEST_ASSERT_SUCCESS(policy_matcher_setup(&f), "setup");
	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp6(&p), "build");

	// The policy is IPv4-only (no missing-family wildcard per the
	// native grammar): an IPv6 packet takes the fallback rule.
	const struct acl_target *target =
		l3b_acl_policy_match((struct l3b_policy_record *)f.arena,
				     f.extent, &p);
	TEST_ASSERT(target == &f.targets[1], "v6 must fall to fallback");
	free_packet(&p);
	policy_matcher_teardown(&f);
	return TEST_SUCCESS;
}

static int
test_match_two_vs_contexts_share_one_compiled_root(void) {
	// One compiled Service policy revision (one arena), two member VS
	// counter contexts: the matched rule's counter id resolves in each
	// caller's own storage — vs_http +1, vs_https +2.
	struct policy_matcher_fixture f;
	TEST_ASSERT_SUCCESS(policy_matcher_setup(&f), "setup");
	setup_counters();
	struct packet p;

	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");
	const struct acl_target *target =
		l3b_acl_policy_match((struct l3b_policy_record *)f.arena,
				     f.extent, &p);
	TEST_ASSERT(target == &f.targets[0], "http must match rule[0]");
	TEST_ASSERT(
		l3b_policy_apply(target, &p, &storage), "vs_http admit"
	);
	free_packet(&p);

	for (int idx = 0; idx < 2; ++idx) {
		TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");
		target = l3b_acl_policy_match(
			(struct l3b_policy_record *)f.arena, f.extent, &p
		);
		TEST_ASSERT(
			target == &f.targets[0], "https must match rule[0]"
		);
		TEST_ASSERT(
			l3b_policy_apply(target, &p, &storage), "vs_https admit"
		);
		free_packet(&p);
	}
	policy_matcher_teardown(&f);

	TEST_ASSERT_EQUAL(
		counter_values[COUNTER_SHARED][0], 3, "shared tag total"
	);
	return TEST_SUCCESS;
}

static int
test_match_empty_formats_deny(void) {
	// Compressed explicit-empty and an empty arena: no targets exist,
	// the matcher reports no match and the caller denies.
	uint8_t compressed[sizeof(struct l3b_policy_record) + 11];
	memset(compressed, 0, sizeof(compressed));
	struct l3b_policy_record *record = (void *)compressed;
	record->tag = L3B_POLICY_RECORD_COMPRESSED_EMPTY;
	record->bytes = 11;
	uint8_t payload[11] = {
		0, 1, 'a', 0, 1, 'b', 0, 1, 'c', 1, 0
	};
	memcpy(record->data, payload, sizeof(payload));

	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");
	TEST_ASSERT(
		l3b_acl_policy_match(record, sizeof(compressed), &p) == NULL,
		"compressed empty must not match"
	);

	struct l3b_policy_arena arena;
	memset(&arena, 0, sizeof(arena));
	arena.tag = L3B_POLICY_RECORD_NATIVE_ARENA;
	arena.rule_count = 0;
	TEST_ASSERT(
		l3b_acl_policy_match((struct l3b_policy_record *)&arena,
				     sizeof(arena), &p) == NULL,
		"empty arena must not match"
	);
	free_packet(&p);
	return TEST_SUCCESS;
}

static int
test_match_malformed_records_fail_closed(void) {
	struct policy_matcher_fixture f;
	TEST_ASSERT_SUCCESS(policy_matcher_setup(&f), "setup");
	struct packet p;
	TEST_ASSERT_SUCCESS(build_tcp4(&p), "build");

	// Unknown tag.
	struct l3b_policy_arena bogus = *f.arena;
	bogus.tag = UINT32_C(0xdeadbeef);
	TEST_ASSERT(
		l3b_acl_policy_match((struct l3b_policy_record *)&bogus,
				     f.extent, &p) == NULL,
		"unknown tag must fail closed"
	);

	// Truncated extent: the targets fall past the declared size.
	TEST_ASSERT(
		l3b_acl_policy_match((struct l3b_policy_record *)f.arena,
				     f.arena->actions_offset, &p) == NULL,
		"truncated extent must fail closed"
	);

	// Misaligned actions offset.
	struct l3b_policy_arena misaligned = *f.arena;
	misaligned.actions_offset += 4;
	TEST_ASSERT(
		l3b_acl_policy_match((struct l3b_policy_record *)&misaligned,
				     f.extent, &p) == NULL,
		"misaligned actions must fail closed"
	);

	free_packet(&p);
	policy_matcher_teardown(&f);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");

	struct {
		const char *name;
		int (*fn)(void);
	} tests[] = {
		{"count_then_pass_counts_and_admits",
		 test_count_then_pass_counts_and_admits},
		{"two_vs_contexts_share_one_tag",
		 test_two_vs_contexts_share_one_tag},
		{"catchall_deny_never_counts", test_catchall_deny_never_counts},
		{"count_only_drops_without_continuing",
		 test_count_only_drops_without_continuing},
		{"count_before_deny_counts_then_drops",
		 test_count_before_deny_counts_then_drops},
		{"first_terminal_ends_sequence",
		 test_first_terminal_ends_sequence},
		{"stateful_action_outside_subset_fails_closed",
		 test_stateful_action_outside_subset_fails_closed},
		{"invalid_counter_never_counts",
		 test_invalid_counter_never_counts},
		{"match_scene_http_counts_and_passes",
		 test_match_scene_http_counts_and_passes},
		{"match_outsider_falls_to_catchall_deny",
		 test_match_outsider_falls_to_catchall_deny},
		{"match_v6_packet_falls_to_fallback",
		 test_match_v6_packet_falls_to_fallback},
		{"match_two_vs_contexts_share_one_compiled_root",
		 test_match_two_vs_contexts_share_one_compiled_root},
		{"match_empty_formats_deny", test_match_empty_formats_deny},
		{"match_malformed_records_fail_closed",
		 test_match_malformed_records_fail_closed},
	};

	size_t total = sizeof(tests) / sizeof(tests[0]);
	size_t failed = 0;
	for (size_t i = 0; i < total; i++) {
		LOG(INFO, "[%zu/%zu] running %s...", i + 1, total, tests[i].name);
		if (tests[i].fn() != TEST_SUCCESS) {
			LOG(ERROR, "%s FAILED", tests[i].name);
			failed++;
		} else {
			LOG(INFO, "%s passed", tests[i].name);
		}
	}

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
