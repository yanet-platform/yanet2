#pragma once

/*
 * Module authored attribute lookups of the mirror classifiers.
 *
 * Each leaf routine reads one attribute classifier the compile side
 * produced and yields the class of every packet of the batch; the network
 * getters are batched so the parsing loops amortize over the batch, and
 * gather the two address sides of a family in one pass. The dispatchers
 * below pair the leaves with the joints of the classifier structs exactly
 * as the control plane's builder joined them.
 */

#include <rte_ip.h>
#include <rte_mbuf.h>
#include <rte_memcpy.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/line.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classify.h"

#include "lib/classify/query.h"

#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"

#include "config.h"

// Resolve the device class of the whole invocation: the context carries
// the module device id of the device entry it executes under, so the
// device attribute reads that id instead of each packet's device. A
// device outside the module keeps the module device zero.
static inline uint32_t
mirror_lookup_device(
	const struct classify_attr_device *attr, uint32_t module_device_id
) {
	uint32_t device_id = module_device_id;
	if (device_id >= attr->line.size) {
		device_id = 0;
	}
	return vline_get((struct vline *)&attr->line, device_id);
}

static inline void
mirror_lookup_vlan(
	const struct classify_attr_line *attr,
	const struct packet **packets,
	uint32_t *results,
	uint32_t count
) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		const uint16_t vlan_id = packets[idx]->vlan;
		results[idx] = vline_get((struct vline *)&attr->line, vlan_id);
	}
}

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
mirror_packet_header_bytes(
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

// The IPv4 address at the pointer, one big-endian word.
static inline uint32_t
mirror_packet_net4_word(const uint8_t *addr) {
	uint32_t word;
	memcpy(&word, addr, NET4_LEN);
	return word;
}

/*
 * Gathers both address sides of a batch in one pass over the packets.
 *
 * A packet is located once for its two addresses: the descriptor, the
 * mbuf and the header line of each packet are read together, and the
 * lookups that follow take their keys from the scratch alone.
 */
static inline void
mirror_packet_get_net4_batch(
	const struct packet **packets,
	uint32_t *src_addrs,
	uint32_t *dst_addrs,
	uint32_t packet_count
) {
	for (uint32_t idx = 0; idx < packet_count; ++idx) {
		const struct packet *packet = packets[idx];
		src_addrs[idx] =
			mirror_packet_net4_word(mirror_packet_header_bytes(
				packet,
				offsetof(struct rte_ipv4_hdr, src_addr),
				NET4_LEN
			));
		dst_addrs[idx] =
			mirror_packet_net4_word(mirror_packet_header_bytes(
				packet,
				offsetof(struct rte_ipv4_hdr, dst_addr),
				NET4_LEN
			));
	}
}

// Gathers both address sides of an IPv6 batch in one pass, as the IPv4
// getter does.
static inline void
mirror_packet_get_net6_batch(
	const struct packet **packets,
	uint8_t *src_addrs,
	uint8_t *dst_addrs,
	uint32_t packet_count
) {
	for (uint32_t idx = 0; idx < packet_count; ++idx) {
		const struct packet *packet = packets[idx];
		rte_mov16(
			src_addrs + idx * NET6_LEN,
			mirror_packet_header_bytes(
				packet,
				offsetof(struct rte_ipv6_hdr, src_addr),
				NET6_LEN
			)
		);
		rte_mov16(
			dst_addrs + idx * NET6_LEN,
			mirror_packet_header_bytes(
				packet,
				offsetof(struct rte_ipv6_hdr, dst_addr),
				NET6_LEN
			)
		);
	}
}

/*
 * Inline dispatchers of the dataplane hot path. Every leaf routine and
 * every library core is called by name, so the compiler inlines the
 * leaves with their packet getters into the dispatcher body and no per
 * attribute indirect dispatch remains. Every projection classification
 * is self contained: the joints and the decoder live in the projection
 * classifier itself.
 */

// The chunk of packets every dispatcher's fixed scratch holds, whatever
// the batch size.
//
// The IPv6 dispatcher, the largest, keeps two addresses of sixteen bytes
// per packet beside its four class arrays: its frame is twelve kilobytes
// of stack.
#define MIRROR_CLASSIFY_MAX_BATCH 256

static inline void
mirror_classify_vlan(
	const struct mirror_classifier_vlan *cls,
	uint32_t module_device_id,
	const struct packet **packets,
	uint32_t *results,
	uint32_t packet_count
) {
	uint32_t dev_class =
		mirror_lookup_device(&cls->dev_attr, module_device_id);
	uint32_t dev[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t vlan[MIRROR_CLASSIFY_MAX_BATCH];

	for (uint32_t off = 0; off < packet_count;
	     off += MIRROR_CLASSIFY_MAX_BATCH) {
		uint32_t count = packet_count - off < MIRROR_CLASSIFY_MAX_BATCH
					 ? packet_count - off
					 : MIRROR_CLASSIFY_MAX_BATCH;
		const struct packet **batch = packets + off;

		mirror_lookup_vlan(&cls->vlan_attr, batch, vlan, count);

		// The joint chains in place through the device array, so the
		// joined classes need no frame of their own. The device side
		// is the context constant, so the join takes it directly.
		classify_joint_lookup_const(
			&cls->joint, dev_class, vlan, dev, count
		);
		classify_resolve(&cls->rule_map, dev, results + off, count);
	}
}

static inline void
mirror_classify_ip4(
	const struct mirror_classifier_ip4 *cls,
	const struct mirror_prepared *prepared,
	uint32_t module_device_id,
	const struct packet **packets,
	uint32_t *results,
	uint32_t packet_count
) {
	uint32_t dev_class =
		mirror_lookup_device(&cls->dev_attr, module_device_id);
	uint32_t dev[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t vlan[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t n4s[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t n4d[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t src_addrs[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t dst_addrs[MIRROR_CLASSIFY_MAX_BATCH];

	for (uint32_t off = 0; off < packet_count;
	     off += MIRROR_CLASSIFY_MAX_BATCH) {
		uint32_t count = packet_count - off < MIRROR_CLASSIFY_MAX_BATCH
					 ? packet_count - off
					 : MIRROR_CLASSIFY_MAX_BATCH;
		const struct packet **batch = packets + off;

		mirror_lookup_vlan(&cls->vlan_attr, batch, vlan, count);

		mirror_packet_get_net4_batch(
			batch, src_addrs, dst_addrs, count
		);
		classify_net4_lookup(&prepared->src4, src_addrs, n4s, count);
		classify_net4_lookup(&prepared->dst4, dst_addrs, n4d, count);

		// The joint stages chain in place through the class arrays:
		// every join consumes the partial classes of its two sides
		// and leaves its own in the array of its left side, so the
		// three stages need no frame of their own. The device side
		// of the first join is the context constant, so the join
		// takes it directly and the device array carries only its
		// result onward.
		classify_joint_lookup_const(
			&cls->dev_vlan_joint, dev_class, vlan, dev, count
		);
		classify_joint_lookup(&cls->nets_joint, n4s, n4d, n4s, count);
		classify_joint_lookup(&cls->root_joint, dev, n4s, dev, count);
		classify_resolve(&cls->rule_map, dev, results + off, count);
	}
}

static inline void
mirror_classify_ip6(
	const struct mirror_classifier_ip6 *cls,
	const struct mirror_prepared *prepared,
	uint32_t module_device_id,
	const struct packet **packets,
	uint32_t *results,
	uint32_t packet_count
) {
	uint32_t dev_class =
		mirror_lookup_device(&cls->dev_attr, module_device_id);
	uint32_t dev[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t vlan[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t n6s[MIRROR_CLASSIFY_MAX_BATCH];
	uint32_t n6d[MIRROR_CLASSIFY_MAX_BATCH];
	uint8_t src_addrs[MIRROR_CLASSIFY_MAX_BATCH][NET6_LEN];
	uint8_t dst_addrs[MIRROR_CLASSIFY_MAX_BATCH][NET6_LEN];

	for (uint32_t off = 0; off < packet_count;
	     off += MIRROR_CLASSIFY_MAX_BATCH) {
		uint32_t count = packet_count - off < MIRROR_CLASSIFY_MAX_BATCH
					 ? packet_count - off
					 : MIRROR_CLASSIFY_MAX_BATCH;
		const struct packet **batch = packets + off;

		mirror_lookup_vlan(&cls->vlan_attr, batch, vlan, count);

		mirror_packet_get_net6_batch(
			batch, src_addrs[0], dst_addrs[0], count
		);
		classify_net6_lookup(&prepared->src6, src_addrs[0], n6s, count);
		classify_net6_lookup(&prepared->dst6, dst_addrs[0], n6d, count);

		// The joint stages chain in place through the class arrays:
		// every join consumes the partial classes of its two sides
		// and leaves its own in the array of its left side, so the
		// three stages need no frame of their own. The device side
		// of the first join is the context constant, so the join
		// takes it directly and the device array carries only its
		// result onward.
		classify_joint_lookup_const(
			&cls->dev_vlan_joint, dev_class, vlan, dev, count
		);
		classify_joint_lookup(&cls->nets_joint, n6s, n6d, n6s, count);
		classify_joint_lookup(&cls->root_joint, dev, n6s, dev, count);
		classify_resolve(&cls->rule_map, dev, results + off, count);
	}
}
