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

#include "config.h"
#include "dataplane.h"
#include "filter_lookup.h"
#include "lib/controlplane/config/zone.h"
#include "objects/l3b/dataplane/ownership.h"
#include "policy.h"
#include "process.h"
#include "sample.h"
#include "set_mss.h"

// The generation must supply the binding index even for a negative lookup.
static inline bool
l3b_bindings_ready(
	const struct module_config *config, const struct module_ectx *context
) {
	if (!config->destination_filter_rule_count) {
		return config->cp_module.object_count <= 1 &&
		       !config->echo_group_count;
	}
	return ADDR_OF(&config->bindings) &&
	       ADDR_OF(&config->rule_object_links) &&
	       context->abs_object_links &&
	       context->object_link_count == config->cp_module.object_count;
}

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

static inline bool
l3b_echo_address_valid(const uint8_t *address, bool ipv4) {
	if (ipv4) {
		return address[0] != 0 && (address[0] & 0xf0) != 0xe0 &&
		       memcmp(address, "\xff\xff\xff\xff", 4) != 0;
	}
	static const uint8_t zero[16] = {0};
	static const uint8_t mapped[12] = {[10] = 0xff, [11] = 0xff};
	return address[0] != 0xff && memcmp(address, zero, 16) != 0 &&
	       memcmp(address, mapped, 12) != 0;
}

// Resolve every linked VS against this round's generation, even when
// another VS already has a configured real.
static inline uint64_t
l3b_echo(
	struct module_config *config,
	struct module_ectx *context,
	struct packet *packet,
	uint32_t rule,
	struct counter_storage *counters
) {
	bool ipv4 = packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4);
	const uint8_t *header = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet),
		const uint8_t *,
		packet->network_header.offset
	);
	const uint8_t *source =
		header + (ipv4 ? offsetof(struct rte_ipv4_hdr, src_addr)
			       : offsetof(struct rte_ipv6_hdr, src_addr));
	const uint8_t *vip = source + (ipv4 ? 4 : 16);
	if (!l3b_echo_address_valid(vip, ipv4)) {
		return config->counter_echo_vip;
	}
	if (!l3b_echo_address_valid(source, ipv4)) {
		return config->counter_echo_client;
	}
	if (!l3b_bindings_ready(config, context) ||
	    (config->echo_group_count && !ADDR_OF(&config->echo_groups)) ||
	    (config->destination_filter_rule_count &&
	     !config->echo_group_count &&
	     memcmp(config->incarnation, (uint8_t[32]){0}, 32))) {
		return config->counter_acquisition;
	}
	if (rule == CLASSIFY_RULE_INVALID) {
		return config->counter_no_match;
	}
	const struct l3b_binding *bindings = ADDR_OF(&config->bindings);
	const uint64_t *links = ADDR_OF(&config->rule_object_links);
	if (rule >= config->destination_filter_rule_count) {
		return config->counter_acquisition;
	}
	uint32_t group = bindings[rule].group;
	bool active = false;
	while (rule != UINT32_MAX) {
		if (rule >= config->destination_filter_rule_count ||
		    bindings[rule].group != group ||
		    bindings[rule].next <= rule) {
			return config->counter_acquisition;
		}
		struct virtual_service *service =
			l3b_module_ectx_virtual_service(
				context, links[rule], NULL
			);
		if (!service) {
			return config->counter_acquisition;
		}
		active |= service->real_server_count != 0;
		rule = bindings[rule].next;
	}
	const struct l3b_echo_group *groups = ADDR_OF(&config->echo_groups);
	if (group == UINT32_MAX && config->echo_group_count) {
		return config->counter_acquisition;
	}
	if (group != UINT32_MAX &&
	    (!groups || group >= config->echo_group_count ||
	     groups[group].replied >=
		     config->cp_module.counter_registry.count ||
	     groups[group].family != (ipv4 ? 4 : 6) ||
	     memcmp(vip, groups[group].address, ipv4 ? 4 : 16))) {
		return config->counter_acquisition;
	}
	if (!active) {
		return config->counter_echo_inactive;
	}
	if (l3b_icmp_echo_reply(packet) < 0) {
		return config->counter_preparation;
	}
	uint64_t bytes = rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
	if (group != UINT32_MAX) {
		l3b_single(counters, groups[group].replied, bytes);
	}
	l3b_single(counters, config->counter_echo_replied, bytes);
	return COUNTER_INVALID;
}

