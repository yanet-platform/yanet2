#pragma once

#include "common/value.h"

#include "lib/classify/rule_table.h"

#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/ipfrag.h"
#include "lib/classify/classifiers/line.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"

#include "lib/controlplane/config/cp_module.h"
#include "objects/fwstate/api/fwstate_map_object.h"

struct counter_value_handle;

#define ACTION_ALLOW 0
#define ACTION_DENY 1
#define ACTION_COUNT 2
#define ACTION_CHECK_STATE 3
#define ACTION_CREATE_STATE 4
#define ACTION_LOG 5

#define ACL_MAX_ACTIONS 8

// Sentinel for "no object link at this slot". object_link_get_address
// returns NULL for any index >= object_link_count, so a config with no
// map link at this slot resolves to a NULL fwtable.
#define ACL_OBJECT_LINK_NONE UINT64_MAX

struct acl_target {
	// FIXME: use dynamic allocation
	uint64_t actions[ACL_MAX_ACTIONS];
	uint64_t action_count;
	uint64_t counter_id;
};

/*
 * The rows of the joints and the rule tables one family's packets read,
 * at the addresses their slices are mounted at.
 */
struct acl_family_rows {
	struct value_rows nets_joint;
	struct value_rows proto_joint;
	struct value_rows plain_proto_joint;
	struct value_rows root_joint;
	struct value_rows ports_joint;
	struct value_rows flags_joint;
	struct rule_rows tcp_root_joint;
	// No base for a ruleset without vacuous port rules, whose table is
	// left zeroed.
	struct rule_rows tcp_vac_joint;
	struct rule_rows udp_root_joint;
	struct rule_rows icmp_root_joint;
};

// The protocol line has one byte range for each packet path.
enum {
	ACL_GRAPH_PROTOCOL_RANGE = UINT8_MAX + 1,
	ACL_GRAPH_FRAGMENT_BASE = ACL_GRAPH_PROTOCOL_RANGE,
	ACL_GRAPH_TCP_BASE = ACL_GRAPH_FRAGMENT_BASE + ACL_GRAPH_PROTOCOL_RANGE,
	ACL_GRAPH_ICMP_BASE = ACL_GRAPH_TCP_BASE + ACL_GRAPH_PROTOCOL_RANGE,
	ACL_GRAPH_PROTOCOL_POINTS =
		ACL_GRAPH_ICMP_BASE + ACL_GRAPH_PROTOCOL_RANGE,
};

// Device, protocol and port classes index a row directly. Address
// classes use all 32 bits and select a page by all but the low byte.
enum {
	ACL_GRAPH_MAX_DIRECT_CLASSES = UINT16_MAX + 1,
	ACL_GRAPH_PAGE_SIZE = UINT8_MAX + 1,
	ACL_LANE_COUNT = 16,
	ACL_RUN_BLOCK_SIZE = 32,
};

enum acl_graph_axis {
	ACL_GRAPH_AXIS_DEVICE,
	ACL_GRAPH_AXIS_PROTOCOL,
	ACL_GRAPH_AXIS_SRC_PORT,
	ACL_GRAPH_AXIS_DST_PORT,
	ACL_GRAPH_AXIS_DST,
	ACL_GRAPH_AXIS_SRC,
	ACL_GRAPH_AXES,
};

// Levels follow lookup order. Every nonterminal word is an offset
// into the next level. Each address selects a page and then a slot.
enum acl_graph_level {
	ACL_GRAPH_ROOT,
	ACL_GRAPH_DST_PORT,
	ACL_GRAPH_DST_HIGH,
	ACL_GRAPH_DST_LOW,
	ACL_GRAPH_SRC_HIGH,
	ACL_GRAPH_SRC_LOW,
	ACL_GRAPH_LEVELS,
};

