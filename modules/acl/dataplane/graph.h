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

// A packet without a transport header selects the zero port classes.
static inline uint32_t
acl_graph_service(
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports,
	const struct packet *packet,
	uint8_t path,
	uint32_t *src_port,
	uint32_t *dst_port
) {
	*src_port = 0;
	*dst_port = 0;
	if (path == ACL_PATH_TCP || path == ACL_PATH_UDP) {
		acl_lookup_port_pair(ports, packet, src_port, dst_port);
	}
	return vline_get(
		(struct vline *)&protocol->line,
		acl_graph_protocol(packet, path)
	);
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
		uint32_t src_port;
		uint32_t selector = acl_graph_service(
			protocol,
			ports,
			batch->packets[idx],
			batch->path[idx],
			&src_port,
			&dst_port[idx]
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

// Translate logical slots to word offsets in a table of shared runs.
//
// A set bit marks a change at that slot. Counting changes through the
// requested slot selects its value in the block's shared sequence.
static inline void
acl_lane_run_offsets(const uint32_t *table, uint32_t *offset, uint32_t count) {
	for (uint32_t idx = 0; idx < count; ++idx) {
		uint32_t slot = offset[idx];
		const uint32_t *header =
			table + 2 * (slot / ACL_RUN_BLOCK_SIZE);
		uint32_t shift =
			ACL_RUN_BLOCK_SIZE - 1 - slot % ACL_RUN_BLOCK_SIZE;
		offset[idx] =
			header[0] + __builtin_popcount(header[1] << shift);
	}
}

// A descriptor selects an aligned answer row and a lane. The lane maps
// the source to the local column shared by all rows in that group.
static inline __attribute__((always_inline)) void
acl_lane_answers(
	const struct acl_lanes *lanes,
	struct acl_family_batch *batch,
	uint32_t *rules,
	bool wide
) {
	const uint32_t mask = ACL_LANE_COUNT - 1;
	uint32_t *offset = batch->core;
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		uint32_t descriptor = offset[idx];
		uint32_t lane = descriptor & mask;
		size_t slot = (size_t)batch->left[idx] * ACL_LANE_COUNT + lane;
		uint32_t code;
		if (wide) {
			code = lanes->codes[slot];
		} else {
			uint32_t pair = lanes->codes[slot / 2];
			code = (pair >> (16 * (slot % 2))) & UINT16_MAX;
		}
		offset[idx] = (descriptor & ~mask) + code;
	}
	if (lanes->shared_answers) {
		acl_lane_run_offsets(lanes->answers, offset, batch->count);
	}
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		rules[batch->at[idx]] = lanes->answers[offset[idx]];
	}
}

static inline void
acl_classify_lanes(
	const struct acl_lanes *lanes,
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports,
	struct acl_family_batch *batch,
	uint32_t *rules
) {
	uint32_t *offset = batch->core;
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		uint32_t src, dst;
		uint32_t selector = acl_graph_service(
			protocol,
			ports,
			batch->packets[idx],
			batch->path[idx],
			&src,
			&dst
		);
		offset[idx] = lanes->services[selector + src + dst] +
			      batch->right[idx];
	}
	if (lanes->shared_destinations) {
		acl_lane_run_offsets(lanes->destinations, offset, batch->count);
	}
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		offset[idx] = lanes->destinations[offset[idx]];
	}
	if (lanes->code_words == ACL_LANE_COUNT) {
		acl_lane_answers(lanes, batch, rules, true);
	} else {
		acl_lane_answers(lanes, batch, rules, false);
	}
}
