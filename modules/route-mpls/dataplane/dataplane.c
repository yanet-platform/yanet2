#include "config.h"

#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>

#include "common/memory.h"

#include "filter_lookup.h"

#include "lib/logging/log.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/config/zone.h"

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/encap.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/pipeline.h"

#include "lib/controlplane/config/econtext.h"

struct route_module {
	struct module module;
};

// The roots of the destination trees a worker's lookups walk from,
// resolved once per generation into the context's private buffer.
struct route_mpls_prepared {
	struct classify_net4_root dst4;
	struct classify_net6_roots dst6;
};

static void
route_mpls_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct route_mpls_module_config *module_config = container_of(
		module_ectx->abs_cp_module,
		struct route_mpls_module_config,
		cp_module
	);

	// An empty front must not declare zero-length arrays.
	uint64_t count = packet_front_input_count(packet_front);
	if (count == 0) {
		return;
	}

	const struct packet *ip4_packets[count];
	uint32_t ip4_result[count];
	uint64_t ip4_idx = 0;

	const struct packet *ip6_packets[count];
	uint32_t ip6_result[count];
	uint64_t ip6_idx = 0;

	for (struct packet *packet = packet_list_first(&packet_front->input);
	     packet != NULL;
	     packet = packet->next) {

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			ip4_packets[ip4_idx++] = packet;
		}

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			ip6_packets[ip6_idx++] = packet;
		}
	}

	const struct route_mpls_prepared *prepared =
		(const struct route_mpls_prepared *)
			module_ectx->abs_module_prepared;
	route_mpls_classify_ip4(
		&module_config->classifier_ip4,
		&prepared->dst4,
		ip4_packets,
		ip4_result,
		ip4_idx
	);
	route_mpls_classify_ip6(
		&module_config->classifier_ip6,
		&prepared->dst6,
		ip6_packets,
		ip6_result,
		ip6_idx
	);

	ip4_idx = 0;
	ip6_idx = 0;

	struct route_mpls_target **targets = ADDR_OF(&module_config->targets);

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		// No lookup result — not IP, or IP no rule covers — passes on;
		// popping it without re-queueing would leak the packet.
		struct route_mpls_target *target = NULL;

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			if (ip4_result[ip4_idx] != CLASSIFY_RULE_INVALID) {
				target = ADDR_OF(targets + ip4_result[ip4_idx]);
			}

			++ip4_idx;
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			if (ip6_result[ip6_idx] != CLASSIFY_RULE_INVALID) {
				target = ADDR_OF(targets + ip6_result[ip6_idx]);
			}

			++ip6_idx;
		}

		if (target == NULL) {
			packet_front_output(packet_front, packet);
			continue;
		}

		if (!target->nexthop_map_size) {
			packet_front_output(packet_front, packet);
			continue;
		}

		uint64_t nexthop_idx =
			target->nexthop_map
				[packet->hash % target->nexthop_map_size];
		struct route_mpls_nexthop *nexthop =
			ADDR_OF(&target->nexthops) + nexthop_idx;
		// Per-nexthop counters live in the "routes" runtime registry,
		// resolved through its own per-worker storage.
		uint64_t *counters = counter_get_address(
			nexthop->counter_id,
			module_ectx_counter_storage(
				module_ectx, module_config->routes_registry_idx
			)
		);
		counters[0] += 1;
		counters[1] += packet_data_len(packet);

		if (nexthop->type == ROUTE_MPLS_NEXTHOP_TYPE_NONE) {
			packet_front_output(packet_front, packet);
			continue;
		}

		if (packet_mpls_encap(packet, nexthop->mpls_label, 0, 1, 10)) {
			// FIXME update error counter
			packet_front_drop(packet_front, packet);
			continue;
		}

		// IANA-specified values
		uint16_t src_port = htobe16(0xc000 | (0x3fff & packet->hash));
		uint16_t dst_port = htobe16(6635);

		if (nexthop->type == ROUTE_MPLS_NEXTHOP_TYPE_V4) {
			if (packet_ip4_encap_udp(
				    packet,
				    nexthop->ip4_tunnel.src,
				    nexthop->ip4_tunnel.dst,
				    (uint8_t *)&src_port,
				    (uint8_t *)&dst_port
			    )) {
				// FIXME update error counter
				packet_front_drop(packet_front, packet);
				continue;
			}
		} else {
			if (packet_ip6_encap_udp(
				    packet,
				    nexthop->ip6_tunnel.src,
				    nexthop->ip6_tunnel.dst,
				    (uint8_t *)&src_port,
				    (uint8_t *)&dst_port
			    )) {
				// FIXME update error counter
				packet_front_drop(packet_front, packet);
				continue;
			}
		}

		packet_front_output(packet_front, packet);
	}
}

// Resolves the roots of the destination trees into the context's private
// buffer, or refuses the generation with the errno of the first tree that
// does not resolve.
static int
route_mpls_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct route_mpls_module_config *config = container_of(
		cp_module, struct route_mpls_module_config, cp_module
	);
	struct route_mpls_prepared *prepared = module_ectx->abs_module_prepared;
	int rc = classify_net4_resolve(
		&cp_module->entity,
		&config->classifier_ip4.dst_attr,
		&prepared->dst4
	);
	if (rc != 0) {
		return rc;
	}
	return classify_net6_resolve(
		&cp_module->entity,
		&config->classifier_ip6.dst_attr,
		&prepared->dst6
	);
}

static void
route_mpls_module_commit(
	struct dp_config *dp_config, struct cp_module *cp_module
) {
	(void)dp_config;
	(void)cp_module;
}

struct module *
new_module_route_mpls() {
	struct route_module *module =
		(struct route_module *)malloc(sizeof(struct route_module));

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
		"route-mpls"
	);
	module->module.handler = route_mpls_handle_packets;
	module->module.commit_handler = route_mpls_module_commit;
	module->module.commit_ectx_handler = route_mpls_module_commit_ectx;
	module->module.prepared_size = sizeof(struct route_mpls_prepared);

	return &module->module;
}
