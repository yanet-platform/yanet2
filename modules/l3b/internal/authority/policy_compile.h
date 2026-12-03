#pragma once

// The l3b policy reservation compiles its address rules with the shared
// classify compilers. The go-native line removed the acl control-plane
// library that owned this compile path, so the l3b-local equivalents live
// here, behind the same semantics: a discard-only arena that transfers no
// output from a failed build to readers.

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "common/container_of.h"
#include "modules/acl/api/unconditional.h"

#include "lib/classify/classify.h"
#include "lib/classify/compiler/device.h"
#include "lib/classify/compiler/helper.h"
#include "lib/classify/compiler/net4.h"
#include "lib/classify/compiler/net6.h"

// One compile wrapper: the classifier rule header plus the address views the
// compilers consume.
struct acl_rule {
	struct classifier_rule rule;

	struct filter_devices devices;

	struct filter_net4s src_net4s;
	struct filter_net4s dst_net4s;
	struct filter_net6s src_net6s;
	struct filter_net6s dst_net6s;
};

static inline void
acl_rule_get_devices(
	const struct classifier_rule *rule, struct filter_devices *devices
) {
	const struct acl_rule *acl_rule =
		container_of(rule, struct acl_rule, rule);
	*devices = acl_rule->devices;
}

static inline void
acl_rule_get_net4_srcs(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	const struct acl_rule *acl_rule =
		container_of(rule, struct acl_rule, rule);
	*nets = acl_rule->src_net4s;
}

static inline void
acl_rule_get_net4_dsts(
	const struct classifier_rule *rule, struct filter_net4s *nets
) {
	const struct acl_rule *acl_rule =
		container_of(rule, struct acl_rule, rule);
	*nets = acl_rule->dst_net4s;
}

static inline void
acl_rule_get_net6_srcs(
	const struct classifier_rule *rule, struct filter_net6s *nets
) {
	const struct acl_rule *acl_rule =
		container_of(rule, struct acl_rule, rule);
	*nets = acl_rule->src_net6s;
}

static inline void
acl_rule_get_net6_dsts(
	const struct classifier_rule *rule, struct filter_net6s *nets
) {
	const struct acl_rule *acl_rule =
		container_of(rule, struct acl_rule, rule);
	*nets = acl_rule->dst_net6s;
}

CLASSIFY_DEVICE_COMPILE(acl_device, acl_rule_get_devices)
CLASSIFY_NET4_COMPILE(acl_net4_src, acl_rule_get_net4_srcs)
CLASSIFY_NET4_COMPILE(acl_net4_dst, acl_rule_get_net4_dsts)
CLASSIFY_NET6_COMPILE(acl_net6_src, acl_rule_get_net6_srcs)
CLASSIFY_NET6_COMPILE(acl_net6_dst, acl_rule_get_net6_dsts)

// Compiles count wildcard rules into the unconditional L2 classifier.
static inline int
l3b_policy_compile_unconditional(
	struct memory_context *ctx,
	uint32_t count,
	struct acl_unconditional *out
) {
	if (!count) {
		return -1;
	}
	struct acl_rule wildcard = {};
	const struct classifier_rule **rules = calloc(count, sizeof(*rules));
	if (!rules) {
		return -1;
	}
	for (uint32_t i = 0; i < count; i++) {
		rules[i] = &wildcard.rule;
	}
	struct classifier stage = {0};
	int rc = classify_acl_device_compile(
		ctx, "l2:device", rules, count, &out->device, &stage
	);
	if (!rc) {
		rc = classify_decode(
			ctx, "l2:rules", &stage, rules, count, &out->rules
		);
		classifier_fini(&stage, ctx, count);
		if (rc) {
			classify_attr_device_free(ctx, &out->device);
		}
	}
	free(rules);
	return rc;
}

// Discard-only arena: no output from a failed build is transferred to readers.
static inline int
l3b_policy_compile_addresses(
	struct memory_context *ctx,
	const struct acl_address_rule *in,
	uint32_t count,
	struct acl_addresses *out
) {
	struct acl_rule *storage = calloc(count, sizeof(*storage));
	const struct classifier_rule **rules = calloc(count, sizeof(*rules));
	int rc = -1;
	if (!storage || !rules) {
		goto end;
	}
	out->fallback = FILTER_RULE_INVALID;
	struct net4 any4 = {0};
	struct net6 any6 = {0};
	for (uint32_t i = 0; i < count; i++) {
		storage[i].src_net4s = in[i].src4;
		storage[i].dst_net4s = in[i].dst4;
		storage[i].src_net6s = in[i].src6;
		storage[i].dst_net6s = in[i].dst6;
		if (!in[i].src4.count && in[i].dst4.count) {
			storage[i].src_net4s = (struct filter_net4s){&any4, 1};
		}
		if (!in[i].src6.count && in[i].dst6.count) {
			storage[i].src_net6s = (struct filter_net6s){&any6, 1};
		}
		if (!storage[i].src_net4s.count &&
		    !storage[i].src_net6s.count &&
		    out->fallback == FILTER_RULE_INVALID) {
			out->fallback = i;
		}
	}
	for (unsigned family = 4; family <= 6; family += 2) {
		bool any = false;
		for (uint32_t i = 0; i < count; i++) {
			rules[i] = (family == 4 ? storage[i].src_net4s.count
						: storage[i].src_net6s.count)
					   ? &storage[i].rule
					   : NULL;
			any |= rules[i] != NULL;
		}
		if (!any) {
			continue;
		}
		struct classifier src = {0}, dst = {0};
		if (family == 4) {
			if (classify_acl_net4_src_compile(
				    ctx, "src4", rules, count, &out->src4, &src
			    ) ||
			    classify_acl_net4_dst_compile(
				    ctx, "dst4", rules, count, &out->dst4, &dst
			    )) {
				goto end;
			}
		} else if (classify_acl_net6_src_compile(
				   ctx, "src6", rules, count, &out->src6, &src
			   ) ||
			   classify_acl_net6_dst_compile(
				   ctx, "dst6", rules, count, &out->dst6, &dst
			   )) {
			goto end;
		}
		if (classify_join_rules(
			    ctx,
			    "address",
			    &src,
			    &dst,
			    rules,
			    count,
			    family == 4 ? &out->table4 : &out->table6
		    )) {
			goto end;
		}
		classifier_fini(&src, ctx, count);
		classifier_fini(&dst, ctx, count);
		if (family == 4) {
			out->has4 = true;
		} else {
			out->has6 = true;
		}
	}
	rc = 0;
end:
	free(storage);
	free(rules);
	return rc;
}
