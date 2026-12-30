#include "config.h"

#include <errno.h>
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

struct route_destination {
	struct device_entry_ectx *output;
	uint64_t *counter;
	struct ether_addr dst_addr;
	struct ether_addr src_addr;
};

struct route_family_counters {
	uint64_t *forwarded;
	uint64_t *drop_no_route;
	uint64_t *drop_ttl_expired;
	uint64_t *drop_empty_route_list;
	uint64_t *drop_device_unresolved;
};

// The FIB can be replaced independently of the module. Bind its addresses
// and the worker's counters to the generation that links them together.
struct route_prepared {
	const struct route_fib *fib;
	const struct route_list *lists;
	const uint64_t *indexes;
	const struct route_host *hosts;
	struct route_destination *destinations;
	struct memory_context *arena;
	struct route_family_counters ipv4;
	struct route_family_counters ipv6;
	uint64_t *drop_non_ip;
};

static struct route_family_counters
route_prepare_counters(
	struct counter_storage *storage,
	const struct route_family_counter_ids *ids
) {
	return (struct route_family_counters){
		.forwarded = counter_get_address(ids->forwarded, storage),
		.drop_no_route =
			counter_get_address(ids->drop_no_route, storage),
		.drop_ttl_expired =
			counter_get_address(ids->drop_ttl_expired, storage),
		.drop_empty_route_list = counter_get_address(
			ids->drop_empty_route_list, storage
		),
		.drop_device_unresolved = counter_get_address(
			ids->drop_device_unresolved, storage
		),
	};
}

static int
route_module_commit_ectx(struct module_ectx *ctx, struct cp_module *cp_module) {
	struct route_prepared *prepared = ctx->abs_module_prepared;
	if (prepared == NULL) {
		return -EINVAL;
	}
	const struct route_module_config *config =
		container_of(cp_module, struct route_module_config, cp_module);
	struct module_object_link_ectx *link =
		object_link_get_address(ctx, config->fib_link_idx);
	*prepared = (struct route_prepared){0};
	if (link == NULL) {
		return 0;
	}
	struct route_fib_object *object = container_of(
		link->abs_object_ectx->abs_cp_object,
		struct route_fib_object,
		cp_object
	);
	struct route_fib *fib = &object->fib;
	prepared->fib = fib;
	prepared->lists = ADDR_OF(&fib->route_lists);
	prepared->indexes = ADDR_OF(&fib->route_indexes);
	prepared->hosts = ADDR_OF(&object->hosts);
	prepared->ipv4 = route_prepare_counters(
		ctx->abs_counter_storage, &config->counters_v4
	);
	prepared->ipv6 = route_prepare_counters(
		ctx->abs_counter_storage, &config->counters_v6
	);
	prepared->drop_non_ip = counter_get_address(
		config->drop_non_ip_counter_id, ctx->abs_counter_storage
	);
	if (fib->route_count == 0) {
		return 0;
	}
	if (fib->route_count > SIZE_MAX / sizeof(struct route_destination)) {
		return -EOVERFLOW;
	}
	struct dp_config *dp = module_ectx_dp_config(ctx);
	if (dp == NULL) {
		return -EINVAL;
	}
	prepared->arena = &dp->memory_context;
	prepared->destinations = memory_balloc(
		prepared->arena,
		fib->route_count * sizeof(struct route_destination)
	);
	if (prepared->destinations == NULL) {
		return -ENOMEM;
	}
	const struct route *routes = ADDR_OF_NONNULL(&fib->routes);
	for (uint64_t idx = 0; idx < fib->route_count; ++idx) {
		const struct route *route = &routes[idx];
		struct module_device_target *device =
			module_ectx_device_target(ctx, route->device_id);
		struct route_destination *destination =
			&prepared->destinations[idx];
		*destination = (struct route_destination){
			.output = device == NULL ? NULL
						 : device->abs_output_entry,
			.dst_addr = route->dst_addr,
			.src_addr = route->src_addr,
		};
		if (device != NULL && route->counter_id != COUNTER_INVALID) {
			destination->counter = counter_get_address(
				route->counter_id, link->abs_counter_storage
			);
		}
	}
	return 0;
}

