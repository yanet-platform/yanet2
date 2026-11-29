#pragma once

/*
 * Packet lookups of the unrdup endpoint classifiers.
 *
 * Each family reads the source address and the source port of a packet,
 * classifies them through the attribute classifiers the compile side
 * produced and joins and decodes the classes into the endpoint serving
 * both, as modules/unrdup/api/controlplane.c compiled them.
 */

#include <stdint.h>
#include <string.h>

#include <netinet/in.h>
#include <rte_byteorder.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_memcpy.h>

#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"
#include "lib/classify/classify.h"

#include "lib/classify/query.h"

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "config.h"

static inline void
unrdup_packet_get_net4_src_batch(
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
			addrs[idx] = ipv4_hdr->src_addr;
		} else {
			addrs[idx] = 0;
		}
	}
}

static inline void
unrdup_packet_get_net6_src_batch(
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
			rte_mov16(addrs + idx * NET6_LEN, ipv6_hdr->src_addr);
		} else {
			memset(addrs + idx * NET6_LEN, 0, NET6_LEN);
		}
	}
}

// The source port attribute: the source port of the TCP or the UDP
// segment, zero for anything else.
static inline void
unrdup_lookup_port_src(
	const struct classify_attr_port *attr,
	const struct packet **packets,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		const struct packet *packet = packets[idx];
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint16_t port = 0;

		// The head-length check protects the port read; an unread port
		// supplies a zero key.
		if (packet->transport_header.type == IPPROTO_TCP ||
		    packet->transport_header.type == IPPROTO_UDP) {
			if (rte_pktmbuf_data_len(mbuf) >=
			    packet->transport_header.offset + sizeof(port)) {
				memcpy(&port,
				       rte_pktmbuf_mtod_offset(
					       mbuf,
					       const void *,
					       packet->transport_header.offset
				       ),
				       sizeof(port));
				port = rte_be_to_cpu_16(port);
			}
		}

		results[idx] = vline_get((struct vline *)&attr->line, port);
	}
}

// Resolves the endpoint serving the IPv4 source and port of a packet.
static inline uint32_t
unrdup_classify_ip4(
	const struct unrdup_classifier_ip4 *cls, const struct packet *packet
) {
	const struct packet *packets[1] = {packet};
	uint32_t addrs4[1];
	uint32_t nets[1];
	uint32_t ports[1];
	uint32_t result[1];

	unrdup_packet_get_net4_src_batch(packets, addrs4, 1);
	classify_net4_lookup(&cls->src_attr, addrs4, nets, 1);

	unrdup_lookup_port_src(&cls->port_attr, packets, ports, 1);

	classify_combine(
		&cls->root_joint, &cls->rule_map, nets, ports, result, 1
	);
	return result[0];
}

// Resolves the endpoint serving the IPv6 source and port of a packet.
static inline uint32_t
unrdup_classify_ip6(
	const struct unrdup_classifier_ip6 *cls, const struct packet *packet
) {
	const struct packet *packets[1] = {packet};
	uint8_t addrs6[1][NET6_LEN];
	uint32_t nets[1];
	uint32_t ports[1];
	uint32_t result[1];

	unrdup_packet_get_net6_src_batch(packets, addrs6[0], 1);
	classify_net6_lookup(&cls->src_attr, addrs6[0], nets, 1);

	unrdup_lookup_port_src(&cls->port_attr, packets, ports, 1);

	classify_combine(
		&cls->root_joint, &cls->rule_map, nets, ports, result, 1
	);
	return result[0];
}