// Each family stores the class counts and level lengths before the
// graph. Lengths and offsets count 32-bit words.
struct acl_graph_header {
	uint32_t classes[ACL_GRAPH_AXES];
	uint32_t lengths[ACL_GRAPH_LEVELS];
	uint32_t words[];
};

// The root starts at the device of this execution context.
struct acl_graph {
	const uint32_t *level[ACL_GRAPH_LEVELS];
	uint32_t source_ports;
};

// The service pointer starts at the selected device's row.
struct acl_lanes {
	const uint32_t *services;
	const uint32_t *destinations;
	const uint32_t *codes;
	const uint32_t *answers;
	uint32_t code_words;
	bool shared_destinations;
	bool shared_answers;
};

/*
 * Per-worker values for the packet hot path, derived once per module
 * execution context by the module's execution-context commit handler.
 *
 * The module counter addresses, the per-rule counter handle array, the
 * linked state tables and the stashes of their map objects; a family with
 * no object link has a NULL table and stash, so CHECK_STATE finds no state
 * and no sync record is written for it.
 *
 * Beside them the classes that hold for every packet of the context: the
 * device attribute reads the module device id of the context, so its class
 * is one for the whole context, and whatever resolves from that class
 * alone resolves with it.
 */
struct acl_prepared {
	uint64_t *allow_cnt;
	uint64_t *deny_cnt;
	uint64_t *check_pass_cnt;
	uint64_t *check_miss_cnt;
	uint64_t *create_cnt;
	uint64_t *sync_cnt;
	uint64_t *sync_overflow_cnt;
	uint64_t *invalid_cnt;
	uint64_t *non_term_cnt;
	uint64_t *no_match_cnt;
	struct counter_value_handle **rules_handles;
	struct fwstate_map_link fw4;
	struct fwstate_map_link fw6;

	// The rule of the rules without networks, the same for every packet
	// of the context; invalid when none of them matches its device.
	uint32_t l2_rule;
	// The row of each family's middle joint for the device class of the
	// context: the network pair classes resolve through it into the
	// middle classes.
	const uint32_t *mid4_row;
	const uint32_t *mid6_row;
	// The fragment classes of each family, of a packet that is no later
	// fragment first.
	uint32_t frag4_classes[2];
	uint32_t frag6_classes[2];
	// The roots of each family core's network trees.
	struct classify_net4_root src4;
	struct classify_net4_root dst4;
	struct classify_net6_roots src6;
	struct classify_net6_roots dst6;
	// The rows of each family's joints.
	struct acl_family_rows rows4;
	struct acl_family_rows rows6;
	struct acl_graph graph4;
	struct acl_graph graph6;
	struct acl_lanes lanes4;
	struct acl_lanes lanes6;
};

/*
 * Leaf classifier: the fragment condition alone, no joint. The dataplane
 * reads its two classes once per execution context, in the commit.
 */
struct acl_classifier_frag {
	struct classify_attr_ipfrag frag_attr;
};

/*
 * Leaf classifier of the plain path: the protocol intervals of the
 * plain projection, kept in the authored 16 bit encoding with the IP
 * protocol number in the high byte - the packets without a transport
 * specific byte resolve at the zero subtype, so the line spans the
 * whole encoded domain.
 */
struct acl_classifier_plain {
	struct classify_attr_line ipproto_attr;
};

/*
 * L2 classifier of the rules without networks: the device attribute
 * alone, so a network-less rule matches every packet of its devices
 * regardless of the protocol family.
 */
struct acl_classifier_l2 {
	struct classify_attr_device dev_attr;
};

// TCP and UDP share both port lines. RFC joins their classes here.
// The graph consumes the two classes separately and leaves the joint empty.
struct acl_classifier_ports {
	struct classify_attr_port src_attr;
	struct classify_attr_port dst_attr;
	struct value_table joint;
};

