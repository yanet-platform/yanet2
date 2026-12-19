#include "config.h"

#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>

#include "common/memory.h"
#include "lib/logging/log.h"

#include "lib/controlplane/config/econtext.h"
#include "lib/dataplane/pipeline/schedule.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/config/zone.h"

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/object/object.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/pipeline.h"

struct route_module {
	struct module module;
};

// Why a packet could not be routed.
//
// Meaningful only when route_handle_v4 or route_handle_v6 return
// LPM_VALUE_INVALID. The two are worth telling apart: an expired TTL is
// ordinary traceroute traffic, while a lookup miss is a blackhole.
enum route_drop_reason {
	ROUTE_DROP_TTL_EXPIRED,
	ROUTE_DROP_NO_ROUTE,
};

static inline void
route_count_packet(
	struct counter_storage *counter_storage,
	uint64_t counter_id,
	struct packet *packet
) {
	uint64_t *counters = counter_get_address(counter_id, counter_storage);
	counters[0] += 1;
	counters[1] += packet_data_len(packet);
}

static uint32_t
route_handle_v4(
	const struct route_fib_prepared *roots,
	struct packet *packet,
	enum route_drop_reason *drop_reason
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	struct rte_ipv4_hdr *header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	if (header->time_to_live <= 1) {
		*drop_reason = ROUTE_DROP_TTL_EXPIRED;
		return LPM_VALUE_INVALID;
	}
	header->time_to_live -= 1;

	/*
	 * Recalculate IPv4 header checksum using RFC 1624 incremental update.
	 * When TTL is decremented by 1, we add 0xFEFF to the complemented
	 * checksum. This is equivalent to subtracting 0x0100 from the original
	 * checksum (TTL field change).
	 */
	unsigned int sum =
		((~rte_be_to_cpu_16(header->hdr_checksum)) & 0xFFFF) + 0xFEFF;
	header->hdr_checksum = ~rte_cpu_to_be_16(sum + (sum >> 16));

	// Past the TTL check a miss is the only remaining way to fail.
	*drop_reason = ROUTE_DROP_NO_ROUTE;
	return lpm4_lookup(roots->lpm_v4, (uint8_t *)&header->dst_addr);
}

static uint32_t
route_handle_v6(
	const struct route_fib_prepared *roots,
	struct packet *packet,
	enum route_drop_reason *drop_reason
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	struct rte_ipv6_hdr *header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	if (header->hop_limits <= 1) {
		*drop_reason = ROUTE_DROP_TTL_EXPIRED;
		return LPM_VALUE_INVALID;
	}
	header->hop_limits -= 1;

	// Past the hop limit check a miss is the only remaining way to fail.
	*drop_reason = ROUTE_DROP_NO_ROUTE;
	return lpm_lookup(roots->lpm_v6, 16, header->dst_addr.a);
}

static void
route_set_packet_destination(struct packet *packet, struct route *route) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	/*
	 * FIXME: should we check that the packet starts from an
	 * ethernet header?
	 */
	struct rte_ether_hdr *ether_hdr =
		rte_pktmbuf_mtod_offset(mbuf, struct rte_ether_hdr *, 0);

	LOG_TRACEX(
		,
		"route_set_packet_destination [pre] "
		"src_mac: " RTE_ETHER_ADDR_PRT_FMT
		", dst_mac: " RTE_ETHER_ADDR_PRT_FMT,
		RTE_ETHER_ADDR_BYTES(&ether_hdr->src_addr),
		RTE_ETHER_ADDR_BYTES(&ether_hdr->dst_addr)
	);

	LOG_TRACEX(
		,
		"route_set_packet_destination [route] "
		"src_mac: " RTE_ETHER_ADDR_PRT_FMT
		", dst_mac: " RTE_ETHER_ADDR_PRT_FMT,
		RTE_ETHER_ADDR_BYTES((struct rte_ether_addr *)&route->src_addr),
		RTE_ETHER_ADDR_BYTES((struct rte_ether_addr *)&route->dst_addr)
	);

	memcpy(ether_hdr->dst_addr.addr_bytes,
	       route->dst_addr.addr,
	       sizeof(route->dst_addr));

	memcpy(ether_hdr->src_addr.addr_bytes,
	       route->src_addr.addr,
	       sizeof(route->src_addr));

	LOG_TRACEX(
		,
		"route_set_packet_destination [post] "
		"src_mac: " RTE_ETHER_ADDR_PRT_FMT
		", dst_mac: " RTE_ETHER_ADDR_PRT_FMT,
		RTE_ETHER_ADDR_BYTES(&ether_hdr->src_addr),
		RTE_ETHER_ADDR_BYTES(&ether_hdr->dst_addr)
	);
}

