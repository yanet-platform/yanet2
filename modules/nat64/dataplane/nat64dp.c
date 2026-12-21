/**
 * @file nat64dp.c
 * @brief Stateless NAT64 module dataplane implementation.
 *
 * The module owns the address-resolution policy: static IPv6<->IPv4 mapping
 * and prefix tables configured through the control plane. The RFC7915
 * packet translation itself lives in the shared
 * lib/dataplane/packet/nat64 library.
 *
 * References:
 * - RFC7915: IP/ICMP Translation Algorithm
 */

/* System headers */
#include <netinet/icmp6.h>
#include <stdbool.h>
#include <stdint.h>
#include <string.h>

/* DPDK headers */
#include <rte_common.h>
#include <rte_config.h>
#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_log.h>
#include <rte_mbuf.h>

#include "yanet_build_config.h"

/* Project headers */
#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/icmp.h"
#include "lib/dataplane/packet/nat64/nat64.h"
#include "lib/dataplane/packet/nat64/nat64_log.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "modules/nat64/dataplane/nat64dp.h"

/**
 * @brief Finds a mapping from IPv6 to IPv4 address
 *
 * This function searches the LPM (Longest Prefix Match) table for a mapping
 * from an IPv6 address to an IPv4 address. The search is performed using the
 * IPv6 address as the lookup key.
 *
 * @param config Pointer to the NAT64 module configuration containing mapping
 * tables. Must not be NULL.
 * @param prepared Pointer to the module's state of the execution context
 * holding the roots of the tables. Must not be NULL.
 * @param ip6 Pointer to the IPv6 address to look up (16 bytes). Must not be
 * NULL.
 *
 * @return Pointer to the found mapping structure on success, NULL on failure
 *
 * @note The function assumes the IPv6 address is in network byte order
 */
static struct ip4to6 *
find_ip6to4(
	const struct nat64_module_config *config,
	const struct nat64_prepared *prepared,
	const uint8_t *ip6
) {
	if (!config || !ip6) {
		return NULL;
	}

	// Search for a match in the LPM table
	uint32_t index = lpm_lookup(prepared->v6_to_v4, 16, ip6);
	if (index == LPM_VALUE_INVALID) {
		return NULL;
	}

	// Get a pointer to the corresponding entry in the mappings list
	if (index >= config->mappings.count) {
		return NULL;
	}

	return &ADDR_OF(&config->mappings.list)[index];
}

static const uint32_t *
find_quoted_dst(
	const struct nat64_module_config *config,
	const struct nat64_prepared *prepared,
	struct packet *packet,
	const struct rte_ipv6_hdr *ip
) {
	if (packet->transport_header.type != IPPROTO_ICMPV6) {
		return NULL;
	}

	size_t offset = packet->transport_header.offset;
	size_t quote_end =
		offset + sizeof(struct yanet_icmp6_hdr) + sizeof(*ip);
	size_t ip_end = packet->network_header.offset + sizeof(*ip) +
			rte_be_to_cpu_16(ip->payload_len);
	if (quote_end > ip_end || quote_end > packet_data_len(packet)) {
		return NULL;
	}

	const struct yanet_icmp6_hdr *icmp = rte_pktmbuf_mtod_offset(
		packet_to_mbuf(packet), const struct yanet_icmp6_hdr *, offset
	);
	const struct rte_ipv6_hdr *quote = (const void *)(icmp + 1);
	if ((icmp->icmp6_type & ICMP6_INFOMSG_MASK) ||
	    rte_ipv6_check_version(quote) != 0) {
		return NULL;
	}

	const struct ip4to6 *mapping =
		find_ip6to4(config, prepared, quote->dst_addr.a);
	return mapping ? &mapping->ip4 : NULL;
}