// Leaf classifiers of the transport specific paths: the TCP flags byte
// and the ICMP message type, plain lines over the byte domains - the
// path selection guarantees the header is present, so the lines carry
// no absent mark.
struct acl_classifier_tcp {
	struct classify_attr_line flags_attr;
	struct value_table flags_joint;
};

struct acl_classifier_icmp {
	struct classify_attr_line type_attr;
};

/*
 * Both classifiers use the device and address classes of each family.
 *
 * RFC joins the two address classes, then the device and finally the
 * IP protocol. Its transport paths share the resulting core class.
 *
 * The graph leaves the joints empty. Its protocol line has separate
 * ranges for IP protocols, later fragments, TCP flags and ICMP types.
 */
struct acl_classifier_core4 {
	struct classify_attr_device dev_attr;
	struct classify_attr_net4 net4_src_attr;
	struct classify_attr_net4 net4_dst_attr;
	struct classify_attr_line ipproto_attr;
	struct value_table nets_joint;
	struct value_table mid_joint;
	struct value_table proto_joint;
};

struct acl_classifier_core6 {
	struct classify_attr_device dev_attr;
	struct classify_attr_net6 net6_src_attr;
	struct classify_attr_net6 net6_dst_attr;
	struct classify_attr_line ipproto_attr;
	struct value_table nets_joint;
	struct value_table mid_joint;
	struct value_table proto_joint;
};

/*
 * Final filters: the l2 filter decodes the device classes, the family
 * root joints are decoded in place and carry the first-match rule
 * indices of the plain projection directly, and protocol-path joints
 * carry original first-match rule indices.
 */
struct acl_filter_l2 {
	struct vline rule_map;
};

struct acl_filter_ip4 {
	// The core classes joined with the plain path protocol classes:
	// the mid classes the root joint takes its left side from.
	struct value_table plain_proto_joint;
	// The mid classes joined with the fragment classes, decoded into
	// the rules of the plain projection.
	struct value_table root_joint;
};

struct acl_filter_ip4_tcp {
	struct rule_table root_joint;
	// The without-ports decoding resolves the rules whose port
	// predicates are vacuous.
	//
	// The core classes join the tcp flags classes alone - carrying
	// original first-match rule indices - combined with the root
	// decoding by rule order at lookup time.
	struct rule_table vac_joint;
};

struct acl_filter_ip4_udp {
	struct rule_table root_joint;
	// The without-ports decoding over the core classes alone.
	struct vline vac_rule_map;
};

struct acl_filter_ip4_icmp {
	struct rule_table root_joint;
};

struct acl_filter_ip6 {
	// The core classes joined with the plain path protocol classes:
	// the mid classes the root joint takes its left side from.
	struct value_table plain_proto_joint;
	// The mid classes joined with the fragment classes, decoded into
	// the rules of the plain projection.
	struct value_table root_joint;
};

struct acl_filter_ip6_tcp {
	struct rule_table root_joint;
	struct rule_table vac_joint;
};

struct acl_filter_ip6_udp {
	struct rule_table root_joint;
	struct vline vac_rule_map;
};

struct acl_filter_ip6_icmp {
	struct rule_table root_joint;
};

// A lane keeps only the source distinctions needed by its answer rows.
//
// The slice holds services, destination rows, source codes and answers,
// in that order. Destinations and answers use shared runs when their
// stored word count is smaller than their logical entry count. Each
// source has one word per lane or two packed codes per word.
struct acl_lanes_layout {
	uint32_t devices;
	uint32_t service_width;
	uint32_t destination_rows;
	uint32_t destination_width;
	uint32_t destination_words;
	uint32_t sources;
	uint32_t code_words;
	uint32_t answers;
	uint32_t answer_words;
};

// Each family owns a slice of graph words in its own memory context.
// A zero lane layout selects the original paged graph.
struct acl_graph_config {
	struct memory_context *memory_context;
	struct shm_vmap_desc words;
	struct acl_lanes_layout lanes;
};

