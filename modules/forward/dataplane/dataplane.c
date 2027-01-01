#include "config.h"

#include <errno.h>
#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>

#include "common/memory.h"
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
 * Only packets that still need a network lookup enter a family batch.
 *
 * Each continuation keeps its original position so its result can be
 * interleaved with terminal decisions without reordering the packets.
 */
struct forward_family {
	struct packet *packets[FORWARD_HANDLE_MAX_BATCH];
	uint32_t positions[FORWARD_HANDLE_MAX_BATCH];
	uint32_t continuations[FORWARD_HANDLE_MAX_BATCH];
	uint32_t net_classes[FORWARD_HANDLE_MAX_BATCH];
	uint32_t count;
};

// Each continuation row already includes the inherited L2 winner.
static inline void
forward_merge_family(
	const struct value_rows *root_joint,
	const struct forward_family *family,
	uint32_t *actions
) {
	const struct value_rows rows = *root_joint;
	for (uint32_t idx = 0; idx < family->count; ++idx) {
		actions[family->positions[idx]] = value_rows_get(
			&rows,
			family->continuations[idx],
			family->net_classes[idx]
		);
	}
}

// A vanished device drops even a no-mode match after charging its rule.
#define FORWARD_DROP 255

struct forward_destination {
	struct device_entry_ectx *entry;
	uint64_t *counters;
	uint8_t mode;
};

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
	const struct forward_destination *destination,
	struct packet **packets,
	uint32_t count
) {
	if (destination == NULL) {
		packet_front_output_run(packet_front, packets, count);
		return;
	}

	uint64_t bytes = 0;
	for (uint32_t idx = 0; idx < count; ++idx) {
		bytes += packet_data_len(packets[idx]);
	}

	destination->counters[0] += count;
	destination->counters[1] += bytes;

	if (destination->mode == FORWARD_DROP) {
		packet_front_drop_run(packet_front, packets, count);
		return;
	}

	if (destination->mode == FORWARD_MODE_IN) {
		module_ectx_route_input_run(
			module_ectx,
			packet_front,
			destination->entry,
			packets,
			count
		);
	} else if (destination->mode == FORWARD_MODE_OUT) {
		module_ectx_route_output_run(
			module_ectx,
			packet_front,
			destination->entry,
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
	// them further. The burst is processed batch by batch: the verdict
	// of a batch routes exactly the packets the classification covered,
	// and the rest of the list waits for the next iteration.
	struct packet *packets[FORWARD_HANDLE_MAX_BATCH];

	// A terminal decision or a completed network lookup fills each slot.
	uint32_t actions[FORWARD_HANDLE_MAX_BATCH];

	struct forward_family family4;
	struct forward_family family6;

	struct packet *rest = packet_front_detach_input(packet_front);
	while (rest != NULL) {
		family4.count = 0;
		family6.count = 0;

		uint32_t count = 0;
		for (; rest != NULL && count < FORWARD_HANDLE_MAX_BATCH;
		     ++count) {
			const uint32_t idx = count;
			struct packet *packet = rest;
			rest = packet->next;
			packets[idx] = packet;

			const uint32_t core = core_by_vlan[packet->vlan];
			struct forward_family *family;
			uint32_t decision;
			if (packet->network_header.type ==
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
				family = &family4;
				decision = classify_tree_start(
					&prepared->root4_joint, core
				);
			} else if (packet->network_header.type ==
				   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
				family = &family6;
				decision = classify_tree_start(
					&prepared->root6_joint, core
				);
			} else {
				actions[idx] = vline_get(
					&forward_config->filter_vlan.rule_map,
					core
				);
				continue;
			}
			if (classify_tree_terminal(decision, &actions[idx])) {
				continue;
			}

			family->packets[family->count] = packet;
			family->positions[family->count] = idx;
			family->continuations[family->count] = decision;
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
				&prepared->root4_joint.rows, &family4, actions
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
				&prepared->root6_joint.rows, &family6, actions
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

			const struct forward_destination *destination = NULL;
			if (action != CLASSIFY_RULE_INVALID) {
				destination = &prepared->destinations[action];
			}
			forward_route_run(
				module_ectx,
				packet_front,
				destination,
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

// Each worker has its own counters and device entries. Keep their
// addresses only for the lifetime of this execution context.
static int
forward_prepare_destinations(
	struct module_ectx *ctx,
	const struct forward_module_config *config,
	struct forward_prepared *prepared
) {
	prepared->destinations = NULL;
	if (config->target_count == 0) {
		return 0;
	}
	if (config->target_count >
	    SIZE_MAX / sizeof(struct forward_destination)) {
		return -EOVERFLOW;
	}
	struct dp_config *dp = module_ectx_dp_config(ctx);
	if (dp == NULL) {
		return -EINVAL;
	}
	prepared->arena = &dp->memory_context;
	prepared->destinations = memory_balloc(
		prepared->arena,
		config->target_count * sizeof(struct forward_destination)
	);
	if (prepared->destinations == NULL) {
		return -ENOMEM;
	}
	const struct forward_target *targets =
		ADDR_OF_NONNULL(&config->targets);
	for (uint64_t idx = 0; idx < config->target_count; ++idx) {
		const struct forward_target *target = &targets[idx];
		struct module_device_target *device =
			module_ectx_device_target(ctx, target->device_id);
		struct forward_destination *destination =
			&prepared->destinations[idx];
		*destination = (struct forward_destination){
			.counters = counter_get_address(
				target->counter_id, ctx->abs_counter_storage
			),
			.mode = device == NULL ? FORWARD_DROP : target->mode,
		};
		if (destination->mode == FORWARD_MODE_IN) {
			destination->entry = device->abs_input_entry;
		} else if (destination->mode == FORWARD_MODE_OUT) {
			destination->entry = device->abs_output_entry;
		}
	}
	return 0;
}

static void
forward_module_release_ectx(
	struct module_ectx *ctx, struct cp_module *cp_module
) {
	struct forward_prepared *prepared = ctx->abs_module_prepared;
	if (prepared == NULL || prepared->destinations == NULL) {
		return;
	}
	const struct forward_module_config *config = container_of(
		cp_module, struct forward_module_config, cp_module
	);
	memory_bfree(
		prepared->arena,
		prepared->destinations,
		config->target_count * sizeof(struct forward_destination)
	);
	prepared->destinations = NULL;
}

// The device class is fixed for the context. Its row resolves every
// VLAN with a single load. An unconfigured module has no row.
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
	prepared->root4_joint = rule_table_rows(&config->filter_ip4.root_joint);
	prepared->root6_joint = rule_table_rows(&config->filter_ip6.root_joint);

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
	return forward_prepare_destinations(module_ectx, config, prepared);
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
	};
	for (size_t idx = 0; idx < sizeof(joints) / sizeof(joints[0]); ++idx) {
		int rc = value_table_check(joints[idx]);
		if (rc != 0) {
			return rc;
		}
	}
	int rc = rule_table_check(&config->filter_ip4.root_joint);
	if (rc != 0) {
		return rc;
	}
	rc = rule_table_check(&config->filter_ip6.root_joint);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net4_check(&config->classifier_net4.src_attr);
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
	module->module.release_ectx_handler = forward_module_release_ectx;
	module->module.prepared_size = sizeof(struct forward_prepared);

	return &module->module;
}
