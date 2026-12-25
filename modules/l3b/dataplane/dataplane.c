#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <rte_ether.h>

#include "common/container_of.h"
#include "common/strutils.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/pipeline.h"
#include "lib/statemap/fwmap_view.h"

#include "config.h"
#include "dataplane.h"
#include "filter_lookup.h"
#include "process.h"
#include "session_table.h"

// The roots of the destination trees a worker's lookups walk from and the
// rows of the root joints they read, resolved once per generation into the
// context's private buffer.
struct l3b_prepared {
	struct classify_net4_root dst4;
	struct classify_net6_roots dst6;
	struct value_rows_pair root_joints;
};

// Every worker's context holds one, so it keeps to a 64-byte block.
_Static_assert(
	sizeof(struct l3b_prepared) <= 64,
	"the l3b prepared buffer must fit a 64-byte block"
);

// Only TCP, UDP and complete Echo requests enter classification.
//
// Module dispatch excludes fragments before this predicate is consulted.
static bool
l3b_packet_has_transport(const struct packet *packet) {
	return packet->transport_header.type == IPPROTO_TCP ||
	       packet->transport_header.type == IPPROTO_UDP ||
	       l3b_packet_is_icmp_echo(packet);
}

static void
l3b_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	struct module_config *config = container_of(
		module_ectx->abs_cp_module, struct module_config, cp_module
	);

	// An empty front must not declare zero-length arrays.
	uint32_t input_count = packet_front_input_count(packet_front);
	if (input_count == 0) {
		return;
	}

	struct packet *ip4_packets[input_count];
	uint32_t ip4_result[input_count];
	uint64_t ip4_idx = 0;
	uint8_t packet_admitted[input_count];
	uint32_t packet_idx = 0;

	struct packet *ip6_packets[input_count];
	uint32_t ip6_result[input_count];
	uint64_t ip6_idx = 0;

	for (struct packet *packet = packet_list_first(&packet_front->input);
	     packet != NULL;
	     packet = packet->next) {
		bool admitted =
			(packet->flags & (1 << PACKET_FLAG_FRAGMENTED)) == 0 &&
			l3b_packet_admission_is_valid(packet);
		packet_admitted[packet_idx++] = admitted;
		if (!admitted) {
			continue;
		}

		if (!l3b_packet_has_transport(packet)) {
			continue;
		}

		// Required headers outside the head are rejected before lookup.
		if (!l3b_packet_headers_are_head_resident(packet)) {
			continue;
		}

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			ip4_packets[ip4_idx++] = packet;
		}

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			ip6_packets[ip6_idx++] = packet;
		}
	}

	// Zeroed classifiers must not be queried before rules are installed.
	//
	// With no destination rules, TCP/UDP traffic remains unmatched.
	if (config->destination_filter_rule_count > 0) {
		const struct l3b_prepared *prepared =
			(const struct l3b_prepared *)
				module_ectx->abs_module_prepared;
		const struct value_rows root4_joint =
			value_rows_pair_ip4(&prepared->root_joints);
		const struct value_rows root6_joint =
			value_rows_pair_ip6(&prepared->root_joints);
		l3b_classify_destination_ip4(
			&config->classifier_ip4,
			&prepared->dst4,
			&root4_joint,
			(const struct packet **)ip4_packets,
			ip4_result,
			ip4_idx
		);

		l3b_classify_destination_ip6(
			&config->classifier_ip6,
			&prepared->dst6,
			&root6_joint,
			(const struct packet **)ip6_packets,
			ip6_result,
			ip6_idx
		);
	}

	ip4_idx = 0;
	ip6_idx = 0;

	struct packet *packet;
	packet_idx = 0;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		if (!packet_admitted[packet_idx++]) {
			packet_front_drop(packet_front, packet);
			continue;
		}

		uint16_t type = packet->network_header.type;
		bool headers_resident =
			l3b_packet_headers_are_head_resident(packet);
		bool classified =
			headers_resident &&
			(type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4) ||
			 type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) &&
			l3b_packet_has_transport(packet);

		if (!classified) {
			if (!headers_resident) {
				packet_front_drop(packet_front, packet);
			} else {
				packet_front_output(packet_front, packet);
			}
			continue;
		}

		uint32_t rule_index = CLASSIFY_RULE_INVALID;
		if (config->destination_filter_rule_count > 0) {
			if (type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
				rule_index = ip4_result[ip4_idx];
			} else {
				rule_index = ip6_result[ip6_idx];
			}
		}

		if (type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			ip4_idx++;
		} else {
			ip6_idx++;
		}

		// An echo request no rule claims is a ping to some other
		// address: forward it untouched, like the first-generation
		// balancer's ACL did by never routing it here.
		if (rule_index == CLASSIFY_RULE_INVALID &&
		    l3b_packet_is_icmp_echo(packet)) {
			packet_front_output(packet_front, packet);
			continue;
		}

		// Each rule carries the object link of the virtual service it
		// routes to.
		if (rule_index != CLASSIFY_RULE_INVALID &&
		    rule_index < config->destination_filter_rule_count) {
			uint64_t *rule_object_links =
				ADDR_OF(&config->rule_object_links);
			uint64_t *rule_link_counter_ids =
				ADDR_OF(&config->rule_link_counter_ids);
			uint64_t link_idx = rule_object_links[rule_index];

			const struct l3b_virtual_service_prepared *roots = NULL;
			struct virtual_service *virtual_service =
				l3b_module_ectx_virtual_service(
					module_ectx, link_idx, &roots
				);
			if (virtual_service == NULL) {
				packet_front_drop(packet_front, packet);
				continue;
			}

			// Count every dispatched packet on this worker's link
			// storage; one-packet scheduling reads the value
			// afterwards.
			uint64_t *link_packets = NULL;
			if (rule_link_counter_ids != NULL) {
				link_packets = l3b_link_packets_counter(
					module_ectx,
					link_idx,
					rule_link_counter_ids[rule_index]
				);
				if (link_packets != NULL) {
					*link_packets += 1;
				}
			}

			struct counter_storage *service_counters =
				l3b_module_ectx_service_counters(
					module_ectx, link_idx
				);
			int result = l3b_virtual_service_process(
				dp_worker,
				virtual_service,
				roots,
				packet,
				link_packets,
				service_counters
			);
			if (result == 0) {
				packet_front_output(packet_front, packet);
			} else {
				packet_front_drop(packet_front, packet);
			}
		} else {
			packet_front_drop(packet_front, packet);
		}
	}
}

