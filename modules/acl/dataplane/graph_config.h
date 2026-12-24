#pragma once

// A family occupies one virtual slice. Its header gives the number of
// classes per input field and the number of words in each graph level.

#include <errno.h>
#include <stdint.h>

#include "lib/dataplane/config/vmap.h"

#include "config.h"

enum acl_graph_axis {
	ACL_GRAPH_DEVICE,
	ACL_GRAPH_PROTOCOL,
	ACL_GRAPH_SOURCE_PORT,
	ACL_GRAPH_DESTINATION_PORT,
	ACL_GRAPH_DESTINATION,
	ACL_GRAPH_SOURCE,
	ACL_GRAPH_AXES,
};

struct acl_graph_header {
	uint32_t classes[ACL_GRAPH_AXES];
	uint32_t lengths[ACL_GRAPH_LEVELS];
	uint32_t words[];
};

// Check the slice and the dimensions needed to split it into whole pages.
//
// The control plane supplies valid class numbers, page offsets and rule
// indices, just as it does for the lookup tables.
static inline int
acl_graph_check(const struct shm_vmap_desc *slice) {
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
		if (classes[idx] == 0 ||
		    (idx < ACL_GRAPH_DESTINATION && classes[idx] > 65536)) {
			return -EINVAL;
		}
	}
	const uint32_t *lengths = header->lengths;
	const uint64_t widths[ACL_GRAPH_LEVELS] = {
		[ACL_GRAPH_ROOT] = (uint64_t)classes[ACL_GRAPH_DEVICE] *
				   classes[ACL_GRAPH_PROTOCOL] *
				   classes[ACL_GRAPH_SOURCE_PORT],
		[ACL_GRAPH_DST_PORT] = classes[ACL_GRAPH_DESTINATION_PORT],
		[ACL_GRAPH_DST_HIGH] =
			((uint64_t)classes[ACL_GRAPH_DESTINATION] + 255) / 256,
		[ACL_GRAPH_DST_LOW] = 256,
		[ACL_GRAPH_SRC_HIGH] =
			((uint64_t)classes[ACL_GRAPH_SOURCE] + 255) / 256,
		[ACL_GRAPH_SRC_LOW] = 256,
	};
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
	graph->source_ports = header->classes[ACL_GRAPH_SOURCE_PORT];
	graph->level[ACL_GRAPH_ROOT] += device *
					header->classes[ACL_GRAPH_PROTOCOL] *
					graph->source_ports;
}