/**
 * @brief Finds a mapping from IPv4 to IPv6 address
 *
 * This function searches the LPM (Longest Prefix Match) table for a mapping
 * from an IPv4 address to an IPv6 address. The search is performed using the
 * IPv4 address as the lookup key.
 *
 * @param config Pointer to the NAT64 module configuration containing mapping
 * tables. Must not be NULL.
 * @param prepared Pointer to the module's state of the execution context
 * holding the roots of the tables. Must not be NULL.
 * @param ip4 Pointer to the source IPv4 address to look up (4 bytes).
 *            Must not be NULL and must point to a valid IPv4 address.
 *
 * @return Pointer to the found mapping structure on success,
 *         NULL on failure with the following possible reasons:
 *         - Invalid parameters (NULL config or ip4)
 *         - No matching prefix found in the LPM table
 *         - Invalid mapping index
 *
 * @see ip4to6
 * @see nat64_module_config
 *
 * @note The function assumes the IPv4 address is in network byte order
 */
static struct ip4to6 *
find_ip4to6(
	struct nat64_module_config *config,
	const struct nat64_prepared *prepared,
	uint32_t *ip4
) {
	if (!config || !ip4) {
		return NULL;
	}

	// Search for a match in the LPM table
	uint32_t index = lpm4_lookup(prepared->v4_to_v6, (uint8_t *)ip4);
	if (index == LPM_VALUE_INVALID) {
		return NULL;
	}

	// Get a pointer to the corresponding entry in the mappings list
	if (index >= config->mappings.count) {
		return NULL;
	}

	return &ADDR_OF(&config->mappings.list)[index];
}

// The identifications of one block.
//
// A context takes its identifications a block at a time: the hot path
// touches no word another context may write, and one block lost at a
// configuration swap, where every context's state is built anew, is all the
// scheme costs.
#define NAT64_IDENTIFICATION_BLOCK 64

// The module's sequence of identifications, in blocks
//
// One sequence for the whole module, taken from a block at a time by every
// execution context: translations of different workers and different
// configuration generations never share an identification until the
// sequence wraps. It outlives the configuration generations, which build
// every context's state anew, so a new generation continues where the last
// one stopped instead of starting over at identifications a router may
// still hold fragments of.
static uint32_t nat64_identification_blocks;

// Leaves the context the identifications a translation may take.
static void
nat64_refill_identifications(struct nat64_prepared *prepared, uint16_t need) {
	if ((uint16_t)(prepared->end - prepared->identification) >= need) {
		return;
	}
	uint16_t block = (uint16_t)(__atomic_add_fetch(
					    &nat64_identification_blocks,
					    NAT64_IDENTIFICATION_BLOCK,
					    __ATOMIC_RELAXED
				    ) -
				    NAT64_IDENTIFICATION_BLOCK);
	prepared->identification = block;
	prepared->end = block + NAT64_IDENTIFICATION_BLOCK;
}

/**
 * @brief Builds the translation context from the module configuration
 *
 * @param config Pointer to the NAT64 module configuration
 * @param prepared Pointer to the module's state of the execution context
 */
static struct nat64_ctx
nat64_ctx_from_config(
	struct nat64_module_config *config, struct nat64_prepared *prepared
) {
	return (struct nat64_ctx){
		.mtu_ipv4 = config->mtu.ipv4,
		.mtu_ipv6 = config->mtu.ipv6,
		.malformed = &config->stats.malformed_packets,
		.identification = &prepared->identification,
	};
}

/**
 * @brief Handles IPv6 packets for NAT64 translation
 *
 * Resolves the IPv4 source of the translation from the static mapping
 * table and applies the configured unknown-mapping policy before handing
 * the packet to the shared translation core.
 *
 * @param nat64_config Pointer to the NAT64 module configuration
 * @param prepared Pointer to the module's state of the execution context
 * @param packet Pointer to the packet structure containing the IPv6 header
 * @return 0 on success, -1 on failure
 */
