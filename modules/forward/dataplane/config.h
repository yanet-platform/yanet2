#pragma once

#include "common/value.h"

#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/rule_table.h"

#include "lib/controlplane/config/cp_module.h"

#define FORWARD_MODE_NONE 0
#define FORWARD_MODE_IN 1
#define FORWARD_MODE_OUT 2

// One fixed batch of the input front processed by the handler; the
// lookups of the dataplane keep their scratch for one batch.
#define FORWARD_HANDLE_MAX_BATCH 64

// VLAN identifiers are 12 bits wide.
#define FORWARD_VLAN_COUNT 4096

struct forward_target {
	uint64_t device_id;
	uint64_t counter_id;
	uint8_t mode;
};

/*
 * The core class of every VLAN id for the device class of one execution
 * context, the roots of the network trees and the rows of the joints,
 * filled by the execution-context commit.
 *
 * The device class never varies inside a context, so the commit selects
 * the row of the core joint that holds it, and the core class of a packet
 * is a single load from that row.
 */
struct forward_prepared {
	struct forward_destination *destinations;
	struct memory_context *arena;
	const uint32_t *core_by_vlan;
	struct classify_net4_root src4;
	struct classify_net4_root dst4;
	struct classify_net6_roots src6;
	struct classify_net6_roots dst6;
	struct value_rows nets4_joint;
	struct value_rows nets6_joint;
	struct rule_rows root4_joint;
	struct rule_rows root6_joint;
};

/*
 * Shared core classifier: the device attribute joined once with the VLAN
 * ids over the union of the family projections; the family filters and
 * the l2 filter reference its classes.
 *
 * The joint keeps a row of FORWARD_VLAN_COUNT core classes for every device
 * class, a column per VLAN id, so a context reads its row with no lookup
 * of the VLAN classes. The attribute and the joint are embedded by value
 * and released by the config destroy through the typed attribute frees.
 */
struct fwd_classifier_core {
	struct classify_attr_device dev_attr;
	struct value_table joint; // device classes joined with vlan ids
};

struct fwd_classifier_net4 {
	struct classify_attr_net4 src_attr;
	struct classify_attr_net4 dst_attr;
	struct value_table joint;
};

struct fwd_classifier_net6 {
	struct classify_attr_net6 src_attr;
	struct classify_attr_net6 dst_attr;
	struct value_table joint;
};

// Non-IP packets resolve directly from the device and VLAN class.
struct fwd_filter_vlan {
	struct vline rule_map;
};

// Each family can settle the packet immediately or select a network
// row that already accounts for earlier L2 matches.
struct fwd_filter_ip4 {
	struct rule_table root_joint;
};

struct fwd_filter_ip6 {
	struct rule_table root_joint;
};

/*
 * Ownership of a forward configuration.
 *
 * The classifiers are built once per config update and embedded by value,
 * the filters hold only their own line and joints; nothing is borrowed
 * across the structs, so the value tables and lines keep their internal
 * offset discipline with no wrapper. The destroy frees the filters first,
 * then the classifiers; every free is safe on a zeroed struct, so a
 * partially built config of a failed update walks the same total destroy.
 */
struct forward_module_config {
	struct cp_module cp_module;

	struct fwd_classifier_core classifier_core;
	struct fwd_classifier_net4 classifier_net4;
	struct fwd_classifier_net6 classifier_net6;

	struct fwd_filter_vlan filter_vlan;
	struct fwd_filter_ip4 filter_ip4;
	struct fwd_filter_ip6 filter_ip6;

	uint64_t target_count;
	struct forward_target *targets;
};
