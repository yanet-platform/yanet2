#pragma once

/*
 * Packet lookups of the route-mpls classifiers.
 *
 * Each family reads the destination address of every packet of a batch,
 * classifies it through the network classifier the compile side produced
 * and resolves the class into the first rule covering it, as
 * modules/route-mpls/controlplane/routemplsshm compiled them.
 */

#include <stdint.h>
#include <string.h>

#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_memcpy.h>

#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classify.h"

#include "lib/classify/query.h"

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "config.h"

static inline void
route_mpls_packet_get_net4_dst_batch(
	const struct packet **packets, uint32_t *addrs, uint32_t packet_count
) {
	for (uint32_t idx = 0; idx < packet_count; ++idx) {
		const struct packet *packet = packets[idx];
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		struct rte_ipv4_hdr *ipv4_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv4_hdr *,
			packet->network_header.offset
		);
		// The head-length check protects the address read.
		// An unread address supplies a zero key, not a fixed class.
		if (rte_pktmbuf_data_len(mbuf) >=
		    packet->network_header.offset +
			    sizeof(struct rte_ipv4_hdr)) {
			addrs[idx] = ipv4_hdr->dst_addr;
		} else {
			addrs[idx] = 0;
		}
	}
}

static inline void
route_mpls_packet_get_net6_dst_batch(
	const struct packet **packets, uint8_t *addrs, uint32_t packet_count
) {
	for (uint32_t idx = 0; idx < packet_count; ++idx) {
		const struct packet *packet = packets[idx];
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		struct rte_ipv6_hdr *ipv6_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv6_hdr *,
			packet->network_header.offset
		);
		// The head-length check protects the address read.
		// An unread address supplies a zero key, not a fixed class.
		if (rte_pktmbuf_data_len(mbuf) >=
		    packet->network_header.offset +
			    sizeof(struct rte_ipv6_hdr)) {
			rte_mov16(addrs + idx * NET6_LEN, ipv6_hdr->dst_addr.a);
		} else {
			memset(addrs + idx * NET6_LEN, 0, NET6_LEN);
		}
	}
}

// Fixed-size chunks bound dispatcher scratch independently of batch size.
#define ROUTE_MPLS_CLASSIFY_MAX_BATCH 256

// Resolves the first rule covering the IPv4 destination of every packet.
static inline void
route_mpls_classify_ip4(
	const struct route_mpls_classifier_ip4 *cls,
	const struct classify_net4_root *dst,
	const struct packet **packets,
	uint32_t *results,
	uint32_t packet_count
) {
	uint32_t nets[ROUTE_MPLS_CLASSIFY_MAX_BATCH];
	uint32_t addrs4[ROUTE_MPLS_CLASSIFY_MAX_BATCH];

	for (uint32_t off = 0; off < packet_count;
	     off += ROUTE_MPLS_CLASSIFY_MAX_BATCH) {
		uint32_t count =
			packet_count - off < ROUTE_MPLS_CLASSIFY_MAX_BATCH
				? packet_count - off
				: ROUTE_MPLS_CLASSIFY_MAX_BATCH;

		route_mpls_packet_get_net4_dst_batch(
			packets + off, addrs4, count
		);
		classify_net4_lookup(dst, addrs4, nets, count);
		classify_resolve(&cls->rule_map, nets, results + off, count);
	}
}

// Resolves the first rule covering the IPv6 destination of every packet.
static inline void
route_mpls_classify_ip6(
	const struct route_mpls_classifier_ip6 *cls,
	const struct classify_net6_roots *dst,
	const struct packet **packets,
	uint32_t *results,
	uint32_t packet_count
) {
	uint32_t nets[ROUTE_MPLS_CLASSIFY_MAX_BATCH];
	uint8_t addrs6[ROUTE_MPLS_CLASSIFY_MAX_BATCH][NET6_LEN];

	for (uint32_t off = 0; off < packet_count;
	     off += ROUTE_MPLS_CLASSIFY_MAX_BATCH) {
		uint32_t count =
			packet_count - off < ROUTE_MPLS_CLASSIFY_MAX_BATCH
				? packet_count - off
				: ROUTE_MPLS_CLASSIFY_MAX_BATCH;

		route_mpls_packet_get_net6_dst_batch(
			packets + off, addrs6[0], count
		);
		classify_net6_lookup(dst, addrs6[0], nets, count);
		classify_resolve(&cls->rule_map, nets, results + off, count);
	}
}
