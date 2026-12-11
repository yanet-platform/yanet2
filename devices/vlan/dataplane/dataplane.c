#include "config.h"

#include <rte_ether.h>

#include "common/container_of.h"

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"

#include "lib/dataplane/device/device.h"

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

#include "lib/dataplane/pipeline/pipeline.h"

static void
vlan_input_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;
	(void)device_ectx;

	packet_front_pass(packet_front);
}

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

static void
vlan_output_handle(
	struct dp_worker *dp_worker,
	struct device_ectx *device_ectx,
	struct packet_front *packet_front
) {
	(void)dp_worker;

	struct cp_device *cp_device = device_ectx->abs_cp_device;
	struct cp_device_vlan *cp_device_vlan =
		container_of(cp_device, struct cp_device_vlan, cp_device);
	// The id of the output tag, kept to its 12 bits the way a tag is
	// read off a frame: the output pipelines index their VLAN
	// classifiers by this value without a bound.
	const uint16_t output_vlan_id = cp_device_vlan->vlan & VLAN_TAG_ID_MASK;

	struct packet *packet = packet_list_pop(&packet_front->input);

	while (packet != NULL) {
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint16_t offset = 0;
		// Every header access below stays inside the head segment,
		// so each length guard bounds the head, not the chained
		// total: a frame whose headers do not fit the head segment
		// is dropped, not chased.
		if (rte_pktmbuf_data_len(mbuf) < sizeof(struct rte_ether_hdr)) {
			packet_front_drop(packet_front, packet);
			goto next;
		}

		struct rte_ether_hdr *ether_hdr = rte_pktmbuf_mtod_offset(
			mbuf, struct rte_ether_hdr *, 0
		);
		offset += sizeof(struct rte_ether_hdr);

		if (cp_device_vlan->vlan == 0) {
			if (ether_hdr->ether_type !=
			    rte_cpu_to_be_16(RTE_ETHER_TYPE_VLAN)) {
				/*
				 * No output tag is set for device and the
				 * packet does not have one - nothing to do.
				 * An untagged frame reports no VLAN already.
				 */
				packet_front_output(packet_front, packet);
				goto next;
			}

			/*
			 * We do not care about the header after the vlan one so
			 * just drop the vlan.
			 */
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

			/*
			 * The device's output pipelines classify the frame
			 * that leaves, so the packet reports the tag it
			 * carries now: none, or the second tag of a
			 * double-tagged frame.
			 */
			packet->vlan = frame_vlan_id(mbuf);

			packet_front_output(packet_front, packet);
			goto next;
		}

		// We have to set vlan tag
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

			// Just update the tag
			vlan_hdr->vlan_tci =
				rte_cpu_to_be_16(cp_device_vlan->vlan);
			packet->vlan = output_vlan_id;

			packet_front_output(packet_front, packet);
			goto next;
		}

		// Inject new vlan header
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

		vlan_hdr->vlan_tci = rte_cpu_to_be_16(cp_device_vlan->vlan);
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

struct device_vlan {
	struct device device;
};

static void
vlan_device_commit(struct dp_config *dp_config, struct cp_device *cp_device) {
	(void)dp_config;
	(void)cp_device;
}

struct device *
new_device_vlan() {
	struct device_vlan *device_vlan =
		(struct device_vlan *)malloc(sizeof(struct device_vlan));

	if (device_vlan == NULL) {
		return NULL;
	}

	snprintf(
		device_vlan->device.name,
		sizeof(device_vlan->device.name),
		"%s",
		"vlan"
	);
	device_vlan->device.input_handler = vlan_input_handle;
	device_vlan->device.output_handler = vlan_output_handle;
	device_vlan->device.commit_handler = vlan_device_commit;

	return &device_vlan->device;
}