// Resolves the roots of the destination trees and the rows of the root
// joints into the context's private buffer, or refuses the generation with
// the errno of the first tree or table that does not resolve. Classifiers no
// rule was installed in stay zeroed and resolve to no roots and no rows.
static int
l3b_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct module_config *config =
		container_of(cp_module, struct module_config, cp_module);
	struct l3b_prepared *prepared = module_ectx->abs_module_prepared;
	const struct cp_entity *entity = &cp_module->entity;
	struct value_rows root4_joint;
	int rc = value_rows_resolve(
		entity, &config->classifier_ip4.root_joint, &root4_joint
	);
	if (rc != 0) {
		return rc;
	}
	struct value_rows root6_joint;
	rc = value_rows_resolve(
		entity, &config->classifier_ip6.root_joint, &root6_joint
	);
	if (rc != 0) {
		return rc;
	}
	prepared->root_joints = value_rows_pair_of(root4_joint, root6_joint);
	rc = classify_net4_resolve(
		entity, &config->classifier_ip4.dst_attr, &prepared->dst4
	);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_resolve(
		entity, &config->classifier_ip6.dst_attr, &prepared->dst6
	);
}

struct module *
new_module_l3b() {
	struct module *module = (struct module *)malloc(sizeof(*module));

	if (module == NULL) {
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(module->name, sizeof(module->name), "%s", "l3b");
	module->handler = l3b_handle_packets;
	module->commit_ectx_handler = l3b_module_commit_ectx;
	module->prepared_size = sizeof(struct l3b_prepared);

	return module;
}

static struct object *
l3b_object(const char *name) {
	struct object *object = calloc(1, sizeof(*object));
	if (object != NULL) {
		strtcpy(object->name, name, sizeof(object->name));
	}
	return object;
}

// Resolves the roots of a virtual service's source trees and the rows of its
// root joints into the object's per-context buffer, or refuses the
// generation with the errno of the first tree or table that does not
// resolve. A service without source rules keeps zeroed classifiers, which
// resolve to no roots and no rows.
static int
l3b_virtual_service_commit_ectx(
	struct object_ectx *object_ectx, struct cp_object *cp_object
) {
	struct l3b_virtual_service_object *object = container_of(
		cp_object, struct l3b_virtual_service_object, cp_object
	);
	const struct virtual_service *service = &object->virtual_service;
	struct l3b_virtual_service_prepared *roots =
		object_ectx->abs_object_prepared;
	const struct cp_entity *entity = &cp_object->entity;
	struct value_rows root4_joint;
	int rc = value_rows_resolve(
		entity, &service->classifier_ip4.root_joint, &root4_joint
	);
	if (rc != 0) {
		return rc;
	}
	struct value_rows root6_joint;
	rc = value_rows_resolve(
		entity, &service->classifier_ip6.root_joint, &root6_joint
	);
	if (rc != 0) {
		return rc;
	}
	roots->root_joints = value_rows_pair_of(root4_joint, root6_joint);
	rc = classify_net4_resolve(
		entity, &service->classifier_ip4.src_attr, &roots->src4
	);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_resolve(
		entity, &service->classifier_ip6.src_attr, &roots->src6
	);
}

// Services borrow a fixed session table. Pin its layer once per active
// service, even when several services share the same table.
static int
l3b_service_commit(struct dp_config *dp, struct cp_object *object) {
	struct l3b_virtual_service_object *service = container_of(
		object, struct l3b_virtual_service_object, cp_object
	);
	struct l3b_session_table_object *sessions =
		ADDR_OF(&service->virtual_service.session_table);
	fwmap_t *layer =
		sessions == NULL ? NULL : ADDR_OF(&sessions->table.head);
	if (layer == NULL || layer->next != NULL) {
		return -EINVAL;
	}
	int32_t rc = fwmap_acquire_view(dp, layer);
	if (rc == 0) {
		service->virtual_service.abs_session_layer = layer;
	}
	return rc;
}

static void
l3b_service_release(struct dp_config *dp, struct cp_object *object) {
	(void)dp;
	struct l3b_virtual_service_object *service = container_of(
		object, struct l3b_virtual_service_object, cp_object
	);
	fwmap_release_view(service->virtual_service.abs_session_layer);
	service->virtual_service.abs_session_layer = NULL;
}

struct object *
new_object_l3b_virtual_service(void) {
	struct object *object = l3b_object(L3B_VIRTUAL_SERVICE_OBJECT_TYPE);
	if (object != NULL) {
		object->commit_handler = l3b_service_commit;
		object->release_handler = l3b_service_release;
		object->commit_ectx_handler = l3b_virtual_service_commit_ectx;
		object->prepared_size =
			sizeof(struct l3b_virtual_service_prepared);
	}
	return object;
}

struct object *
new_object_l3b_session_table(void) {
	return l3b_object(L3B_SESSION_TABLE_OBJECT_TYPE);
}
