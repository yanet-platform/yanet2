#include "config.h"

#include <errno.h>
#include <stdbool.h>
#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>

#include "filter_lookup.h"

#include "lib/controlplane/config/econtext.h"
#include "lib/dataplane/pipeline/schedule.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/pipeline.h"

/*
 * The packets of one address family inside a batch, in batch order.
 *
 * A family packet keeps the position it holds in the batch, so the rule
 * the family yields for it lands next to the rules of the other packets.
 */
struct forward_family {
	struct packet *packets[FORWARD_HANDLE_MAX_BATCH];
	uint32_t positions[FORWARD_HANDLE_MAX_BATCH];
	uint32_t core_classes[FORWARD_HANDLE_MAX_BATCH];
	uint32_t net_classes[FORWARD_HANDLE_MAX_BATCH];
	uint32_t count;
};

static inline uint32_t
forward_first(uint32_t l2, uint32_t family) {
	return family < l2 ? family : l2;
}

/*
 * Folds the rules of one family into the rules of the batch.
 *
 * The family root joint holds the rule of every core and network pair
 * class, so the family costs one lookup per packet. The rule of a
 * packet is the first of its l2 rule and its family rule; the invalid
 * rule never wins.
 */
static inline void
forward_merge_family(
	const struct value_rows *root_joint,
	const struct forward_family *family,
	uint32_t *actions
) {
	const struct value_rows rows = *root_joint;
	for (uint32_t idx = 0; idx < family->count; ++idx) {
		const uint32_t rule = value_rows_get(
			&rows,
			family->core_classes[idx],
			family->net_classes[idx]
		);
		uint32_t *action = &actions[family->positions[idx]];
		*action = forward_first(*action, rule);
	}
}

/*
 * Places one run: consecutive packets that matched the same rule.
 *
 * The rule is charged before the routing decides where its packets go,
 * so a dropped one is charged the same as a routed one. A packet no
 * rule matched goes on through the chain.
 */
static void
forward_route_run(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct forward_target *target,
	struct packet **packets,
	uint32_t count
) {
	if (target == NULL) {
		packet_front_output_run(packet_front, packets, count);
		return;
	}

	uint64_t bytes = 0;
	for (uint32_t idx = 0; idx < count; ++idx) {
		bytes += packet_data_len(packets[idx]);
	}

	uint64_t *counters = counter_get_address(
		target->counter_id, module_ectx->abs_counter_storage
	);
	counters[0] += count;
	counters[1] += bytes;

	struct module_device_target *device_target =
		module_ectx_device_target(module_ectx, target->device_id);
	if (device_target == NULL) {
		packet_front_drop_run(packet_front, packets, count);
		return;
	}

	if (target->mode == FORWARD_MODE_IN) {
		module_ectx_route_input_run(
			module_ectx,
			packet_front,
			device_target->abs_input_entry,
			packets,
			count
		);
	} else if (target->mode == FORWARD_MODE_OUT) {
		module_ectx_route_output_run(
			module_ectx,
			packet_front,
			device_target->abs_output_entry,
			packets,
			count
		);
	} else {
		packet_front_output_run(packet_front, packets, count);
	}
}

// For a single core class and a single IPv6 source class both rows
// are fixed. The fallback wins unless an earlier IPv6 rule matches.
struct forward_dst6 {
	struct classify_net6_roots dst;
	const uint32_t *pairs;
	const uint32_t *rules;
	uint32_t fallback;
};

// Only the selected handler reads this context's private buffer.
union forward_plan {
	struct forward_prepared full;
	struct forward_dst6 dst6;
	struct forward_target *constant;
};

enum forward_path {
	FORWARD_CONSTANT,
	FORWARD_L2,
	FORWARD_DST6,
	FORWARD_NO_NETWORKS,
	FORWARD_NET4,
	FORWARD_NET6,
	FORWARD_BOTH,
};

static inline uint32_t
forward_lookup_dst6(
	const struct forward_dst6 *plan, struct packet **packets, uint32_t idx
) {
	if (packets[idx]->network_header.type !=
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
		return plan->fallback;
	}
	uint32_t dst = classify_net6_lookup_addr(
		&plan->dst, fwd_packet_net6_dst(packets, idx)
	);
	return forward_first(plan->fallback, plan->rules[plan->pairs[dst]]);
}