static void
route_module_release_ectx(
	struct module_ectx *ctx, struct cp_module *cp_module
) {
	(void)cp_module;
	struct route_prepared *prepared = ctx->abs_module_prepared;
	if (prepared->destinations != NULL) {
		memory_bfree(
			prepared->arena,
			prepared->destinations,
			prepared->fib->route_count *
				sizeof(struct route_destination)
		);
		prepared->destinations = NULL;
	}
}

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
route_count_packet(uint64_t *counters, struct packet *packet) {
	counters[0] += 1;
	counters[1] += packet_data_len(packet);
}

static uint32_t
route_handle_v4(
	const struct route_fib *fib,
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
	return lpm4_lookup(
		lpm_root(&fib->lpm_v4), (uint8_t *)&header->dst_addr
	);
}

static uint32_t
route_handle_v6(
	const struct route_fib *fib,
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
	return lpm_lookup(lpm_root(&fib->lpm_v6), 16, header->dst_addr.a);
}

static void
route_set_packet_destination(
	struct packet *packet, const struct route_destination *route
) {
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

	const struct route_prepared *prepared =
		module_ectx->abs_module_prepared;
	const struct route_fib *fib = prepared->fib;
	if (fib == NULL) {
		struct packet *packet;
		while ((packet = packet_list_pop(&packet_front->input)) != NULL
		) {
			packet_front_drop(packet_front, packet);
		}
		return;
	}
	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		uint32_t route_list_id = 0;
		// Nothing makes the helpers assign a reason, so keep the
		// historical one by default rather than misattribute a drop.
		enum route_drop_reason drop_reason = ROUTE_DROP_NO_ROUTE;
		const struct route_family_counters *counters;

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			route_list_id =
				route_handle_v4(fib, packet, &drop_reason);
			counters = &prepared->ipv4;
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			route_list_id =
				route_handle_v6(fib, packet, &drop_reason);
			counters = &prepared->ipv6;
		} else {
			route_count_packet(prepared->drop_non_ip, packet);
			packet_front_drop(packet_front, packet);
			continue;
		}

		if (route_list_id == LPM_VALUE_INVALID) {
			route_count_packet(
				drop_reason == ROUTE_DROP_TTL_EXPIRED
					? counters->drop_ttl_expired
					: counters->drop_no_route,
				packet
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		uint64_t route_index;
		if (route_list_id >= fib->route_list_count) {
			uint64_t host = route_list_id - fib->route_list_count;
			route_index = prepared->hosts[host].route;
		} else {
			const struct route_list *route_list =
				&prepared->lists[route_list_id];
			if (route_list->count == 0) {
				route_count_packet(
					counters->drop_empty_route_list, packet
				);
				packet_front_drop(packet_front, packet);
				continue;
			}

			// The high word spreads the packet hash over the list.
			uint64_t offset =
				((uint64_t)packet->hash * route_list->count) >>
				32;
			route_index =
				prepared->indexes[route_list->start + offset];
		}

		const struct route_destination *destination =
			&prepared->destinations[route_index];
		if (destination->output == NULL) {
			route_count_packet(
				counters->drop_device_unresolved, packet
			);
			packet_front_drop(packet_front, packet);
			continue;
		}

		route_set_packet_destination(packet, destination);
		route_count_packet(counters->forwarded, packet);
		if (destination->counter != NULL) {
			route_count_packet(destination->counter, packet);
		}
		module_ectx_route_output(
			module_ectx, packet_front, destination->output, packet
		);
	}
}

// Refuses the generation when a tree of the FIB does not hold its pages.
static int
route_fib_commit(struct dp_config *dp_config, struct cp_object *cp_object) {
	(void)dp_config;

	struct route_fib_object *fib_object =
		container_of(cp_object, struct route_fib_object, cp_object);
	int rc = lpm_check(&fib_object->fib.lpm_v6);
	if (rc != 0) {
		return rc;
	}
	return lpm_check(&fib_object->fib.lpm_v4);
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
	object->commit_handler = route_fib_commit;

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
	module->module.commit_ectx_handler = route_module_commit_ectx;
	module->module.release_ectx_handler = route_module_release_ectx;
	module->module.prepared_size = sizeof(struct route_prepared);

	return &module->module;
}
