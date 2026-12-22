#include "config.h"

#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>

#include "lib/controlplane/config/econtext.h"
#include "lib/dataplane/pipeline/schedule.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/pipeline.h"
#include "lib/dataplane/worker/worker.h"

#include "filter_lookup.h"

static void
mirror_clone(
	struct dp_worker *worker,
	struct packet *packet,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	void (*route)(struct module_ectx *, struct packet_front *, struct device_entry_ectx *, struct packet *),
	struct device_entry_ectx *entry_ectx
) {
	struct packet *clone = worker_clone_packet(
		worker, packet, module_ectx->packet_recirc_limit
	);
	if (clone == NULL) {
		return;
	}

	route(module_ectx, packet_front, entry_ectx, clone);
}

static void
mirror_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	struct mirror_module_config *mirror_config = container_of(
		module_ectx->abs_cp_module,
		struct mirror_module_config,
		cp_module
	);

	// An empty front must not declare zero-length arrays.
	uint64_t count = packet_front_input_count(packet_front);
	if (count == 0) {
		return;
	}

	struct packet *vlan_packets[count];
	uint32_t vlan_result[count];
	uint64_t vlan_idx = 0;

	struct packet *ip4_packets[count];
	uint32_t ip4_result[count];
	uint64_t ip4_idx = 0;

	struct packet *ip6_packets[count];
	uint32_t ip6_result[count];
	uint64_t ip6_idx = 0;

	for (struct packet *packet = packet_list_first(&packet_front->input);
	     packet != NULL;
	     packet = packet->next) {

		vlan_packets[vlan_idx++] = packet;

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			ip4_packets[ip4_idx++] = packet;
		}

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			ip6_packets[ip6_idx++] = packet;
		}
	}

	const struct mirror_prepared *prepared =
		(const struct mirror_prepared *)
			module_ectx->abs_module_prepared;
	mirror_classify_vlan(
		&mirror_config->classifier_vlan,
		prepared,
		(const struct packet **)vlan_packets,
		vlan_result,
		vlan_idx
	);

	mirror_classify_ip4(
		&mirror_config->classifier_ip4,
		prepared,
		(const struct packet **)ip4_packets,
		ip4_result,
		ip4_idx
	);

	mirror_classify_ip6(
		&mirror_config->classifier_ip6,
		prepared,
		(const struct packet **)ip6_packets,
		ip6_result,
		ip6_idx
	);

	vlan_idx = 0;
	ip4_idx = 0;
	ip6_idx = 0;

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		struct mirror_target *target = NULL;

		uint32_t action = vlan_result[vlan_idx];
		++vlan_idx;

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			if (ip4_result[ip4_idx] < action) {
				action = ip4_result[ip4_idx];
			}
			++ip4_idx;
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			if (ip6_result[ip6_idx] < action) {
				action = ip6_result[ip6_idx];
			}
			++ip6_idx;
		}

		if (action != CLASSIFY_RULE_INVALID) {
			target = ADDR_OF(&mirror_config->targets) + action;
		}

		if (target != NULL) {
			uint64_t *counters = counter_get_address(
				target->counter_id,
				module_ectx->abs_counter_storage
			);
			counters[0] += 1;
			counters[1] += packet_data_len(packet);

			struct module_device_target *device_target =
				module_ectx_device_target(
					module_ectx, target->device_id
				);

			if (device_target != NULL) {
				if (target->mode == MIRROR_MODE_IN) {
					mirror_clone(
						dp_worker,
						packet,
						module_ectx,
						packet_front,
						module_ectx_route_input,
						device_target->abs_input_entry
					);
				} else if (target->mode == MIRROR_MODE_OUT) {
					mirror_clone(
						dp_worker,
						packet,
						module_ectx,
						packet_front,
						module_ectx_route_output,
						device_target->abs_output_entry
					);
				}
			}
		}

		packet_front_output(packet_front, packet);
	}
}

struct mirror_module {
	struct module module;
};