// Each entry point supplies a compile-time path. Only families that
// need address lookups get scratch arrays and a separate merge pass.
static inline __attribute__((always_inline)) void
forward_process(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	enum forward_path path
) {
	struct forward_module_config *forward_config = container_of(
		module_ectx->abs_cp_module,
		struct forward_module_config,
		cp_module
	);
	const union forward_plan *plan = module_ectx->abs_module_prepared;
	const struct forward_prepared *prepared = &plan->full;
	const bool net4 = path == FORWARD_BOTH || path == FORWARD_NET4;
	const bool net6 = path == FORWARD_BOTH || path == FORWARD_NET6;

	// The scratch holds one fixed batch of the input front.
	//
	// A front handed to the handler has no size ceiling: routed fronts
	// accumulate packets from other entries and cloning modules grow
	// them further. The burst is processed batch by batch: a batch
	// leaves the input list as it is taken, and its verdict routes
	// exactly the packets the classification covered, so the remainder
	// of the input list stays listed for the next iteration.
	struct packet *packets[FORWARD_HANDLE_MAX_BATCH];

	// The rule of every packet of the batch: the l2 rule it starts
	// with, kept down to the rule of its family.
	uint32_t actions[FORWARD_HANDLE_MAX_BATCH];

	struct forward_family family4;
	struct forward_family family6;

	uint32_t count;
	while ((count = packet_front_dequeue_input(
			packet_front, packets, FORWARD_HANDLE_MAX_BATCH
		)) != 0) {
		if (path == FORWARD_CONSTANT) {
			forward_route_run(
				module_ectx,
				packet_front,
				plan->constant,
				packets,
				count
			);
			continue;
		}

		family4.count = 0;
		family6.count = 0;
		for (uint32_t idx = 0; idx < count; ++idx) {
			if (path == FORWARD_DST6) {
				actions[idx] = forward_lookup_dst6(
					&plan->dst6, packets, idx
				);
				continue;
			}

			struct packet *packet = packets[idx];
			const uint32_t core_class =
				prepared->core_by_vlan[packet->vlan];
			actions[idx] = vline_get(
				&forward_config->filter_vlan.rule_map,
				core_class
			);
			if (path == FORWARD_L2) {
				continue;
			}

			// The family filters share the core classification:
			// each keeps the core class of its packets to combine
			// with the network pair classes.
			struct forward_family *family = NULL;
			if (packet->network_header.type ==
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
				if (!net4) {
					actions[idx] = forward_first(
						actions[idx],
						prepared->root4_joint
							.base[core_class]
					);
					continue;
				}
				family = &family4;
			} else if (packet->network_header.type ==
				   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
				if (!net6) {
					actions[idx] = forward_first(
						actions[idx],
						prepared->root6_joint
							.base[core_class]
					);
					continue;
				}
				family = &family6;
			}
			if (family == NULL) {
				continue;
			}

			family->packets[family->count] = packet;
			family->positions[family->count] = idx;
			family->core_classes[family->count] = core_class;
			++family->count;
		}

		if (net4 && family4.count != 0) {
			fwd_classify_net4(
				prepared,
				(const struct packet **)family4.packets,
				family4.net_classes,
				family4.count
			);
			forward_merge_family(
				&prepared->root4_joint, &family4, actions
			);
		}

		if (net6 && family6.count != 0) {
			fwd_classify_net6(
				prepared,
				(const struct packet **)family6.packets,
				family6.net_classes,
				family6.count
			);
			forward_merge_family(
				&prepared->root6_joint, &family6, actions
			);
		}

		// The packets that matched the same rule and sit next to one
		// another move together.
		uint32_t begin = 0;
		while (begin < count) {
			const uint32_t action = actions[begin];
			uint32_t end = begin + 1;
			while (end < count && actions[end] == action) {
				++end;
			}

			struct forward_target *target = NULL;
			if (action != CLASSIFY_RULE_INVALID) {
				target = ADDR_OF(&forward_config->targets) +
					 action;
			}
			forward_route_run(
				module_ectx,
				packet_front,
				target,
				packets + begin,
				end - begin
			);

			begin = end;
		}
	}
}

#define FORWARD_HANDLER(name, path)                                            \
	static void name(                                                      \
		struct dp_worker *worker,                                      \
		struct module_ectx *ctx,                                       \
		struct packet_front *front                                     \
	) {                                                                    \
		(void)worker;                                                  \
		forward_process(ctx, front, path);                             \
	}