/*
 * Ownership: the classifiers are built once per config update and
 * embedded by value, the filters hold only their own joints and
 * decoders; nothing is borrowed across the structs. The destroy frees
 * the filters first, then the classifiers - the joins go before the
 * class sources they were built from; every free is safe on a zeroed
 * struct, so a partially built config of a failed update walks the
 * same total destroy.
 */
struct acl_module_config {
	struct cp_module cp_module;

	struct acl_classifier_l2 classifier_l2;
	struct acl_classifier_core4 classifier_core4;
	struct acl_classifier_frag classifier_frag4;
	struct acl_classifier_plain classifier_plain4;
	struct acl_classifier_ports classifier_ports4;
	struct acl_classifier_tcp classifier_tcp4;
	struct acl_classifier_icmp classifier_icmp4;
	struct acl_classifier_core6 classifier_core6;
	struct acl_classifier_frag classifier_frag6;
	struct acl_classifier_plain classifier_plain6;
	struct acl_classifier_ports classifier_ports6;
	struct acl_classifier_tcp classifier_tcp6;
	struct acl_classifier_icmp classifier_icmp6;

	struct acl_filter_l2 filter_l2;
	struct acl_filter_ip4 filter_ip4;
	struct acl_filter_ip4_tcp filter_ip4_tcp;
	struct acl_filter_ip4_udp filter_ip4_udp;
	struct acl_filter_ip4_icmp filter_ip4_icmp;
	struct acl_filter_ip6 filter_ip6;
	struct acl_filter_ip6_tcp filter_ip6_tcp;
	struct acl_filter_ip6_udp filter_ip6_udp;
	struct acl_filter_ip6_icmp filter_ip6_icmp;

	uint64_t target_count;
	struct acl_target *targets;
	// The targets array, as an absolute address for the packet hot
	// path.
	//
	// The commit handler copies it from the relative field above once
	// per published generation; the array is the config's own memory,
	// so the derivation is generation-invariant. It is zero until
	// then.
	struct acl_target *abs_targets;

	// Index of the per-rule "rules" counter registry within
	// cp_module.runtime_counter_registries. Each per-rule counter_id is
	// resolved against this registry's per-worker storage.
	uint64_t rules_registry_idx;

	// Object link indices for the v4 and v6 fwtables, declared by the
	// control plane's builder as object links and resolved at
	// ectx build time into per-worker object_ectx entries. The
	// ACL_OBJECT_LINK_NONE sentinel marks an absent link, and CHECK_STATE
	// then finds no state for that family.
	uint64_t v4_object_link_idx;
	uint64_t v6_object_link_idx;
	// Metrics
	uint64_t compilation_time_ns;
	uint64_t filter_rule_count_l2;
	uint64_t filter_rule_count_ip4;
	uint64_t filter_rule_count_ip4_tcp;
	uint64_t filter_rule_count_ip4_udp;
	uint64_t filter_rule_count_ip4_icmp;
	uint64_t filter_rule_count_ip6;
	uint64_t filter_rule_count_ip6_tcp;
	uint64_t filter_rule_count_ip6_udp;
	uint64_t filter_rule_count_ip6_icmp;

	// Module-level counters, registered by the control plane's builder
	uint64_t no_match_counter_id;
	uint64_t action_allow_counter_id;
	uint64_t action_deny_counter_id;
	uint64_t action_check_pass_counter_id;
	uint64_t action_check_miss_counter_id;
	uint64_t action_create_state_counter_id;
	uint64_t action_invalid_counter_id;
	uint64_t action_non_term_counter_id;
	uint64_t sync_sent_counter_id;
	uint64_t sync_overflow_counter_id;

	// Each optional graph replaces the joints of one family.
	struct acl_graph_config graph4;
	struct acl_graph_config graph6;
};

_Static_assert(
	sizeof(struct acl_module_config) == 4072,
	"the configuration changed size: pin the new one, at most 4096 bytes"
);
