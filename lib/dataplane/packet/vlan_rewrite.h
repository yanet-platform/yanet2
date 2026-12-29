#pragma once

#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include <rte_ether.h>

// An 802.1Q tag keeps the VLAN id in the low 12 bits of its control
// identifier.
#define VLAN_TAG_ID_MASK 0x0fff

/*
 * The VLAN id a frame carries, as the packet parser reads it: the low
 * 12 bits of the tag after the Ethernet header, or zero when untagged.
 *
 * Only the head segment is read, and the tag only once it lies there
 * whole; a frame announcing one that does not reports no id.
 */
static uint16_t
frame_vlan_id(const struct rte_mbuf *mbuf) {
	if (rte_pktmbuf_data_len(mbuf) <
	    sizeof(struct rte_ether_hdr) + sizeof(struct rte_vlan_hdr)) {
		return 0;
	}

	const struct rte_ether_hdr *ether_hdr =
		rte_pktmbuf_mtod(mbuf, const struct rte_ether_hdr *);
	if (ether_hdr->ether_type != rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN)) {
		return 0;
	}

	const struct rte_vlan_hdr *vlan_hdr = rte_pktmbuf_mtod_offset(
		mbuf, const struct rte_vlan_hdr *, sizeof(struct rte_ether_hdr)
	);
	return rte_be_to_cpu_16(vlan_hdr->vlan_tci) & VLAN_TAG_ID_MASK;
}

/*
 * Keeps the parsed headers on their bytes once a rewrite has moved part
 * of the frame.
 *
 * A header at or past the given offset lies in the moved part and shifts
 * by the delta; one before it stays. Only an absent header lies before
 * it: the transport header of a frame that is not IP, which the parser
 * leaves unrecorded at zero. That absent header must stay there, since
 * shifted it would name bytes of the Ethernet header or lie past the
 * frame.
 */
static inline void
move_parsed_headers(struct packet *packet, uint16_t from, int16_t delta) {
	if (packet->network_header.offset >= from) {
		packet->network_header.offset += delta;
	}
	if (packet->transport_header.offset >= from) {
		packet->transport_header.offset += delta;
	}
}

static inline void
vlan_rewrite(struct packet_front *packet_front, uint16_t tci) {
	// Downstream classifiers index by the 12-bit VLAN ID, excluding PCP and
	// DEI.
	const uint16_t output_vlan_id = tci & VLAN_TAG_ID_MASK;

	struct packet *packet = packet_list_pop(&packet_front->input);

	while (packet != NULL) {
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint16_t offset = 0;
		// Headers must fit in the head segment even when the packet is
		// chained.
		if (rte_pktmbuf_data_len(mbuf) < sizeof(struct rte_ether_hdr)) {
			packet_front_drop(packet_front, packet);
			goto next;
		}

		struct rte_ether_hdr *ether_hdr = rte_pktmbuf_mtod_offset(
			mbuf, struct rte_ether_hdr *, 0
		);
		offset += sizeof(struct rte_ether_hdr);

		if (tci == 0) {
			if (ether_hdr->ether_type !=
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN)) {
				packet_front_output(packet_front, packet);
				goto next;
			}

			if (rte_pktmbuf_data_len(mbuf) <
			    offset + sizeof(struct rte_vlan_hdr)) {
				packet_front_drop(packet_front, packet);
				goto next;
			}

			struct rte_vlan_hdr *vlan_hdr = rte_pktmbuf_mtod_offset(
				mbuf, struct rte_vlan_hdr *, offset
			);
			ether_hdr->ether_type = vlan_hdr->eth_proto;

			memmove(rte_pktmbuf_mtod_offset(
					mbuf,
					char *,
					sizeof(struct rte_vlan_hdr)
				),
				rte_pktmbuf_mtod(mbuf, char *),
				sizeof(struct rte_ether_hdr));
			rte_pktmbuf_adj(mbuf, sizeof(struct rte_vlan_hdr));
			packet_refresh_data_len(packet);
			// The frame behind the tag moved back over it, and the
			// parsed headers move with it.
			move_parsed_headers(
				packet,
				offset + sizeof(struct rte_vlan_hdr),
				-(int16_t)sizeof(struct rte_vlan_hdr)
			);

			// Removing the outer tag may expose another VLAN to
			// classifiers.
			packet->vlan = frame_vlan_id(mbuf);

			packet_front_output(packet_front, packet);
			goto next;
		}

		if (ether_hdr->ether_type ==
		    rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN)) {
			if (rte_pktmbuf_data_len(mbuf) <
			    offset + sizeof(struct rte_vlan_hdr)) {
				packet_front_drop(packet_front, packet);
				goto next;
			}

			struct rte_vlan_hdr *vlan_hdr = rte_pktmbuf_mtod_offset(
				mbuf, struct rte_vlan_hdr *, offset
			);

			vlan_hdr->vlan_tci = rte_cpu_to_be_16(tci);
			packet->vlan = output_vlan_id;

			packet_front_output(packet_front, packet);
			goto next;
		}

		if (packet_headroom_prepend(
			    mbuf, sizeof(struct rte_vlan_hdr)
		    ) == NULL) {
			packet_front_drop(packet_front, packet);
			goto next;
		}
		packet_refresh_data_len(packet);
		memmove(rte_pktmbuf_mtod(mbuf, char *),
			rte_pktmbuf_mtod_offset(
				mbuf, char *, sizeof(struct rte_vlan_hdr)
			),
			sizeof(struct rte_ether_hdr));
		// The frame behind the Ethernet header moved on by the tag,
		// and the parsed headers move with it.
		move_parsed_headers(
			packet,
			sizeof(struct rte_ether_hdr),
			(int16_t)sizeof(struct rte_vlan_hdr)
		);

		ether_hdr = rte_pktmbuf_mtod_offset(
			mbuf, struct rte_ether_hdr *, 0
		);
		offset = sizeof(struct rte_ether_hdr);

		struct rte_vlan_hdr *vlan_hdr = rte_pktmbuf_mtod_offset(
			mbuf, struct rte_vlan_hdr *, offset
		);

		vlan_hdr->vlan_tci = rte_cpu_to_be_16(tci);
		vlan_hdr->eth_proto = ether_hdr->ether_type;
		ether_hdr->ether_type = rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN);
		packet->vlan = output_vlan_id;

		packet_front_output(packet_front, packet);
		goto next;

	next:
		packet = packet_list_pop(&packet_front->input);
	}

	return;
}
