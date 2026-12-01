#pragma once

#include <string.h>

#include "common/filter_views.h"
#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/rule_table.h"

struct acl_address_rule {
	struct filter_net4s src4, dst4;
	struct filter_net6s src6, dst6;
};
struct acl_addresses {
	struct classify_attr_net4 src4, dst4;
	struct classify_attr_net6 src6, dst6;
	struct rule_table table4, table6;
	uint32_t fallback;
	bool has4, has6;
};
int
acl_compile_addresses(
	struct memory_context *,
	const struct acl_address_rule *,
	uint32_t,
	struct acl_addresses *
);

static inline uint32_t
acl_match_addresses(
	const struct acl_addresses *policy,
	bool v6,
	const uint8_t *source,
	const uint8_t *destination
) {
	uint32_t source_class;
	uint32_t destination_class;
	uint32_t hit = FILTER_RULE_INVALID;
	if (v6 && policy->has6) {
		classify_net6_lookup(&policy->src6, source, &source_class, 1);
		classify_net6_lookup(
			&policy->dst6, destination, &destination_class, 1
		);
		hit = rule_table_get(
			&policy->table6, source_class, destination_class
		);
	} else if (!v6 && policy->has4) {
		uint32_t source4;
		uint32_t destination4;
		memcpy(&source4, source, sizeof(source4));
		memcpy(&destination4, destination, sizeof(destination4));
		classify_net4_lookup(&policy->src4, &source4, &source_class, 1);
		classify_net4_lookup(
			&policy->dst4, &destination4, &destination_class, 1
		);
		hit = rule_table_get(
			&policy->table4, source_class, destination_class
		);
	}
	return hit < policy->fallback ? hit : policy->fallback;
}

// Native L2 projection for policies containing only unconditional terminals.
struct acl_unconditional {
	struct classify_attr_device device;
	struct vline rules;
};

int
acl_compile_unconditional(
	struct memory_context *, uint32_t, struct acl_unconditional *
);

static inline uint32_t
acl_match_l2_rule(
	const struct classify_attr_device *attr,
	uint32_t id,
	const struct vline *rules
) {
	uint32_t cls = vline_get(
		(struct vline *)&attr->line, id < attr->line.size ? id : 0
	);
	return vline_get((struct vline *)rules, cls);
}
