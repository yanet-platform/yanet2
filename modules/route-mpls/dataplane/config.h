#pragma once

#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/controlplane/config/cp_module.h"

#define ROUTE_MPLS_NEXTHOP_TYPE_NONE 0
#define ROUTE_MPLS_NEXTHOP_TYPE_V4 1
#define ROUTE_MPLS_NEXTHOP_TYPE_V6 2

struct route_mpls_nexthop_ip4_tunnel {
	uint8_t src[4];
	uint8_t dst[4];
};

struct route_mpls_nexthop_ip6_tunnel {
	uint8_t src[16];
	uint8_t dst[16];
};

struct route_mpls_nexthop {
	uint16_t type;
	uint16_t pad;
	uint32_t mpls_label;
	union {
		struct route_mpls_nexthop_ip4_tunnel ip4_tunnel;
		struct route_mpls_nexthop_ip6_tunnel ip6_tunnel;
	};
	uint64_t counter_id;
};

struct route_mpls_target {
	struct route_mpls_nexthop *nexthops;
	uint64_t nexthop_count;
	uint64_t nexthop_map_size;
	uint64_t nexthop_map[];
};

// Destination classifier of the IPv4 family: the destination network
// classes and the first rule by rule order covering each class.
struct route_mpls_classifier_ip4 {
	struct classify_attr_net4 dst_attr;
	struct vline rule_map;
};

// Destination classifier of the IPv6 family, in the same shape as the
// IPv4 one.
struct route_mpls_classifier_ip6 {
	struct classify_attr_net6 dst_attr;
	struct vline rule_map;
};

/*
 * Route-mpls module configuration: one target per rule and a destination
 * classifier per family.
 *
 * The handler classifies a packet's destination into the first rule
 * covering it, and the packet hash picks a nexthop from that rule's
 * target through its weighted selection map.
 */
struct route_mpls_module_config {
	struct cp_module cp_module;

	struct route_mpls_target **targets;
	uint64_t target_count;

	// Index of the per-nexthop "routes" counter registry within
	// cp_module.runtime_counter_registries. Each per-nexthop counter_id
	// is resolved against this registry's per-worker storage.
	uint64_t routes_registry_idx;

	// Either family's classifier resolves a packet to a rule index into
	// the targets.
	struct route_mpls_classifier_ip4 classifier_ip4;
	struct route_mpls_classifier_ip6 classifier_ip6;
};
