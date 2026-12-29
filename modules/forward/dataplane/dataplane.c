#include "config.h"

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
		if (rule < *action) {
			*action = rule;
		}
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

static void
forward_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct forward_module_config *forward_config = container_of(
		module_ectx->abs_cp_module,
		struct forward_module_config,
		cp_module
	);

	// The core classes by VLAN id were kept for this context by the
	// execution-context commit.
	const struct forward_prepared *prepared =
		module_ectx->abs_module_prepared;
	const uint32_t *core_by_vlan = prepared->core_by_vlan;

	// The scratch holds one fixed batch of the input front.
	//
	// A front handed to the handler has no size ceiling: routed fronts
	// accumulate packets from other entries and cloning modules grow
	// them further. The burst is processed batch by batch: a batch
	// leaves the input list as it is taken, and its verdict routes
	// exactly the packets the classification covered, so the remainder
	// of the input list stays listed for the next iteration.
	struct packet *packets[FORWARD_HANDLE_MAX_BATCH];

	// Only unresolved packets need their L2 rule compared with a network
	// match.
	uint32_t actions[FORWARD_HANDLE_MAX_BATCH];

	struct forward_family family4;
	struct forward_family family6;

	uint32_t count;
	while ((count = packet_front_dequeue_input(
			packet_front, packets, FORWARD_HANDLE_MAX_BATCH
		)) != 0) {
		family4.count = 0;
		family6.count = 0;

		for (uint32_t idx = 0; idx < count; ++idx) {
			struct packet *packet = packets[idx];

			const uint32_t core_class = core_by_vlan[packet->vlan];
			const struct forward_decision *decisions;
			struct forward_family *family;
			if (packet->network_header.type ==
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
				family = &family4;
				decisions = prepared->ipv4;
			} else if (packet->network_header.type ==
				   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
				family = &family6;
				decisions = prepared->ipv6;
			} else {
				actions[idx] = vline_get(
					&forward_config->filter_vlan.rule_map,
					core_class
				);
				continue;
			}

			if (core_class < FORWARD_PREPARED_CLASSES) {
				actions[idx] = decisions[core_class].rule;
				if (decisions[core_class].final) {
					continue;
				}
			} else {
				actions[idx] = vline_get(
					&forward_config->filter_vlan.rule_map,
					core_class
				);
			}
			family->packets[family->count] = packet;
			family->positions[family->count] = idx;
			family->core_classes[family->count] = core_class;
			++family->count;
		}

		if (family4.count != 0) {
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

		if (family6.count != 0) {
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

struct forward_module {
	struct module module;
};

// Skip address lookup when every network class yields the same first
// match after accounting for L2 rules, including a uniform miss.
static struct forward_decision
forward_decide(const struct value_rows *rows, uint32_t core, uint32_t line) {
	const uint32_t *row = value_rows_row(rows, core);
	const uint32_t first = row[0] < line ? row[0] : line;
	for (uint32_t idx = 1; idx < rows->h_dim; ++idx) {
		const uint32_t rule = row[idx] < line ? row[idx] : line;
		if (rule != first) {
			return (struct forward_decision){.rule = line};
		}
	}
	return (struct forward_decision){.rule = first, .final = 1};
}

/*
 * Fills the context's private buffer: the roots of the network trees, the
 * rows of the joints and the core classes of the context. The latter are the
 * row of the core joint of its device class, one class per VLAN id, so the
 * handler reads the core class of a packet with a single load.
 *
 * The device class is one for the whole context, so the commit reads it
 * once and keeps its row. A module that was never updated holds no
 * classifier and keeps no row, as its trees keep no roots. The module's
 * commit has checked every tree and table by then, so none can refuse the
 * context.
 */
static int
forward_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	// An absent buffer belongs to a context that was given none; the
	// module declares its size, so every context of the dataplane has
	// one.
	struct forward_prepared *prepared = module_ectx->abs_module_prepared;
	if (prepared == NULL) {
		return 0;
	}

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
	if (core_joint.base == NULL) {
		prepared->core_by_vlan = NULL;
		return 0;
	}

	const uint32_t dev_class = fwd_lookup_device(
		&core->dev_attr, module_ectx->module_device_id
	);
	prepared->core_by_vlan = value_rows_row(&core_joint, dev_class);

	struct vline *line = &config->filter_vlan.rule_map;
	for (uint32_t idx = 0;
	     idx < line->size && idx < FORWARD_PREPARED_CLASSES;
	     ++idx) {
		uint32_t rule = vline_get(line, idx);
		prepared->ipv4[idx] =
			forward_decide(&prepared->root4_joint, idx, rule);
		prepared->ipv6[idx] =
			forward_decide(&prepared->root6_joint, idx, rule);
	}
	return 0;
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
		int rc = value_table_check(joints[idx]);
		if (rc != 0) {
			return rc;
		}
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
	module->module.prepared_size = sizeof(struct forward_prepared);

	return &module->module;
}
