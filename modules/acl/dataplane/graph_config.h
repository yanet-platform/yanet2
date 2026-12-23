#pragma once

// A family occupies one virtual slice. Its header gives the number of
// classes per input field and the number of words in each graph level.

#include <errno.h>
#include <stdint.h>

#include "lib/classify/classify.h"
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

// Every line value indexes its axis directly in the packet path.
static inline bool
acl_graph_line_valid(const struct vline *line, uint32_t classes) {
	const uint32_t *values = ADDR_OF(&line->values);
	if (values == NULL || line->size == 0) {
		return false;
	}
	for (uint32_t idx = 0; idx < line->size; ++idx) {
		if (values[idx] >= classes) {
			return false;
		}
	}
	return true;
}

// Every link leads to the start of a complete page in the next level.
// The last level contains rule indices or the miss sentinel.
static inline int
acl_graph_check_pages(const struct acl_graph_header *header, uint64_t targets) {
	const uint32_t *classes = header->classes;
	const uint32_t *lengths = header->lengths;
	const uint64_t widths[ACL_GRAPH_LEVELS] = {
		[ACL_ROOT] = (uint64_t)classes[ACL_GRAPH_DEVICE] *
			     classes[ACL_GRAPH_PROTOCOL] *
			     classes[ACL_GRAPH_SOURCE_PORT],
		[ACL_DST_PORT] = classes[ACL_GRAPH_DESTINATION_PORT],
		[ACL_DST_HIGH] = (classes[ACL_GRAPH_DESTINATION] + 255) / 256,
		[ACL_DST_LOW] = 256,
		[ACL_SRC_HIGH] = (classes[ACL_GRAPH_SOURCE] + 255) / 256,
		[ACL_SRC_LOW] = 256,
	};
	if (lengths[ACL_ROOT] != widths[ACL_ROOT]) {
		return -EINVAL;
	}
	for (uint32_t level = 0; level < ACL_GRAPH_LEVELS; ++level) {
		if (!lengths[level] || lengths[level] % widths[level]) {
			return -EINVAL;
		}
	}

	const uint32_t *page = header->words;
	for (uint32_t level = ACL_ROOT; level < ACL_SRC_LOW; ++level) {
		for (uint32_t idx = 0; idx < lengths[level]; ++idx) {
			uint32_t offset = page[idx];
			if (offset >= lengths[level + 1] ||
			    offset % widths[level + 1]) {
				return -EINVAL;
			}
		}
		page += lengths[level];
	}
	for (uint32_t idx = 0; idx < lengths[ACL_SRC_LOW]; ++idx) {
		if (page[idx] != CLASSIFY_RULE_INVALID &&
		    page[idx] >= targets) {
			return -EINVAL;
		}
	}
	return 0;
}

// Check all page references once, before preparing any worker context.
static inline int
acl_graph_check(
	const struct shm_vmap_desc *slice,
	const struct classify_attr_device *device,
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports,
	uint64_t targets
) {
	int rc = dp_vmap_check(slice, sizeof(uint32_t));
	if (rc != 0) {
		return rc;
	}
	const struct acl_graph_header *header = slice->abs_view;
	const uint64_t header_words = sizeof(*header) / sizeof(uint32_t);
	if (slice->elem_len < header_words) {
		return -EINVAL;
	}

	const uint32_t *classes = header->classes;
	for (uint32_t idx = 0; idx < ACL_GRAPH_AXES; ++idx) {
		if (classes[idx] == 0 || classes[idx] > 65536) {
			return -EINVAL;
		}
	}
	uint64_t total = header_words;
	for (uint32_t level = 0; level < ACL_GRAPH_LEVELS; ++level) {
		total += header->lengths[level];
	}
	if (total != slice->elem_len ||
	    protocol->line.size != ACL_GRAPH_PROTOCOL_POINTS ||
	    ports->src_attr.line.size != 65536 ||
	    ports->dst_attr.line.size != 65536 ||
	    !acl_graph_line_valid(&device->line, classes[ACL_GRAPH_DEVICE]) ||
	    !acl_graph_line_valid(
		    &protocol->line, classes[ACL_GRAPH_PROTOCOL]
	    ) ||
	    !acl_graph_line_valid(
		    &ports->src_attr.line, classes[ACL_GRAPH_SOURCE_PORT]
	    ) ||
	    !acl_graph_line_valid(
		    &ports->dst_attr.line, classes[ACL_GRAPH_DESTINATION_PORT]
	    )) {
		return -EINVAL;
	}
	return acl_graph_check_pages(header, targets);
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
	graph->level[ACL_ROOT] += device * header->classes[ACL_GRAPH_PROTOCOL] *
				  graph->source_ports;
}