// The classifier returns the first matching protocol. Disjoint ports on
// the same VIP can belong to later bindings.
static inline uint64_t
l3b_transport_rule(
	struct module_config *config, struct packet *packet, uint32_t *selected
) {
	uint32_t rule = *selected;
	if (rule == CLASSIFY_RULE_INVALID) {
		return config->counter_no_match;
	}
	const struct l3b_binding *bindings = ADDR_OF(&config->bindings);
	while (rule < config->destination_filter_rule_count) {
		const struct l3b_binding *binding = &bindings[rule];
		if (binding->next <= rule ||
		    (binding->next != UINT32_MAX &&
		     (binding->next >= config->destination_filter_rule_count ||
		      bindings[binding->next].group != binding->group))) {
			return config->counter_acquisition;
		}
		if (!binding->protocol ||
		    binding->protocol == packet->transport_header.type) {
			if (!binding->port_present) {
				*selected = rule;
				return COUNTER_INVALID;
			}
			uint16_t port;
			memcpy(&port,
			       rte_pktmbuf_mtod_offset(
				       packet_to_mbuf(packet),
				       const void *,
				       packet->transport_header.offset + 2
			       ),
			       sizeof(port));
			if (rte_be_to_cpu_16(port) == binding->port) {
				*selected = rule;
				return COUNTER_INVALID;
			}
		}
		if (binding->next == UINT32_MAX) {
			return config->counter_no_match;
		}
		rule = binding->next;
	}
	return config->counter_acquisition;
}

