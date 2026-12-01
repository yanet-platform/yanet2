#pragma once

/*
 * F22 native policy matcher, callable from the l3b dataplane.
 *
 * The format, bounds and address-match logic live in
 * policy_match_core.h (free of DPDK and packet dependencies, shared
 * with publisher-side joint checks); this header adds the packet
 * wrapper that extracts the network header addresses from one packet
 * and defers to the core.
 */

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include <rte_byteorder.h>
#include <rte_ether.h>
#include <rte_ip.h>

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "modules/l3b/dataplane/policy_match_core.h"

/*
 * l3b_acl_policy_match_hit selects the first-match native rule target for
 * one packet and reports the index of the rule it hit. See
 * policy_match_core.h for the record contract; the caller denies on a
 * NULL result. All accesses to the returned acl_target must happen while
 * the resolved record is held.
 *
 * The hit is written only on a successful match: a NULL result leaves it
 * untouched, so a caller must not read it after a miss.
 */
static inline const struct acl_target *
l3b_acl_policy_match_hit(
	const struct policy_record *record,
	size_t extent,
	const struct packet *packet,
	uint32_t *hit_out
) {
	if (packet == NULL) {
		return NULL;
	}
	const struct rte_mbuf *mbuf = packet_to_mbuf((struct packet *)packet);

	bool v6;
	uint32_t header_len;
	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		v6 = false;
		header_len = sizeof(struct rte_ipv4_hdr);
	} else if (
		packet->network_header.type ==
		rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV6)
	) {
		v6 = true;
		header_len = sizeof(struct rte_ipv6_hdr);
	} else {
		return NULL;
	}

	// rte_pktmbuf_mtod_offset does not validate data_len: a first
	// segment ending inside the IP header would read past it and feed
	// garbage into the matcher. Fail closed instead (the same length
	// discipline as l3b_mbuf_read_head in process.h).
	uint32_t head_len = rte_pktmbuf_data_len(mbuf);
	uint32_t offset = packet->network_header.offset;
	if (offset > head_len || header_len > head_len - offset) {
		return NULL;
	}
	const uint8_t *network =
		rte_pktmbuf_mtod_offset(mbuf, const uint8_t *, offset);

	const uint8_t *src;
	const uint8_t *dst;
	if (!v6) {
		const struct rte_ipv4_hdr *ip4 =
			(const struct rte_ipv4_hdr *)network;
		src = (const uint8_t *)&ip4->src_addr;
		dst = (const uint8_t *)&ip4->dst_addr;
	} else {
		const struct rte_ipv6_hdr *ip6 =
			(const struct rte_ipv6_hdr *)network;
		src = (const uint8_t *)&ip6->src_addr;
		dst = (const uint8_t *)&ip6->dst_addr;
	}

	return l3b_acl_policy_match_addresses_hit(
		record, extent, v6, src, dst, hit_out
	);
}

/*
 * l3b_acl_policy_match is the same match without the hit.
 */
static inline const struct acl_target *
l3b_acl_policy_match(
	const struct policy_record *record,
	size_t extent,
	const struct packet *packet
) {
	return l3b_acl_policy_match_hit(record, extent, packet, NULL);
}