// Fills the context's private buffer: the rows of the joints and the roots of
// the network trees. The module's commit has checked every table and tree by
// then, so none can refuse the context.
//
// The device attribute reads the module device id of the context, so its
// class is one for the whole context. Of each joint of the device
// attribute the commit keeps only the row of that class.
static int
mirror_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct mirror_module_config *config =
		container_of(cp_module, struct mirror_module_config, cp_module);
	struct mirror_prepared *prepared = module_ectx->abs_module_prepared;
	const struct mirror_classifier_vlan *vlan = &config->classifier_vlan;
	const struct mirror_classifier_ip4 *ip4 = &config->classifier_ip4;
	const struct mirror_classifier_ip6 *ip6 = &config->classifier_ip6;
	const uint32_t device_id = module_ectx->module_device_id;

	const struct value_rows vlan_joint = value_table_rows(&vlan->joint);
	prepared->vlan_row = value_rows_row(
		&vlan_joint, mirror_lookup_device(&vlan->dev_attr, device_id)
	);

	const struct value_rows dev_vlan4_joint =
		value_table_rows(&ip4->dev_vlan_joint);
	prepared->rows4 = (struct mirror_family_rows){
		.dev_vlan_row = value_rows_row(
			&dev_vlan4_joint,
			mirror_lookup_device(&ip4->dev_attr, device_id)
		),
		.nets_joint = value_table_rows(&ip4->nets_joint),
		.root_joint = value_table_rows(&ip4->root_joint),
	};
	prepared->src4 = classify_net4_root_of(&ip4->net4_src_attr);
	prepared->dst4 = classify_net4_root_of(&ip4->net4_dst_attr);

	const struct value_rows dev_vlan6_joint =
		value_table_rows(&ip6->dev_vlan_joint);
	prepared->rows6 = (struct mirror_family_rows){
		.dev_vlan_row = value_rows_row(
			&dev_vlan6_joint,
			mirror_lookup_device(&ip6->dev_attr, device_id)
		),
		.nets_joint = value_table_rows(&ip6->nets_joint),
		.root_joint = value_table_rows(&ip6->root_joint),
	};
	prepared->src6 = classify_net6_roots_of(&ip6->net6_src_attr);
	prepared->dst6 = classify_net6_roots_of(&ip6->net6_dst_attr);
	return 0;
}

// Refuses the generation when a table or a tree of the module does not hold
// its elements.
static int
mirror_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;

	const struct mirror_module_config *config =
		container_of(cp_module, struct mirror_module_config, cp_module);
	const struct mirror_classifier_ip4 *ip4 = &config->classifier_ip4;
	const struct mirror_classifier_ip6 *ip6 = &config->classifier_ip6;
	const struct value_table *joints[] = {
		&config->classifier_vlan.joint,
		&ip4->dev_vlan_joint,
		&ip4->nets_joint,
		&ip4->root_joint,
		&ip6->dev_vlan_joint,
		&ip6->nets_joint,
		&ip6->root_joint,
	};
	for (size_t idx = 0; idx < sizeof(joints) / sizeof(joints[0]); ++idx) {
		int rc = value_table_check(joints[idx]);
		if (rc != 0) {
			return rc;
		}
	}
	int rc = classify_net4_check(&ip4->net4_src_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net4_check(&ip4->net4_dst_attr);
	if (rc != 0) {
		return rc;
	}
	rc = classify_net6_check(&ip6->net6_src_attr);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_check(&ip6->net6_dst_attr);
}

struct module *
new_module_mirror() {
	struct mirror_module *module =
		(struct mirror_module *)malloc(sizeof(struct mirror_module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name, sizeof(module->module.name), "%s", "mirror"
	);
	module->module.handler = mirror_handle_packets;
	module->module.commit_handler = mirror_module_commit;
	module->module.commit_ectx_handler = mirror_module_commit_ectx;
	module->module.prepared_size = sizeof(struct mirror_prepared);

	return &module->module;
}
