#pragma once

#include <errno.h>
#include <stdbool.h>
#include <stdint.h>

#include "lib/dataplane/config/vmap.h"

#include "config.h"

static inline uint64_t
acl_graph_page_count(uint32_t classes) {
	return ((uint64_t)classes + ACL_GRAPH_PAGE_SIZE - 1) /
	       ACL_GRAPH_PAGE_SIZE;
}

static inline bool
acl_graph_valid_classes(enum acl_graph_axis axis, uint32_t count) {
	if (count == 0) {
		return false;
	}
	if (axis == ACL_GRAPH_AXIS_SRC || axis == ACL_GRAPH_AXIS_DST) {
		return true;
	}
	return count <= ACL_GRAPH_MAX_DIRECT_CLASSES;
}

// Check the slice and the dimensions needed to split it into whole pages.
//
// The control plane supplies valid class numbers, page offsets and rule
// indices, just as it does for the lookup tables.
static inline int
acl_graph_check(const struct shm_vmap_desc *slice, bool ipv6) {
	int rc = dp_vmap_check(slice, sizeof(uint32_t));
	if (rc != 0) {
		return rc;
	}

	const struct acl_graph_header *header = slice->abs_view;
	uint64_t total = sizeof(*header) / sizeof(uint32_t);
	if (slice->elem_len < total) {
		return -EINVAL;
	}
	const uint32_t *classes = header->classes;
	for (uint32_t idx = 0; idx < ACL_GRAPH_AXES; ++idx) {
		if (!acl_graph_valid_classes(idx, classes[idx])) {
			return -EINVAL;
		}
	}
	const uint32_t *lengths = header->lengths;
	uint64_t widths[ACL_GRAPH_LEVELS] = {
		[ACL_GRAPH_ROOT] = (uint64_t)classes[ACL_GRAPH_AXIS_DEVICE] *
				   classes[ACL_GRAPH_AXIS_PROTOCOL] *
				   classes[ACL_GRAPH_AXIS_SRC_PORT],
		[ACL_GRAPH_DST_PORT] = classes[ACL_GRAPH_AXIS_DST_PORT],
		[ACL_GRAPH_DST_HIGH] =
			acl_graph_page_count(classes[ACL_GRAPH_AXIS_DST]),
		[ACL_GRAPH_DST_LOW] = ACL_GRAPH_PAGE_SIZE,
		[ACL_GRAPH_SRC_HIGH] =
			acl_graph_page_count(classes[ACL_GRAPH_AXIS_SRC]),
		[ACL_GRAPH_SRC_LOW] = ACL_GRAPH_PAGE_SIZE,
	};
	if (header->format == ACL_GRAPH_FIELDMARK && ipv6) {
		widths[ACL_GRAPH_SRC_HIGH] =
			((uint64_t)classes[ACL_GRAPH_AXIS_SRC] +
			 ACL_FIELDMARK_PAGE_SIZE - 1) /
			ACL_FIELDMARK_PAGE_SIZE;
		widths[ACL_GRAPH_SRC_LOW] = ACL_FIELDMARK_PAGE_SIZE;
		if (header->net6_source_words == 0 ||
		    header->net6_source_words % 4 != 0) {
			return -EINVAL;
		}
		total += header->net6_source_words;
	} else if (header->net6_source_words != 0 ||
		   header->source_rank_bits != 0) {
		return -EINVAL;
	}
	if (header->format == ACL_GRAPH_FIELDMARK) {
		widths[ACL_GRAPH_DST_PORT] *= 4;
		if (!ipv6 && lengths[ACL_GRAPH_DST_HIGH] !=
				     2ULL * classes[ACL_GRAPH_AXIS_DST]) {
			return -EINVAL;
		}
		widths[ACL_GRAPH_DST_HIGH] = ipv6 ? 4 : 2;
		widths[ACL_GRAPH_DST_LOW] = 1;
		if (header->source_rank_bits != 0) {
			if (header->source_rank_bits > 16 ||
			    lengths[ACL_GRAPH_SRC_HIGH] !=
				    (uint64_t)classes[ACL_GRAPH_AXIS_SRC] *
					    (ACL_SOURCE_LANES / 2)) {
				return -EINVAL;
			}
			widths[ACL_GRAPH_DST_LOW] = 2;
			widths[ACL_GRAPH_SRC_HIGH] = ACL_SOURCE_LANES / 2;
			widths[ACL_GRAPH_SRC_LOW] = 1;
		}
	} else if (header->format != ACL_GRAPH_PAGED) {
		return -EINVAL;
	}
	if (lengths[ACL_GRAPH_ROOT] != widths[ACL_GRAPH_ROOT]) {
		return -EINVAL;
	}
	for (uint32_t level = 0; level < ACL_GRAPH_LEVELS; ++level) {
		if (lengths[level] == 0 ||
		    lengths[level] % widths[level] != 0) {
			return -EINVAL;
		}
		total += lengths[level];
	}
	return total == slice->elem_len ? 0 : -EINVAL;
}

// A worker starts at the part of the root belonging to its device.
static inline void
acl_graph_prepare(
	struct acl_graph *graph,
	const struct shm_vmap_desc *slice,
	uint32_t device
) {
	const struct acl_graph_header *header = slice->abs_view;
	const uint32_t *page = header->words;
	for (uint32_t level = 0; level < ACL_GRAPH_LEVELS; ++level) {
		graph->level[level] = page;
		page += header->lengths[level];
	}
	graph->net6_source = header->net6_source_words == 0 ? NULL : page;
	graph->source_words = header->lengths[ACL_GRAPH_SRC_HIGH];
	graph->source_rank_bits = header->source_rank_bits;
	graph->source_ports = header->classes[ACL_GRAPH_AXIS_SRC_PORT];
	graph->level[ACL_GRAPH_ROOT] +=
		device * header->classes[ACL_GRAPH_AXIS_PROTOCOL] *
		graph->source_ports;
}