FORWARD_HANDLER(forward_handle_packets, FORWARD_BOTH)
FORWARD_HANDLER(forward_handle_net4, FORWARD_NET4)
FORWARD_HANDLER(forward_handle_net6, FORWARD_NET6)
FORWARD_HANDLER(forward_handle_no_networks, FORWARD_NO_NETWORKS)
FORWARD_HANDLER(forward_handle_l2, FORWARD_L2)
FORWARD_HANDLER(forward_handle_dst6, FORWARD_DST6)
FORWARD_HANDLER(forward_handle_constant, FORWARD_CONSTANT)

#undef FORWARD_HANDLER

struct forward_module {
	struct module module;
};

static int
forward_bind_constant(
	struct module_ectx *ctx,
	struct forward_module_config *config,
	uint32_t rule
) {
	if (rule != CLASSIFY_RULE_INVALID && rule >= config->target_count) {
		return -EINVAL;
	}
	union forward_plan *plan = ctx->abs_module_prepared;
	plan->constant = rule == CLASSIFY_RULE_INVALID
				 ? NULL
				 : ADDR_OF_NONNULL(&config->targets) + rule;
	ctx->handler = forward_handle_constant;
	return 0;
}

// A one-column root removes the address lookup, not the family rule.
// Only a winning L2 rule on every VLAN removes the family test too.
static int
forward_bind_flat(
	struct module_ectx *ctx,
	struct forward_module_config *config,
	bool single_core
) {
	union forward_plan *plan = ctx->abs_module_prepared;
	const struct forward_prepared *prepared = &plan->full;
	struct vline *rules = &config->filter_vlan.rule_map;
	const uint32_t fallback = vline_get(rules, prepared->core_by_vlan[0]);
	bool constant = true;
	const uint32_t count = single_core ? 1 : FORWARD_VLAN_COUNT;
	// Adjacent VLANs in one range need only one set of rule reads.
	uint32_t previous = UINT32_MAX;
	for (uint32_t vlan = 0; vlan < count; ++vlan) {
		uint32_t core = prepared->core_by_vlan[vlan];
		if (core == previous) {
			continue;
		}
		previous = core;
		uint32_t l2 = vline_get(rules, core);
		if (prepared->root4_joint.base[core] < l2 ||
		    prepared->root6_joint.base[core] < l2) {
			ctx->handler = forward_handle_no_networks;
			return 0;
		}
		constant &= l2 == fallback;
	}
	if (!constant) {
		ctx->handler = forward_handle_l2;
		return 0;
	}
	return forward_bind_constant(ctx, config, fallback);
}

// Check the row before indexing the decoder or either root. Its
// extrema also prove whether every VLAN reaches the same core.
static int
forward_bind(struct module_ectx *ctx, struct forward_module_config *config) {
	union forward_plan *plan = ctx->abs_module_prepared;
	const struct forward_prepared *prepared = &plan->full;
	uint32_t low = UINT32_MAX;
	uint32_t high = 0;
	for (uint32_t vlan = 0; vlan < FORWARD_VLAN_COUNT; ++vlan) {
		uint32_t core = prepared->core_by_vlan[vlan];
		low = core < low ? core : low;
		high = core > high ? core : high;
	}
	if (high >= config->filter_vlan.rule_map.size) {
		return -EINVAL;
	}

	// Nothing can precede rule zero, even in a multi-column root.
	if (low == high && vline_get(&config->filter_vlan.rule_map, low) == 0) {
		return forward_bind_constant(ctx, config, 0);
	}

	const bool net4 = prepared->root4_joint.h_dim != 1;
	const bool net6 = prepared->root6_joint.h_dim != 1;
	if (!net4 && !net6) {
		return forward_bind_flat(ctx, config, low == high);
	}
	if (!net4 && low == high && config->classifier_net6.joint.v_dim == 1) {
		uint32_t l2 = vline_get(&config->filter_vlan.rule_map, low);
		if (prepared->root4_joint.base[low] >= l2) {
			const struct forward_dst6 dst6 = {
				.dst = prepared->dst6,
				.pairs = prepared->nets6_joint.base,
				.rules = value_rows_row(
					&prepared->root6_joint, low
				),
				.fallback = l2,
			};
			plan->dst6 = dst6;
			ctx->handler = forward_handle_dst6;
			return 0;
		}
	}
	if (!net4) {
		ctx->handler = forward_handle_net6;
	} else if (!net6) {
		ctx->handler = forward_handle_net4;
	} else {
		ctx->handler = forward_handle_packets;
	}
	return 0;
}

