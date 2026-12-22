#pragma once

/*
 * Packet lookups of the unrdup endpoint classifiers.
 *
 * Each family reads the source address straight out of the packet, and the
 * source port; it classifies them through the attribute classifiers the
 * control plane compiled and joins and decodes the classes into the
 * endpoint serving both.
 */

#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include <netinet/in.h>
#include <rte_byteorder.h>
#include <rte_ip.h>
#include <rte_mbuf.h>

#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"
#include "lib/classify/classify.h"

#include "lib/classify/query.h"

#include "lib/dataplane/config/vmap_lpm.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "config.h"

/*
 * Points at the bytes of a packet's network header from a byte offset
 * on, as many as asked for, or at zero bytes when they do not lie in
 * the head segment of a chained packet.
 *
 * The bound covers the bytes whole, so a read of them steps no further
 * than the data the segment holds. An absent address classifies as
 * zero.
 */
static inline const uint8_t *
unrdup_packet_header_bytes(
	const struct packet *packet, uint16_t offset, uint16_t len
) {
	static const uint8_t absent[NET6_LEN];

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	const uint32_t at = (uint32_t)packet->network_header.offset + offset;
	if (rte_pktmbuf_data_len(mbuf) < at + len) {
		return absent;
	}
	const uint8_t *header = rte_pktmbuf_mtod_offset(
		mbuf, const uint8_t *, packet->network_header.offset
	);
	return header + offset;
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
	uint32_t nets[1];
	uint32_t ports[1];
	uint32_t result[1];

	const struct classify_net4_root src =
		classify_net4_root_of(&cls->src_attr);
	nets[0] = classify_net4_lookup_addr(
		&src,
		unrdup_packet_header_bytes(
			packet,
			offsetof(struct rte_ipv4_hdr, src_addr),
			NET4_LEN
		)
	);

	unrdup_lookup_port_src(&cls->port_attr, packets, ports, 1);

	const struct value_rows root_joint = value_table_rows(&cls->root_joint);
	classify_combine(&root_joint, &cls->rule_map, nets, ports, result, 1);
	return result[0];
}

// Resolves the endpoint serving the IPv6 source and port of a packet.
static inline uint32_t
unrdup_classify_ip6(
	const struct unrdup_classifier_ip6 *cls, const struct packet *packet
) {
	const struct packet *packets[1] = {packet};
	uint32_t nets[1];
	uint32_t ports[1];
	uint32_t result[1];

	const struct classify_net6_roots src =
		classify_net6_roots_of(&cls->src_attr);
	nets[0] = classify_net6_lookup_addr(
		&src,
		unrdup_packet_header_bytes(
			packet,
			offsetof(struct rte_ipv6_hdr, src_addr),
			NET6_LEN
		)
	);

	unrdup_lookup_port_src(&cls->port_attr, packets, ports, 1);

	const struct value_rows root_joint = value_table_rows(&cls->root_joint);
	classify_combine(&root_joint, &cls->rule_map, nets, ports, result, 1);
	return result[0];
}