static int
nat64_handle_v6(
	struct nat64_module_config *nat64_config,
	struct nat64_prepared *prepared,
	struct packet *packet
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (!mbuf) {
		RTE_LOG(ERR, NAT64, "Failed to get mbuf from packet\n");
		return -1;
	}

	struct rte_ipv6_hdr *ipv6_header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv6_hdr *, packet->network_header.offset
	);
	if (!ipv6_header) {
		RTE_LOG(ERR, NAT64, "Failed to get IPv6 header from mbuf\n");
		return -1;
	}

	struct ip4to6 *new_src_addr = find_ip6to4(
		nat64_config, prepared, (uint8_t *)&ipv6_header->src_addr
	);
	if (NULL == new_src_addr) {
		LOG_DBG(NAT64,
			"not found mapping for " IPv6_BYTES_FMT "\n",
			IPv6_BYTES(ipv6_header->src_addr.a));
		if (nat64_config->prefixes.drop_unknown_prefix) {
			uint32_t prefix_index = lpm_lookup(
				prepared->v6_prefixes,
				12,
				(uint8_t *)&ipv6_header->src_addr
			);
			if (prefix_index == LPM_VALUE_INVALID) {
				LOG_DBG(NAT64,
					"Dropping packet due to unknown IPv6 "
					"prefix\n");
				return -1;
			}
		}
		if (nat64_config->mappings.drop_unknown_mapping) {
			LOG_DBG(NAT64,
				"Dropping packet due to no IPv6->IPv4 mapping\n"
			);
			return -1;
		}
		return 0;
	}

	LOG_DBG(NAT64,
		"found mapping " IPv6_BYTES_FMT " -> " IPv4_BYTES_FMT "\n",
		IPv6_BYTES(ipv6_header->src_addr.a),
		IPv4_BYTES(RTE_BE32(new_src_addr->ip4)));

	// An error takes two identifications, its own and the one of the
	// datagram it quotes. Only a UDP datagram or a TCP segment directly
	// behind the IPv6 header is known to take one: an error may hide
	// behind any other header.
	nat64_refill_identifications(
		prepared,
		(ipv6_header->proto == IPPROTO_UDP ||
		 ipv6_header->proto == IPPROTO_TCP)
			? 1
			: 2
	);
	struct nat64_ctx ctx = nat64_ctx_from_config(nat64_config, prepared);
	const uint32_t *quoted_dst =
		find_quoted_dst(nat64_config, prepared, packet, ipv6_header);
	return nat64_translate_v6_to_v4(
		&ctx, packet, new_src_addr->ip4, quoted_dst
	);
}

/**
 * @brief Handles IPv4 packets for NAT64 translation
 *
 * Resolves the IPv6 source address and prefix of the translation from the
 * static mapping table and applies the configured unknown-mapping policy
 * before handing the packet to the shared translation core.
 *
 * @param nat64_config Pointer to the NAT64 module configuration
 * @param prepared Pointer to the module's state of the execution context
 * @param packet Pointer to the packet structure containing the IPv4 header
 * @return 0 on success, -1 on failure
 */
static int
nat64_handle_v4(
	struct nat64_module_config *nat64_config,
	struct nat64_prepared *prepared,
	struct packet *packet
) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (!mbuf) {
		RTE_LOG(ERR, NAT64, "Failed to get mbuf from packet\n");
		return -1;
	}

	struct rte_ipv4_hdr *ipv4_header = rte_pktmbuf_mtod_offset(
		mbuf, struct rte_ipv4_hdr *, packet->network_header.offset
	);
	if (!ipv4_header) {
		RTE_LOG(ERR, NAT64, "Failed to get IPv4 header from mbuf\n");
		return -1;
	}

	LOG_DBG(NAT64, "Processing IPv4 packet\n");

	uint32_t addr4 = ipv4_header->dst_addr;
	struct ip4to6 *entry = find_ip4to6(nat64_config, prepared, &addr4);
	if (!entry) {
		LOG_DBG(NAT64,
			"Failed to find IPv6 mapping for IPv4 "
			"address " IPv4_BYTES_FMT "\n",
			IPv4_BYTES_LE(addr4));
		if (nat64_config->mappings.drop_unknown_mapping) {
			LOG_DBG(NAT64,
				"Dropping packet due to no IPv4->IPv6 mapping\n"
			);
			return -1;
		}
		return 0;
	}

	LOG_DBG(NAT64,
		"Found IPv6 mapping for IPv4 address " IPv4_BYTES_FMT
		": " IPv6_BYTES_FMT "\n",
		IPv4_BYTES_LE(addr4),
		IPv6_BYTES(entry->ip6));

	struct nat64_ctx ctx = nat64_ctx_from_config(nat64_config, prepared);
	return nat64_translate_v4_to_v6(
		&ctx,
		packet,
		ADDR_OF(&nat64_config->prefixes.prefixes)[entry->prefix_index]
			.prefix,
		entry->ip6
	);
}

