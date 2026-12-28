#pragma once

#include <string.h>

/*
 * An ACL graph maps a packet's field classes to its first matching rule.
 *
 * The device selects a root at publication. The protocol and source port
 * select a row of destination ports. Each port holds a page directory
 * offset or a mark. The destination selects a source row through that
 * directory or by extracting a rank from the mark.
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

// Each IPv6 edge carries an XOR difference, a row base and a selector.
//
// Rows share a sparse array. A different incoming byte means this slot
// belongs to another row, so the accumulated default is already final.
static inline uint64_t
acl_fieldmark_net6(const uint32_t *tree, const uint8_t *addr) {
	const uint32_t *edge = tree;
	uint64_t value = 0;
	for (;;) {
		uint64_t delta;
		memcpy(&delta, edge, sizeof(delta));
		value ^= delta;
		uint32_t base = edge[2];
		if (base == 0) {
			return value;
		}
		if (base >> 31) {
			// A single comparison covers all bytes with the same
			// default. The matching edge follows the mask and key.
			const uint32_t *guard =
				tree + 4ULL * (base & 0x7fffffff);
			__uint128_t address, mask, key;
			memcpy(&address, addr, sizeof(address));
			memcpy(&mask, guard, sizeof(mask));
			memcpy(&key, guard + 4, sizeof(key));
			if ((address & mask) != key) {
				return value;
			}
			edge = guard + 8;
			continue;
		}
		uint32_t key = addr[edge[3] & 15];
		edge = tree + 4ULL * (base + key);
		if ((edge[3] >> 8) != key + 1) {
			return value;
		}
	}
}

// The tag selects one field of a 128-bit port mark and the start of
// the associated column. A zero-width field selects its only cell.
static inline uint32_t
acl_fieldmark_cell(const uint32_t *const *level, uint32_t port, uint64_t tag) {
	uint32_t shift = tag & 127;
	uint32_t width = (tag >> 7) & 63;
	const uint32_t *mark = level[ACL_GRAPH_DST_PORT] + 4ULL * port;
	uint64_t word;
	memcpy(&word, mark + 2 * (shift / 64), sizeof(word));
	uint64_t rank = (word >> (shift % 64)) & ((UINT64_C(1) << width) - 1);
	return (tag >> 13) + rank;
}

// Only nonconstant rows need a source lookup.
//
// Each destination cell supplies a default and a selector for exceptions.
// The rank tag distinguishes the row's own exceptions from other rows
// sharing the same array.
static inline void
acl_fieldmark_overlay(
	const struct acl_graph *graph,
	struct acl_family_batch *batch,
	uint32_t *rules,
	const uint32_t *dst_port,
	const uint64_t *tags
) {
	const uint32_t *const *level = graph->level;
	uint32_t *edges = batch->core;
	uint32_t *ranks = batch->left;
	uint8_t active[ACL_HANDLE_MAX_BATCH];
	uint32_t needed = 0;
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		uint32_t cell = acl_fieldmark_cell(
			level, edges[idx] + dst_port[idx], tags[idx]
		);
		const uint32_t *row = level[ACL_GRAPH_DST_LOW] + 2ULL * cell;
		rules[batch->at[idx]] = row[1];
		active[needed] = idx;
		edges[needed] = row[0];
		needed += row[0] != UINT32_MAX;
	}
	for (uint32_t idx = 0; idx < needed; ++idx) {
		ranks[idx] = acl_fieldmark_net6(
			graph->net6_source,
			acl_packet_net6_src(batch->packets, active[idx])
		);
	}
	for (uint32_t idx = 0; idx < needed; ++idx) {
		uint32_t lane = edges[idx] % ACL_SOURCE_LANES;
		uint64_t word = (uint64_t)ranks[idx] * (ACL_SOURCE_LANES / 2) +
				lane / 2;
		ranks[idx] =
			(level[ACL_GRAPH_SRC_HIGH][word] >> (16 * (lane % 2))) &
			UINT16_MAX;
	}
	uint32_t bits = graph->source_rank_bits;
	uint32_t mask = (1U << bits) - 1;
	for (uint32_t idx = 0; idx < needed; ++idx) {
		uint32_t slot = edges[idx] / ACL_SOURCE_LANES + ranks[idx];
		uint32_t value = level[ACL_GRAPH_SRC_LOW][slot];
		if ((value & mask) == ranks[idx] + 1) {
			rules[batch->at[active[idx]]] = (value >> bits) - 1;
		}
	}
}

// Walk one level for the whole batch before following dependent offsets.
static inline __attribute__((always_inline)) void
acl_classify_graph(
	const struct acl_graph *graph,
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports,
	struct acl_family_batch *batch,
	uint32_t *rules,
	bool fieldmark
) {
	const uint32_t *const *level = graph->level;
	uint32_t *src = batch->left;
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
	if (fieldmark && graph->net6_source != NULL) {
		uint64_t tags[ACL_HANDLE_MAX_BATCH];
		for (uint32_t idx = 0; idx < count; ++idx) {
			tags[idx] = acl_fieldmark_net6(
				level[ACL_GRAPH_DST_HIGH],
				acl_packet_net6_dst(batch->packets, idx)
			);
		}
		if (graph->source_rank_bits != 0) {
			acl_fieldmark_overlay(
				graph, batch, rules, dst_port, tags
			);
			return;
		}
		uint8_t active[ACL_HANDLE_MAX_BATCH];
		uint32_t needed = 0;
		for (uint32_t idx = 0; idx < count; ++idx) {
			uint32_t cell = acl_fieldmark_cell(
				level, offset[idx] + dst_port[idx], tags[idx]
			);
			uint32_t row = level[ACL_GRAPH_DST_LOW][cell];
			rules[batch->at[idx]] = (~row) - 1;
			active[needed] = idx;
			offset[needed] = row;
			needed += row < graph->source_words;
		}
		for (uint32_t idx = 0; idx < needed; ++idx) {
			src[idx] = acl_fieldmark_net6(
				graph->net6_source,
				acl_packet_net6_src(batch->packets, active[idx])
			);
		}
		for (uint32_t idx = 0; idx < needed; ++idx) {
			uint32_t page = src[idx] / ACL_FIELDMARK_PAGE_SIZE;
			offset[idx] =
				level[ACL_GRAPH_SRC_HIGH][offset[idx] + page];
		}
		for (uint32_t idx = 0; idx < needed; ++idx) {
			uint32_t slot = src[idx] % ACL_FIELDMARK_PAGE_SIZE;
			rules[batch->at[active[idx]]] =
				level[ACL_GRAPH_SRC_LOW][offset[idx] + slot];
		}
		return;
	}
	if (fieldmark) {
		for (uint32_t idx = 0; idx < count; ++idx) {
			uint64_t tag;
			memcpy(&tag,
			       level[ACL_GRAPH_DST_HIGH] + 2ULL * dst[idx],
			       sizeof(tag));
			uint32_t cell = acl_fieldmark_cell(
				level, offset[idx] + dst_port[idx], tag
			);
			offset[idx] = level[ACL_GRAPH_DST_LOW][cell];
		}
	} else {
		for (uint32_t idx = 0; idx < count; ++idx) {
			offset[idx] = level[ACL_GRAPH_DST_PORT]
					   [offset[idx] + dst_port[idx]];
		}
		for (uint32_t idx = 0; idx < count; ++idx) {
			uint32_t page = dst[idx] / ACL_GRAPH_PAGE_SIZE;
			offset[idx] =
				level[ACL_GRAPH_DST_HIGH][offset[idx] + page];
		}
		for (uint32_t idx = 0; idx < count; ++idx) {
			uint32_t slot = dst[idx] % ACL_GRAPH_PAGE_SIZE;
			offset[idx] =
				level[ACL_GRAPH_DST_LOW][offset[idx] + slot];
		}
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