static bool
l3b_take_reverse(
	struct module_config *config,
	struct module_ectx *context,
	struct packet *packet,
	struct l3s_key *key,
	uint32_t *rule
) {
	const struct reverse_handoff *proof = (const void *)(packet + 1);
	uint16_t flags = packet->flags & PACKET_REVERSE_FLAGS;
	key->transport = flags & (1u << PACKET_FLAG_REVERSE_TCP) ? IPPROTO_TCP
								 : IPPROTO_UDP;
	packet->flags &= ~PACKET_REVERSE_FLAGS;
	if (flags == PACKET_REVERSE_FLAGS ||
	    packet_data_offset(packet) <
		    sizeof(*packet) + offsetof(struct reverse_handoff, client) +
			    4 ||
	    !l3b_bindings_ready(config, context)) {
		return false;
	}
	const struct l3b_binding *bindings = ADDR_OF(&config->bindings);
	struct cp_config_gen *gen =
		ADDR_OF(&context->abs_config_gen_ectx->cp_config_gen);
	struct registry *modules =
		&gen->module_registry.entity_registry.registry;
	if (proof->rule >= config->destination_filter_rule_count ||
	    proof->module >= modules->capacity ||
	    registry_get(modules, proof->module) !=
		    &config->cp_module.entity.config_item) {
		return false;
	}
	*rule = proof->rule;
	uint32_t group = bindings[*rule].group;
	const struct l3b_echo_group *groups = ADDR_OF(&config->echo_groups);
	if (!groups || group >= config->echo_group_count) {
		return false;
	}
	key->family = groups[group].family;
	size_t width = key->family == 4 ? 4 : 16;
	if (packet_data_offset(packet) <
	    sizeof(*packet) + offsetof(struct reverse_handoff, client) +
		    width) {
		return false;
	}
	memcpy(key->src_addr, proof->client, width);
	memcpy(key->dst_addr, groups[group].address, width);
	key->src_port = proof->client_port;
	key->dst_port = proof->service_port;
	return true;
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
	uint64_t rejection[input_count];
	uint32_t packet_idx = 0;

	struct packet *ip6_packets[input_count];
	uint32_t ip6_result[input_count];
	uint64_t ip6_idx = 0;

	for (struct packet *packet = packet_list_first(&packet_front->input);
	     packet != NULL;
	     packet = packet->next) {
		if (packet->flags &
		    (PACKET_REVERSE_FLAGS | (1u << PACKET_FLAG_PEER_TUNNEL))) {
			rejection[packet_idx++] = COUNTER_INVALID;
			continue;
		}
		uint64_t reason = l3b_packet_rejection(config, packet);
		rejection[packet_idx++] = reason;
		if (reason != COUNTER_INVALID) {
			continue;
		}

		if (!l3b_packet_has_transport(packet)) {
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

	struct counter_storage *counters = module_ectx->abs_counter_storage;
	const struct l3b_round round = {
		.worker = dp_worker->idx,
		.now_ms = dp_worker->current_time / 1000000,
	};
	struct packet *packet;
	packet_idx = 0;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		uint64_t input = rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
		uint64_t reason = rejection[packet_idx++];
		bool drop = true;
		if (packet->flags & (1u << PACKET_FLAG_PEER_TUNNEL)) {
			packet->flags &= ~(1u << PACKET_FLAG_PEER_TUNNEL);
			// The no-fanout mark survives decapsulation.
			uint16_t protocol = packet->transport_header.type;
			drop = protocol != IPPROTO_IPIP &&
			       protocol != IPPROTO_IPV6;
			reason = config->counter_acquisition;
			goto finish;
		}
		if (reason != COUNTER_INVALID) {
			goto finish;
		}
		uint32_t rule_index = CLASSIFY_RULE_INVALID;
		struct l3s_key saved = {0};
		struct l3s_key *reverse = NULL;
		if (packet->flags & PACKET_REVERSE_FLAGS) {
			if (!l3b_take_reverse(
				    config,
				    module_ectx,
				    packet,
				    &saved,
				    &rule_index
			    )) {
				reason = config->counter_acquisition;
				goto finish;
			}
			reverse = &saved;
			goto deliver;
		}
		uint16_t type = packet->network_header.type;
		bool classified =
			(type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4) ||
			 type == rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) &&
			l3b_packet_has_transport(packet);

		if (!classified) {
			drop = !l3b_packet_headers_are_head_resident(packet);
			reason = drop ? config->counter_preparation
				      : COUNTER_INVALID;
			goto finish;
		}

		rule_index = CLASSIFY_RULE_INVALID;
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

		if (l3b_packet_is_icmp_echo(packet)) {
			reason = l3b_echo(
				config,
				module_ectx,
				packet,
				rule_index,
				counters
			);
			drop = reason != COUNTER_INVALID;
			goto finish;
		}
		reason = l3b_bindings_ready(config, module_ectx)
				 ? l3b_transport_rule(
					   config, packet, &rule_index
				   )
				 : config->counter_acquisition;

	deliver:
		// Each rule carries the object link of the virtual service it
		// routes to.
		if (reason == COUNTER_INVALID) {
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
				reason = config->counter_acquisition;
				goto finish;
			}

			if (reverse) {
				reverse->ports_present =
					!(virtual_service->flags &
					  L3B_FLAG_PURE_L3);
			} else if (!l3b_policy_allows(
					   virtual_service,
					   packet,
					   module_ectx->module_device_id
				   )) {
				reason = config->counter_policy_denied;
				goto finish;
			}
			if (rule_link_counter_ids != NULL) {
				uint64_t *link_packets =
					l3b_link_packets_counter(
						module_ectx,
						link_idx,
						rule_link_counter_ids
							[rule_index]
					);
				if (link_packets != NULL) {
					*link_packets += 1;
				}
			}

			struct counter_storage *service =
				l3b_module_ectx_service_counters(
					module_ectx, link_idx
				);
			uint32_t selected = UINT32_MAX;
			enum l3b_outcome outcome = l3b_virtual_service_process(
				round,
				virtual_service,
				roots,
				packet,
				&selected,
				reverse
			);
			drop = outcome != L3B_FORWARDED;
			uint64_t output =
				drop ? input
				     : rte_pktmbuf_pkt_len(packet_to_mbuf(packet
				       ));
			uint64_t first = virtual_service->counter_incoming;
			l3b_single(service, first, input);
			l3b_single(
				service,
				first + (drop ? L3B_VS_DROP : L3B_VS_FORWARDED),
				output
			);
			if (drop) {
				l3b_single(service, first + outcome, input);
				reason = config->counter_forwarding_errors +
					 outcome - 1;
			}
			if (selected < virtual_service->real_server_count &&
			    outcome < L3B_REAL_INCOMING) {
				uint64_t real = ADDR_OF(
					&virtual_service->real_counter_ids
				)[selected];
				l3b_single(
					service, real + L3B_REAL_INCOMING, input
				);
				l3b_single(service, real + outcome, output);
				if (drop) {
					l3b_single(
						service,
						real + L3B_REAL_DROP,
						input
					);
				}
			}
		}
	finish:
		if (drop) {
			l3b_single(counters, reason, input);
			packet_front_drop(packet_front, packet);
		} else {
			packet_front_output(packet_front, packet);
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

static void
set_mss_handle_packets(
	struct dp_worker *worker,
	struct module_ectx *context,
	struct packet_front *front
) {
	(void)worker;
	struct set_mss_config *config = container_of(
		context->abs_cp_module, struct set_mss_config, cp_module
	);
	struct counter_storage *counters = context->abs_counter_storage;
	struct packet *packet;
	while ((packet = packet_list_pop(&front->input))) {
		uint64_t bytes = rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
		enum set_mss_result result =
			set_mss_packet(packet, config->limit);
		if (result == MSS_OK) {
			packet_front_output(front, packet);
			continue;
		}
		uint64_t id = result == MSS_BUFFER ? config->mss_buffer
						   : config->malformed_mss;
		l3b_single(counters, id, bytes);
		packet_front_drop(front, packet);
	}
}

struct module *
new_module_set_mss(void) {
	struct module *module = calloc(1, sizeof(*module));
	if (module) {
		strtcpy(module->name, "set_mss", sizeof(module->name));
		module->handler = set_mss_handle_packets;
	}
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

struct object *
new_object_l3b_virtual_service(void) {
	struct object *object = l3b_object(L3B_VIRTUAL_SERVICE_OBJECT_TYPE);
	if (object != NULL) {
		object->commit_ectx_handler = l3b_virtual_service_commit_ectx;
		object->prepared_size =
			sizeof(struct l3b_virtual_service_prepared);
		object->request_handler = l3b_sample_request;
	}
	return object;
}

struct object *
new_object_l3b_session_table(void) {
	return l3b_object(L3B_SESSION_TABLE_OBJECT_TYPE);
}