static void
route_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct route_module_config *route_config = container_of(
		module_ectx->abs_cp_module,
		struct route_module_config,
		cp_module
	);

	struct counter_storage *counter_storage =
		module_ectx->abs_counter_storage;

	// The table and its per-nexthop counters sit behind the module's
	// object link, resolved once per batch.
	struct module_object_link_ectx *link = object_link_get_address(
		module_ectx, route_config->fib_link_idx
	);
	if (link == NULL) {
		struct packet *packet;
		while ((packet = packet_list_pop(&packet_front->input)) != NULL
		) {
			packet_front_drop(packet_front, packet);
		}
		return;
	}
	struct route_fib_object *fib_object = container_of(
		link->abs_object_ectx->abs_cp_object,
		struct route_fib_object,
		cp_object
	);
	const struct route_fib *fib = &fib_object->fib;
	const struct route_fib_prepared *roots =
		(const struct route_fib_prepared *)
			link->abs_object_ectx->abs_object_prepared;
	struct counter_storage *routes_storage = link->abs_counter_storage;

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		uint32_t route_list_id = 0;
		// Nothing makes the helpers assign a reason, so keep the
		// historical one by default rather than misattribute a drop.
		enum route_drop_reason drop_reason = ROUTE_DROP_NO_ROUTE;
		const struct route_family_counter_ids *counters;

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			route_list_id =
				route_handle_v4(roots, packet, &drop_reason);
			counters = &route_config->counters_v4;
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			route_list_id =
				route_handle_v6(roots, packet, &drop_reason);
			counters = &route_config->counters_v6;
		} else {
			route_count_packet(
				counter_storage,
				route_config->drop_non_ip_counter_id,
				packet
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		if (route_list_id == LPM_VALUE_INVALID) {
			route_count_packet(
				counter_storage,
				drop_reason == ROUTE_DROP_TTL_EXPIRED
					? counters->drop_ttl_expired
					: counters->drop_no_route,
				packet
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		struct route_list *route_list =
			ADDR_OF(&fib->route_lists) + route_list_id;
		if (route_list->count == 0) {
			route_count_packet(
				counter_storage,
				counters->drop_empty_route_list,
				packet
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		// TODO: Route selection should be based on hash/NUMA/dp
		// instance/etc
		//
		// The high word of the 32-bit packet hash scaled by the list
		// size spreads the hash uniformly over the list.
		uint64_t route_index = ADDR_OF(&fib->route_indexes
		)[route_list->start +
		  (((uint64_t)packet->hash * route_list->count) >> 32)];

		struct route *route = ADDR_OF(&fib->routes) + route_index;

		// An index past the module's device table, or a device absent
		// from this generation, resolves nothing.
		struct module_device_target *device_target =
			module_ectx_device_target(
				module_ectx, route->device_id
			);
		if (device_target == NULL) {
			route_count_packet(
				counter_storage,
				counters->drop_device_unresolved,
				packet
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		route_set_packet_destination(packet, route);
		route_count_packet(
			counter_storage, counters->forwarded, packet
		);
		if (route->counter_id != COUNTER_INVALID) {
			route_count_packet(
				routes_storage, route->counter_id, packet
			);
		}
		module_ectx_route_output(
			module_ectx,
			packet_front,
			device_target->abs_output_entry,
			packet
		);
	}
}

static void
route_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	(void)cp_module;
}

// Resolves the roots of a FIB's trees into the object's per-context
// buffer, or refuses the generation with the errno of the first tree that
// does not resolve.
static int
route_fib_commit_ectx(
	struct object_ectx *object_ectx, struct cp_object *cp_object
) {
	struct route_fib_object *fib_object =
		container_of(cp_object, struct route_fib_object, cp_object);
	struct route_fib_prepared *roots =
		(struct route_fib_prepared *)object_ectx->abs_object_prepared;
	int rc = lpm_resolve(
		&cp_object->entity, &fib_object->fib.lpm_v6, &roots->lpm_v6
	);
	if (rc != 0) {
		return rc;
	}
	return lpm_resolve(
		&cp_object->entity, &fib_object->fib.lpm_v4, &roots->lpm_v4
	);
}

// The object factory shares the module factory's translation unit.
//
// An executable that loads the module links only its dataplane library
// and pulls this unit for the module factory, so the object factory rides
// along instead of needing a dependency of its own.
struct object *
new_object_route_fib() {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object == NULL) {
		return NULL;
	}

	snprintf(
		object->name, sizeof(object->name), "%s", ROUTE_FIB_OBJECT_TYPE
	);
	object->commit_ectx_handler = route_fib_commit_ectx;
	object->prepared_size = sizeof(struct route_fib_prepared);

	return object;
}

struct module *
new_module_route() {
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
		module->module.name, sizeof(module->module.name), "%s", "route"
	);
	module->module.handler = route_handle_packets;
	module->module.commit_handler = route_module_commit;

	return &module->module;
}
