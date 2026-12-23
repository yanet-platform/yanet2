#pragma once

#include <errno.h>

#include "lib/dataplane/config/vmap.h"

#include "filter_lookup.h"

// Both families use the same representation, even for an empty policy.
static inline bool
acl_config_is_lpm(const struct acl_module_config *config) {
	return config->lpm4.tree.pages.elem_len != 0;
}

// Check the mounted slice and the dimensions used to form the key.
//
// As with the address trees, the compiler owns the links and leaf values.
// Publication checks the extents without walking the page contents.
static inline int
acl_lpm_check(
	const struct acl_lpm *lpm,
	const struct classify_attr_device *device,
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports
) {
	const struct shm_vmap_desc *pages = &lpm->tree.pages;
	uint32_t bits = lpm->layout.key_size * 8;
	if (pages->elem_len == 0 || bits == 0 || bits > 64 ||
	    device->line.size == 0 ||
	    protocol->line.size != ACL_LPM_PROTOCOL_POINTS ||
	    ports->src_attr.line.size != UINT16_MAX + 1 ||
	    ports->dst_attr.line.size != UINT16_MAX + 1) {
		return -EINVAL;
	}
	for (uint32_t idx = 0; idx < ACL_LPM_FIELDS; ++idx) {
		if (lpm->layout.shifts[idx] >= bits) {
			return -EINVAL;
		}
	}
	return dp_vmap_check(pages, sizeof(struct lpm_page));
}

// The device class holds for every packet of the execution context.
static inline void
acl_lpm_prepare(
	struct acl_lpm_lookup *lookup,
	const struct acl_lpm *lpm,
	uint32_t device
) {
	*lookup = (struct acl_lpm_lookup){
		.pages = lpm->tree.pages.abs_view,
		.device = (uint64_t)device
			  << lpm->layout.shifts[ACL_LPM_DEVICE],
		.layout = lpm->layout,
	};
}

// TCP flags and ICMP types share one axis because a packet carries at most
// one of them. The range identifies the protocol.
//
// A later fragment carries a protocol number but no transport header.
static inline uint32_t
acl_lpm_protocol(const struct packet *packet, uint8_t path) {
	if (path == ACL_PATH_TCP) {
		return ACL_LPM_TCP_BASE + acl_packet_tcp_flags(packet);
	}
	if (path == ACL_PATH_ICMP) {
		return ACL_LPM_ICMP_BASE + acl_packet_icmp_type(packet);
	}
	uint32_t protocol = packet_transport_protocol(packet);
	return packet->fragment_offset ? ACL_LPM_FRAGMENT_BASE + protocol
				       : protocol;
}

static inline void
acl_classify_lpm(
	const struct acl_lpm_lookup *lpm,
	const struct classify_attr_line *protocol,
	const struct acl_classifier_ports *ports,
	struct acl_family_batch *batch,
	uint32_t *rules
) {
	const uint8_t *shifts = lpm->layout.shifts;
	uint64_t keys[ACL_HANDLE_MAX_BATCH];
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		const struct packet *packet = batch->packets[idx];
		uint8_t path = batch->path[idx];
		uint32_t src_port = 0;
		uint32_t dst_port = 0;
		if (path == ACL_PATH_TCP || path == ACL_PATH_UDP) {
			acl_lookup_port_pair(
				ports, packet, &src_port, &dst_port
			);
		}
		uint32_t selector = vline_get(
			(struct vline *)&protocol->line,
			acl_lpm_protocol(packet, path)
		);
		keys[idx] =
			lpm->device |
			((uint64_t)selector << shifts[ACL_LPM_PROTOCOL]) |
			((uint64_t)src_port << shifts[ACL_LPM_SOURCE_PORT]) |
			((uint64_t)dst_port
			 << shifts[ACL_LPM_DESTINATION_PORT]) |
			((uint64_t)batch->left[idx] << shifts[ACL_LPM_SOURCE]) |
			((uint64_t)batch->right[idx]
			 << shifts[ACL_LPM_DESTINATION]);
	}
	lpm_lookup_batch(
		lpm->pages,
		lpm->layout.key_size,
		keys,
		batch->core,
		batch->count
	);
	for (uint32_t idx = 0; idx < batch->count; ++idx) {
		uint32_t rule = batch->core[idx];
		rules[batch->at[idx]] = rule == LPM_VALUE_INVALID
						? CLASSIFY_RULE_INVALID
						: rule;
	}
}