// Resolve and bind each new context before its worker can see it.
// The module commit has checked the storage common to all devices.
static int
forward_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	union forward_plan *plan = module_ectx->abs_module_prepared;
	if (plan == NULL) {
		return -EINVAL;
	}
	struct forward_prepared *prepared = &plan->full;

	struct forward_module_config *config = container_of(
		cp_module, struct forward_module_config, cp_module
	);
	const struct fwd_classifier_net4 *net4 = &config->classifier_net4;
	const struct fwd_classifier_net6 *net6 = &config->classifier_net6;
	prepared->src4 = classify_net4_root_of(&net4->src_attr);
	prepared->dst4 = classify_net4_root_of(&net4->dst_attr);
	prepared->src6 = classify_net6_roots_of(&net6->src_attr);
	prepared->dst6 = classify_net6_roots_of(&net6->dst_attr);
	prepared->nets4_joint = value_table_rows(&net4->joint);
	prepared->nets6_joint = value_table_rows(&net6->joint);
	prepared->root4_joint =
		value_table_rows(&config->filter_ip4.root_joint);
	prepared->root6_joint =
		value_table_rows(&config->filter_ip6.root_joint);

	const struct fwd_classifier_core *core = &config->classifier_core;
	const struct value_rows core_joint = value_table_rows(&core->joint);
	const uint32_t dev_class = fwd_lookup_device(
		&core->dev_attr, module_ectx->module_device_id
	);
	if (dev_class >= core->joint.v_dim) {
		return -EINVAL;
	}
	prepared->core_by_vlan = value_rows_row(&core_joint, dev_class);
	return forward_bind(module_ectx, config);
}

// Refuses the generation when a table or a tree of the module does not hold
// its elements.
static int
forward_module_commit(
	struct dp_config *dp_config, struct cp_module *cp_module
) {
	(void)dp_config;

	const struct forward_module_config *config = container_of(
		cp_module, struct forward_module_config, cp_module
	);
	const struct value_table *joints[] = {
		&config->classifier_core.joint,
		&config->classifier_net4.joint,
		&config->classifier_net6.joint,
		&config->filter_ip4.root_joint,
		&config->filter_ip6.root_joint,
	};
	for (size_t idx = 0; idx < sizeof(joints) / sizeof(joints[0]); ++idx) {
		if (joints[idx]->v_dim == 0 || joints[idx]->h_dim == 0) {
			return -EINVAL;
		}
		int rc = value_table_check(joints[idx]);
		if (rc != 0) {
			return rc;
		}
	}
	// The builder joins each root to the same core stage as the L2
	// decoder. A row is indexed by raw VLAN, not by VLAN class.
	const struct fwd_classifier_core *core = &config->classifier_core;
	const struct vline *rules = &config->filter_vlan.rule_map;
	if (core->joint.h_dim != FORWARD_VLAN_COUNT ||
	    core->dev_attr.line.size == 0 ||
	    core->dev_attr.line.values == NULL || rules->values == NULL ||
	    config->target_count == 0 || config->targets == NULL ||
	    config->filter_ip4.root_joint.v_dim != rules->size ||
	    config->filter_ip6.root_joint.v_dim != rules->size) {
		return -EINVAL;
	}
	// The builder emits a tree even for an absent family. The shared
	// storage checks alone also accept an empty tree.
	const struct fwd_classifier_net4 *net4 = &config->classifier_net4;
	const struct fwd_classifier_net6 *net6 = &config->classifier_net6;
	if (net4->src_attr.lpm.pages.elem_len == 0 ||
	    net4->dst_attr.lpm.pages.elem_len == 0 ||
	    net6->src_attr.hi.pages.elem_len == 0 ||
	    net6->src_attr.lo.pages.elem_len == 0 ||
	    net6->dst_attr.hi.pages.elem_len == 0 ||
	    net6->dst_attr.lo.pages.elem_len == 0) {
		return -EINVAL;
	}
	int rc = classify_net4_check(&config->classifier_net4.src_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net4_check(&config->classifier_net4.dst_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net6_check(&config->classifier_net6.src_attr);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_check(&config->classifier_net6.dst_attr);
}

struct module *
new_module_forward() {
	struct forward_module *module =
		(struct forward_module *)malloc(sizeof(struct forward_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name,
		sizeof(module->module.name),
		"%s",
		"forward"
	);
	module->module.handler = forward_handle_packets;
	module->module.commit_handler = forward_module_commit;
	module->module.commit_ectx_handler = forward_module_commit_ectx;
	module->module.prepared_size = sizeof(union forward_plan);

	return &module->module;
}
