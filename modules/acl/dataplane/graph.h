#pragma once

/*
 * An ACL graph maps a packet's field classes to its first matching rule.
 *
 * The device selects a root at publication. The protocol and source port
 * select a row of destination ports. For each address, destination first,
 * the upper bits select a page and the low byte selects a slot within it.
 * A slot holds a word offset into the next level or a final rule index.
 * Parents may share the same page.
 */

#include "filter_lookup.h"

// TCP flags and ICMP types share one axis because a packet carries at most
// one of them. The range identifies the protocol.
//
// A later fragment carries a protocol number but no transport header.
static inline uint32_t
acl_graph_protocol(const struct packet *packet, uint8_t path) {
	if (path == ACL_PATH_TCP) {
		return ACL_GRAPH_TCP_BASE + acl_packet_tcp_flags(packet);
	}
	if (path == ACL_PATH_ICMP) {
		return ACL_GRAPH_ICMP_BASE + acl_packet_icmp_type(packet);
	}
	uint32_t protocol = packet_transport_protocol(packet);
	return packet->fragment_offset != 0 ? ACL_GRAPH_FRAGMENT_BASE + protocol
					    : protocol;
}

// Walk one level for the whole batch before following dependent offsets.
static inline void
acl_classify_graph(
	const struct acl_graph *graph,
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports,
	struct acl_family_batch *batch,
	uint32_t *rules
) {
	const uint32_t *const *level = graph->level;
	const uint32_t *src = batch->left;
	const uint32_t *dst = batch->right;
	uint32_t dst_port[ACL_HANDLE_MAX_BATCH];
	uint32_t *offset = batch->core;
	uint32_t count = batch->count;

	for (uint32_t idx = 0; idx < count; ++idx) {
		const struct packet *packet = batch->packets[idx];
		uint8_t path = batch->path[idx];
		uint32_t src_port = 0;
		dst_port[idx] = 0;
		if (path == ACL_PATH_TCP || path == ACL_PATH_UDP) {
			acl_lookup_port_pair(
				ports, packet, &src_port, &dst_port[idx]
			);
		}
		uint32_t selector = vline_get(
			(struct vline *)&protocol->line,
			acl_graph_protocol(packet, path)
		);
		uint32_t root = selector * graph->source_ports + src_port;
		offset[idx] = level[ACL_GRAPH_ROOT][root];
	}
	for (uint32_t idx = 0; idx < count; ++idx) {
		offset[idx] =
			level[ACL_GRAPH_DST_PORT][offset[idx] + dst_port[idx]];
	}
	for (uint32_t idx = 0; idx < count; ++idx) {
		uint32_t page = dst[idx] / ACL_GRAPH_PAGE_SIZE;
		offset[idx] = level[ACL_GRAPH_DST_HIGH][offset[idx] + page];
	}
	for (uint32_t idx = 0; idx < count; ++idx) {
		uint32_t slot = dst[idx] % ACL_GRAPH_PAGE_SIZE;
		offset[idx] = level[ACL_GRAPH_DST_LOW][offset[idx] + slot];
	}
	for (uint32_t idx = 0; idx < count; ++idx) {
		uint32_t page = src[idx] / ACL_GRAPH_PAGE_SIZE;
		offset[idx] = level[ACL_GRAPH_SRC_HIGH][offset[idx] + page];
	}
	for (uint32_t idx = 0; idx < count; ++idx) {
		uint32_t slot = src[idx] % ACL_GRAPH_PAGE_SIZE;
		rules[batch->at[idx]] =
			level[ACL_GRAPH_SRC_LOW][offset[idx] + slot];
	}
}
