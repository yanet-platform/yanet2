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
		if (!acl_graph_valid_classes(idx, classes[idx])) {
			return -EINVAL;
		}
	}
	const uint32_t *lengths = header->lengths;
	const uint64_t widths[ACL_GRAPH_LEVELS] = {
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
	graph->source_ports = header->classes[ACL_GRAPH_AXIS_SRC_PORT];
	graph->level[ACL_GRAPH_ROOT] +=
		device * header->classes[ACL_GRAPH_AXIS_PROTOCOL] *
		graph->source_ports;
}

// Check the extents and the row boundaries before binding any pointers.
static inline int
acl_lanes_check(const struct acl_graph_config *config) {
	const struct acl_lanes_layout *layout = &config->lanes;
	int rc = dp_vmap_check(&config->words, sizeof(uint32_t));
	if (rc != 0) {
		return rc;
	}
	uint64_t services = (uint64_t)layout->devices * layout->service_width;
	uint64_t destinations =
		(uint64_t)layout->destination_rows * layout->destination_width;
	uint64_t codes = (uint64_t)layout->sources * layout->code_words;
	if (services == 0 || services > UINT32_MAX || destinations == 0 ||
	    destinations > UINT32_MAX || codes == 0 || codes > UINT32_MAX ||
	    (layout->code_words != ACL_LANE_COUNT / 2 &&
	     layout->code_words != ACL_LANE_COUNT) ||
	    layout->answers == 0 || layout->answers % ACL_LANE_COUNT != 0) {
		return -EINVAL;
	}
	uint64_t total = services + destinations + codes + layout->answers;
	return total == config->words.elem_len ? 0 : -EINVAL;
}

static inline void
acl_lanes_prepare(
	struct acl_lanes *lanes,
	const struct acl_graph_config *config,
	uint32_t device
) {
	const struct acl_lanes_layout *layout = &config->lanes;
	const uint32_t *words = config->words.abs_view;
	lanes->services = words + device * layout->service_width;
	lanes->destinations = words + layout->devices * layout->service_width;
	lanes->codes = lanes->destinations +
		       layout->destination_rows * layout->destination_width;
	lanes->answers = lanes->codes + layout->sources * layout->code_words;
	lanes->code_words = layout->code_words;
}
