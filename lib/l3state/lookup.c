#include <string.h>

#include <rte_ether.h>
#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_tcp.h>
#include <rte_udp.h>

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "lib/statemap/fwmap.h"

#include "lookup.h"

void
l3s_key_of_packet(
	struct packet *packet, bool ports_present, struct l3s_key *key
) {
	memset(key, 0, sizeof(*key));

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);

	key->transport = packet->transport_header.type;
	key->ports_present = ports_present;
	if (ports_present) {
		// Both transports begin with the two network-order ports.
		rte_be16_t ports[2];
		memcpy(ports,
		       rte_pktmbuf_mtod_offset(
			       mbuf,
			       const void *,
			       packet->transport_header.offset
		       ),
		       sizeof(ports));
		key->src_port = rte_be_to_cpu_16(ports[0]);
		key->dst_port = rte_be_to_cpu_16(ports[1]);
	}

	if (packet->network_header.type ==
	    rte_cpu_to_be_16(RTE_ETHER_TYPE_IPV4)) {
		struct rte_ipv4_hdr *ipv4_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv4_hdr *,
			packet->network_header.offset
		);
		key->family = 4;
		memcpy(key->src_addr, &ipv4_hdr->src_addr, 4);
		memcpy(key->dst_addr, &ipv4_hdr->dst_addr, 4);
	} else {
		struct rte_ipv6_hdr *ipv6_hdr = rte_pktmbuf_mtod_offset(
			mbuf,
			struct rte_ipv6_hdr *,
			packet->network_header.offset
		);
		key->family = 6;
		memcpy(key->src_addr, ipv6_hdr->src_addr.a, 16);
		memcpy(key->dst_addr, ipv6_hdr->dst_addr.a, 16);
	}
}
