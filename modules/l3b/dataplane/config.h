#pragma once

#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"

#include "lib/controlplane/config/cp_module.h"

/*
 * Destination classification joins network and transport restrictions
 * within one address family, then selects the first matching rule.
 *
 * The transport attribute is the sixteen bit protocol domain the rules
 * address: the protocol number in the high byte, the transport specific
 * byte (TCP flags, ICMP and ICMPv6 type) in the low one. The classifier
 * holds the class line over the whole domain, and the dataplane leaf
 * composes the key out of the packet.
 */
struct l3b_destination_classifier_ip4 {
	struct classify_attr_net4 dst_attr;
	struct classify_attr_port proto_attr;
	struct value_table root_joint;
	struct vline rule_map;
};

// Destination classifier of the IPv6 family, in the same shape as the
// IPv4 one.
struct l3b_destination_classifier_ip6 {
	struct classify_attr_net6 dst_attr;
	struct classify_attr_port proto_attr;
	struct value_table root_joint;
	struct vline rule_map;
};

// Exact bindings for the same VIP form a chain in authored order.
struct l3b_binding {
	uint32_t next;
	uint32_t group;
	uint16_t port;
	uint8_t port_present;
	uint8_t protocol;
};

struct l3b_echo_group {
	uint64_t replied;
	uint64_t binding_epoch;
	uint8_t family;
	uint8_t address[16];
};

struct set_mss_config {
	struct cp_module cp_module;
	uint64_t malformed_mss;
	uint64_t mss_buffer;
	uint16_t limit;
};

// The classifiers have no compiled targets until a rule is installed.
struct module_config {
	struct cp_module cp_module;

	uint32_t destination_filter_rule_count;
	// Each destination rule resolves through its module object link.
	uint64_t *rule_object_links;
	// Each rule counts link packets only if the service publishes that
	// counter.
	uint64_t *rule_link_counter_ids;
	struct l3b_binding *bindings;
	struct l3b_echo_group *echo_groups;
	uint32_t echo_group_count;
	uint64_t counter_no_match;
	uint64_t counter_acquisition;
	uint64_t counter_policy_denied;
	uint64_t counter_preparation;
	uint64_t counter_echo_inactive;
	uint64_t counter_echo_vip;
	uint64_t counter_echo_client;
	uint64_t counter_forwarding_errors;
	uint64_t counter_echo_replied;
	uint64_t malformed_ip;
	uint64_t malformed_icmp;
	uint64_t malformed_transport;
	uint64_t ipv4_checksum;
	uint64_t fragment;
	uint64_t unsupported_protocol;
	uint64_t unsupported_ah;
	uint64_t unsupported_esp;
	uint64_t no_next_header;
	uint64_t malformed_option;
	uint64_t malformed_route;
	uint64_t remaining_route;
	uint64_t extension_length;
	uint64_t extension_limit;
	uint64_t misplaced_hbh;
	uint64_t repeated_hbh;
	uint64_t malformed_tlv;
	uint64_t option_action_01;
	uint64_t option_action_10;
	uint64_t option_action_11;
	uint64_t segments_left;
	uint64_t icmp_envelope_checksum;
	uint64_t icmp4_checksum;
	uint64_t icmp6_checksum;
	uint64_t unsupported_icmp;

	struct l3b_destination_classifier_ip6 classifier_ip6;
	struct l3b_destination_classifier_ip4 classifier_ip4;

	// The accepted identity travels with the immutable configuration.
	uint8_t incarnation[32];
	uint8_t mutation_token[32];
	uint8_t metadata[257];
	uint8_t admission_required;
	uint8_t *accepted_export;
	uint64_t export_size;
};
