#pragma once

/*
 * Module authored attribute lookups of the forward classifiers.
 *
 * Each leaf routine reads one attribute classifier the compile side
 * produced. The network lookups classify straight out of the packets:
 * the library lookups ask the getters below for the bytes of an
 * address, and a getter points at where the address lies in the packet.
 * The dispatchers pair the leaves with the joints of the classifier
 * structs exactly as the control plane's builder joined them. A
 * dispatcher takes at most one handler batch, and its scratch holds the
 * classes of one batch.
 */

#include <rte_ip.h>
#include <rte_mbuf.h>
#include <stddef.h>
#include <stdint.h>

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

// Resolve the device class of an execution context: the context carries
// the module device id of the device entry it runs under, and the commit
// reads the device attribute at that id once, for every packet of the
// context. A device outside the module keeps the module device zero.
static inline uint32_t
fwd_lookup_device(
	const struct classify_attr_device *attr, uint32_t module_device_id
) {
	uint32_t device_id = module_device_id;
	if (device_id >= attr->line.size) {
		device_id = 0;
	}
	return vline_get((struct vline *)&attr->line, device_id);
}

// The VLAN class of one id.
static inline uint32_t
fwd_lookup_vlan(const struct classify_attr_line *attr, uint32_t vlan_id) {
	return vline_get((struct vline *)&attr->line, vlan_id);
}

/*
 * Points at the bytes of a packet's network header from a byte offset
 * on, as many as asked for, or at zero bytes when they do not lie in the
 * head segment of a chained packet.
 *
 * The bound covers the bytes whole, so a read of them steps no further
 * than the data the segment holds. An absent address classifies as
 * zero.
 */
static inline const uint8_t *
fwd_packet_header_bytes(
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

// The address getters of a batch held as packets: the key getters the
// network lookups of the batch take.
static inline const uint8_t *
fwd_packet_net4_src(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return fwd_packet_header_bytes(
		packet, offsetof(struct rte_ipv4_hdr, src_addr), NET4_LEN
	);
}

static inline const uint8_t *
fwd_packet_net4_dst(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return fwd_packet_header_bytes(
		packet, offsetof(struct rte_ipv4_hdr, dst_addr), NET4_LEN
	);
}

static inline const uint8_t *
fwd_packet_net6_src(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return fwd_packet_header_bytes(
		packet, offsetof(struct rte_ipv6_hdr, src_addr), NET6_LEN
	);
}

static inline const uint8_t *
fwd_packet_net6_dst(const void *keys, uint32_t idx) {
	const struct packet *packet = ((const struct packet *const *)keys)[idx];
	return fwd_packet_header_bytes(
		packet, offsetof(struct rte_ipv6_hdr, dst_addr), NET6_LEN
	);
}

/*
 * Inline dispatchers of the dataplane hot path. Every leaf routine and
 * every library core is called by name, so the compiler inlines the
 * leaves with their getters into the dispatcher body and no per
 * attribute indirect dispatch remains.
 *
 * The network pair of every family is joined through the joint of the
 * classifier; the caller combines the pair classes with the core
 * classes through the family root joint.
 */
static inline void
fwd_classify_net4(
	const struct fwd_classifier_net4 *cls,
	const struct forward_prepared *prepared,
	const struct packet **packets,
	uint32_t *classes,
	uint32_t packet_count
) {
	uint32_t src[FORWARD_HANDLE_MAX_BATCH];
	uint32_t dst[FORWARD_HANDLE_MAX_BATCH];

	classify_net4_lookup_by(
		&prepared->src4, fwd_packet_net4_src, packets, src, packet_count
	);
	classify_net4_lookup_by(
		&prepared->dst4, fwd_packet_net4_dst, packets, dst, packet_count
	);

	classify_joint_lookup(&cls->joint, src, dst, classes, packet_count);
}

static inline void
fwd_classify_net6(
	const struct fwd_classifier_net6 *cls,
	const struct forward_prepared *prepared,
	const struct packet **packets,
	uint32_t *classes,
	uint32_t packet_count
) {
	uint32_t src[FORWARD_HANDLE_MAX_BATCH];
	uint32_t dst[FORWARD_HANDLE_MAX_BATCH];

	classify_net6_lookup_by(
		&prepared->src6, fwd_packet_net6_src, packets, src, packet_count
	);
	classify_net6_lookup_by(
		&prepared->dst6, fwd_packet_net6_dst, packets, dst, packet_count
	);

	classify_joint_lookup(&cls->joint, src, dst, classes, packet_count);
}
