#pragma once

#include "common/value.h"

#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/line.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"

#include "lib/controlplane/config/cp_module.h"

#define FORWARD_MODE_NONE 0
#define FORWARD_MODE_IN 1
#define FORWARD_MODE_OUT 2

// One fixed batch of the input front processed by the handler; the
// lookups of the dataplane keep their scratch for one batch.
#define FORWARD_HANDLE_MAX_BATCH 64

// VLAN identifiers are 12 bits wide.
#define FORWARD_VLAN_COUNT 4096

// Limit the two decision tables to 2 KiB per execution context.
// Higher core classes use the full network lookup.
#define FORWARD_PREPARED_CLASSES 128

struct forward_decision {
	uint32_t rule;
	uint8_t final;
};

struct forward_target {
	uint64_t device_id;
	uint64_t counter_id;
	uint8_t mode;
};

/*
 * The core classes of one execution context by VLAN id, resolved by the
 * execution-context commit.
 *
 * The device class never varies inside a context, so the VLAN line and
 * the device joint of the core classifier fold into one line there, and
 * the core class of a packet is a single load.
 */
struct forward_prepared {
	uint32_t core_by_vlan[FORWARD_VLAN_COUNT];
	struct forward_decision ipv4[FORWARD_PREPARED_CLASSES];
	struct forward_decision ipv6[FORWARD_PREPARED_CLASSES];
};

/*
 * Shared core classifier: the device and vlan attributes joined once
 * over the union of the family projections; the family filters and the
 * l2 filter reference its classes.
 *
 * The attributes and the joint are embedded by value and released by
 * the config destroy through the typed attribute frees.
 */
struct fwd_classifier_core {
	struct classify_attr_device dev_attr;
	struct classify_attr_line vlan_attr;
	struct value_table joint; // device classes joined with vlan classes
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

/*
 * Final filters: the l2 decoder over the core classes, and the family
 * root joints joining the core classes with the network pair classes.
 *
 * A root joint is decoded in place: its entries hold the rules of their
 * classes, so a family needs no decoder line of its own.
 */
struct fwd_filter_vlan {
	struct vline rule_map;
};

struct fwd_filter_ip4 {
	struct value_table root_joint;
};

struct fwd_filter_ip6 {
	struct value_table root_joint;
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