/**
 * @brief Main packet processing function for NAT64 translation
 *
 * Routes each input packet to the IPv4 or IPv6 handler by EtherType and
 * moves it to the output list on success or the drop list on failure.
 *
 * @param dp_worker Pointer to the dataplane worker (unused)
 * @param module_ectx Pointer to the module execution context carrying the
 * module configuration
 * @param packet_front Pointer to packet front structure containing the
 * input, output and drop lists
 */
void
nat64_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct nat64_module_config *nat64_config = container_of(
		module_ectx->abs_cp_module,
		struct nat64_module_config,
		cp_module
	);

	struct nat64_prepared *prepared = module_ectx->abs_module_prepared;

	struct packet *packet;
	while ((packet = packet_list_pop(&packet_front->input)) != NULL) {
		int result = -1; // Default to dropping unknown ether types

		if (packet->network_header.type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
			LOG_DBG(NAT64, "Start processing IPv4 packet\n");
			result =
				nat64_handle_v4(nat64_config, prepared, packet);
		} else if (packet->network_header.type ==
			   rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)) {
			LOG_DBG(NAT64, "Start processing IPv6 packet\n");
			result =
				nat64_handle_v6(nat64_config, prepared, packet);
		}

		if (result) {
			LOG_DBG(NAT64,
				"Dropping packet due to translation failure\n");
			packet_front_drop(packet_front, packet);
		} else {
			LOG_DBG(NAT64,
				"Packet successfully translated or passed "
				"through\n");
			packet_front_output(packet_front, packet);
		}
	}
}

// Resolves the roots of the module's trees into the context's state, or
// refuses the generation with the errno of the first tree that does not
// resolve.
static int
nat64_module_commit_ectx(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	struct nat64_module_config *config =
		container_of(cp_module, struct nat64_module_config, cp_module);
	struct nat64_prepared *prepared = module_ectx->abs_module_prepared;
	int rc = lpm_resolve(
		&cp_module->entity,
		&config->mappings.v4_to_v6,
		&prepared->v4_to_v6
	);
	if (rc != 0) {
		return rc;
	}
	rc = lpm_resolve(
		&cp_module->entity,
		&config->mappings.v6_to_v4,
		&prepared->v6_to_v4
	);
	if (rc != 0) {
		return rc;
	}
	return lpm_resolve(
		&cp_module->entity,
		&config->prefixes.v6_prefixes,
		&prepared->v6_prefixes
	);
}

static void
nat64_module_commit(struct dp_config *dp_config, struct cp_module *cp_module) {
	(void)dp_config;
	(void)cp_module;
}

struct module *
new_module_nat64() {
	struct nat64_module *module =
		(struct nat64_module *)malloc(sizeof(*module));

	if (module == NULL) {
		RTE_LOG(ERR, NAT64, "Failed to allocate memory for module\n");
		return NULL;
	}

	// The loader copies every field of the returned descriptor, so
	// heap garbage must not survive in the ones this constructor
	// leaves unset.
	memset(module, 0, sizeof(*module));

	snprintf(
		module->module.name, sizeof(module->module.name), "%s", "nat64"
	);
	module->module.handler = nat64_handle_packets;
	module->module.commit_handler = nat64_module_commit;
	module->module.commit_ectx_handler = nat64_module_commit_ectx;
	module->module.prepared_size = sizeof(struct nat64_prepared);

	return &module->module;
}
