#pragma once

#include "modules/acl/dataplane/filter_lookup.h"
#include "virtual_service.h"

// Embedded policies have no generation mount. Each slice is one block.
//
// First readers can race. Install each address only once and publish the
// targets after all tables have passed validation.
static inline struct acl_target *
l3b_policy_targets(struct acl_module_config *config) {
	struct acl_target *targets =
		__atomic_load_n(&config->abs_targets, __ATOMIC_ACQUIRE);
	if (targets != NULL) {
		return targets;
	}
	for (struct shm_vmap_desc *desc =
		     ADDR_OF(&config->cp_module.entity.vmaps.first);
	     desc != NULL;
	     desc = ADDR_OF(&desc->next)) {
		const struct shm_vmap_extent *extent = ADDR_OF(&desc->extents);
		if (extent == NULL || extent->extent_count != 1) {
			return NULL;
		}
		void *block = ADDR_OF(&extent->block);
		void *expected = NULL;
		if (block == NULL || (!__atomic_compare_exchange_n(
					      &desc->abs_view,
					      &expected,
					      block,
					      false,
					      __ATOMIC_ACQ_REL,
					      __ATOMIC_ACQUIRE
				      ) &&
				      expected != block)) {
			return NULL;
		}
	}
	if (acl_module_check(config) != 0) {
		return NULL;
	}
	targets = ADDR_OF(&config->targets);
	__atomic_store_n(&config->abs_targets, targets, __ATOMIC_RELEASE);
	return targets;
}

static inline bool
l3b_policy_match(
	struct l3b_virtual_service_object *policy,
	struct packet *packet,
	uint32_t device_id
) {
	struct acl_module_config *config = ADDR_OF(&policy->policy_config);
	if (config == NULL) {
		return false;
	}
	struct acl_target *targets = l3b_policy_targets(config);
	if (targets == NULL) {
		return false;
	}
	struct acl_prepared prepared;
	acl_prepare_lookup(config, device_id, &prepared);
	uint32_t rule = CLASSIFY_RULE_INVALID;
	if (prepared.l2_rule != 0) {
		struct acl_family_batch family;
		family.count = 1;
		family.at[0] = 0;
		family.packets[0] = packet;
		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			family.path[0] = acl_packet_path(packet, IPPROTO_ICMP);
			acl_lookup_family4(config, &prepared, &family, &rule);
		} else {
			family.path[0] =
				acl_packet_path(packet, IPPROTO_ICMPV6);
			acl_lookup_family6(config, &prepared, &family, &rule);
		}
	}
	if (prepared.l2_rule < rule) {
		rule = prepared.l2_rule;
	}
	if (rule >= config->target_count) {
		return false;
	}
	struct acl_target *target = targets + rule;
	for (uint64_t idx = 0; idx < target->action_count; ++idx) {
		switch (target->actions[idx]) {
		case ACTION_ALLOW:
			return true;
		case ACTION_COUNT: {
			uint64_t *counts = ADDR_OF(&policy->policy_counts);
			if (counts == NULL ||
			    target->counter_id >= config->target_count) {
				return false;
			}
			counts += 2 * target->counter_id;
			__atomic_fetch_add(counts, 1, __ATOMIC_RELAXED);
			__atomic_fetch_add(
				counts + 1,
				packet_data_len(packet),
				__ATOMIC_RELAXED
			);
			break;
		}
		default:
			return false;
		}
	}
	return false;
}

// A VS generation can outlive several replacements of its parent's policy.
static inline bool
l3b_policy_allows(
	struct virtual_service *vs, struct packet *packet, uint32_t device_id
) {
	struct l3b_virtual_service_object *record = container_of(
		vs, struct l3b_virtual_service_object, virtual_service
	);
	struct l3b_virtual_service_object *root = ADDR_OF(&record->policy_root);
	if (root == NULL) {
		return false;
	}
	// The switch waits for old worker rounds before retiring their
	// generation.
	struct l3b_virtual_service_object *policy =
		ATOMIC_ADDR_OF(&root->current_policy);
	return policy != NULL && l3b_policy_match(policy, packet, device_id);
}
