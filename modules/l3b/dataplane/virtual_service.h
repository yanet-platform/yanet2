#pragma once

#include <stdint.h>

#include "common/network.h"
#include "common/value.h"

#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"

#include "lib/controlplane/config/cp_object.h"

struct l3b_session_table_object;

// Shared-memory object type under which virtual services are registered.
#define L3B_VIRTUAL_SERVICE_OBJECT_TYPE "l3b_virtual_service"

// Portless services share a pin within one transport and address pair.
#define L3B_FLAG_PURE_L3 (1u << 1)
#define L3B_FLAG_UDP_OPS (1u << 2)
#define L3B_FLAG_GRE (1u << 3)

// DSCP marking modes for the outer tunnel header, after the
// first-generation encoding: never (inherit the inner DSCP), only_default
// (mark when the inherited DSCP is zero) and always (mark unconditionally).
#define L3B_DSCP_MARK_NEVER (0u)
#define L3B_DSCP_MARK (1u)
#define L3B_DSCP_MARK_ALWAYS (2u)

/*
 * Session lifetime policy in milliseconds, with the defaults already
 * resolved. After the first generation's balancer each record's deadline
 * follows the packet that touched it last: TCP by its flags, UDP its own
 * value, everything else the catch-all.
 */
struct l3b_session_timeouts {
	uint32_t tcp;
	uint32_t tcp_syn;
	uint32_t tcp_syn_ack;
	uint32_t tcp_fin;
	uint32_t udp;
	uint32_t other;
};

// Select by the worker's WRR cursor for this VS instead of the packet hash.
#define L3B_SCHEDULER_COUNTER (1u << 0)

enum real_state {
	real_state_disabled = 0,
	real_state_enabled = 1,
};

// The VS supplies the same source policy to all reals of one family.
struct real_server {
	// Outer tunnel address family (ip_family_ip4 or ip_family_ip6).
	enum ip_family type;
	struct net_addr source_addr;
	// Real server destination address used as the outer destination.
	struct net_addr destination_addr;
	// Whether the server is eligible to receive traffic.
	enum real_state state;
	uint16_t port;
	uint8_t port_present;
	uint8_t source_offset;
	uint8_t incarnation[32];
	// Across the array these positions index reals in incarnation order.
	uint32_t by_incarnation;
	// Earliest required observation or stream expiry, CLOCK_BOOTTIME ms.
	uint64_t eligible_until_ms;
};

/*
 * Round-robin index ring used by the scheduler to pick a real server.
 *
 * The relative array holds real-server indexes in its first count entries.
 * A serialized writer checks the replacement, stores an odd sequence, then
 * release-stores entries, count and the next even sequence. The reader
 * acquire-loads sequence, count, the selected entry and sequence again,
 * accepting only equal even versions, including when count is zero.
 * Payload acquire loads keep a mixed ring from passing the version check.
 * Writers refuse sequence reuse; exhaustion or a writer dying with an odd
 * sequence requires replacement of the service object.
 */
struct real_ring {
	uint32_t *server_indexes;
	// Number of indexes currently populated; the dataplane selects among
	// the first count entries.
	uint32_t count;
	// Maximum number of indexes the array can hold; set at configuration
	// time.
	uint32_t capacity;
	// Seqlock version: even while the ring is stable, odd while the
	// control plane is replacing it.
	uint32_t sequence;
};

/*
 * Source admission joins client networks and destination service ports
 * within one address family.
 *
 * Embedded classifiers share the service lifetime and support zero-safe
 * release. With no source rules they remain zeroed and reject ordinary
 * transport admission; matched Echo requests bypass that admission.
 */
struct l3b_source_classifier_ip4 {
	struct classify_attr_net4 src_attr;
	struct classify_attr_port port_attr;
	struct value_table root_joint;
	struct vline rule_map;
};

// Source classifier of the IPv6 family, in the same shape as the IPv4
// one.
struct l3b_source_classifier_ip6 {
	struct classify_attr_net6 src_attr;
	struct classify_attr_port port_attr;
	struct value_table root_joint;
	struct vline rule_map;
};

/*
 * A virtual service exposed to clients.
 *
 * Transport traffic requires source admission, then uses a live pin or
 * scheduling. Disabled pins permit reselection for UDP and TCP setup traffic.
 * Classifiers remain zeroed without source rules and must not be queried in
 * that state: their relative pointers have no compiled targets yet.
 */
struct virtual_service {
	// Backends available for this service.
	uint32_t real_server_count;
	struct real_server *real_servers;

	// Scheduler index ring over the real_servers array.
	struct real_ring real_ring;

	// Masks applied to the scheduling value to derive a ring slot.
	uint32_t scheduler_hash_mask;
	uint32_t scheduler_index_mask;
	// Scheduling mode bits; see L3B_SCHEDULER_COUNTER.
	uint32_t scheduler_flags;
	// Session lookup and persistence flags.
	uint32_t flags;
	// Session lifetime policy; zero fields fall back to the defaults.
	struct l3b_session_timeouts session_timeouts;
	// Outer-header DSCP marking, (dscp << 2) | mode with the modes above;
	// zero inherits the inner DSCP unchanged.
	uint32_t dscp_flags;

	// Forwarding outcomes follow the incoming pair in registration order.
	uint64_t counter_incoming;
	// First id of each real's contiguous counter group, a relative
	// pointer into object shared memory (NULL without real servers).
	uint64_t *real_counter_ids;

	struct l3b_source_classifier_ip6 classifier_ip6;
	struct l3b_source_classifier_ip4 classifier_ip4;
	uint32_t source_filter_rule_count;

	// Hash index of client flows pinned to real servers; supplied at
	// creation and owned outside the service object.
	struct l3b_session_table_object *session_table;
};

/*
 * A named virtual service published as a standalone shared-memory object.
 *
 * The cp_object header carries the (type, name) identity, the reference
 * accounting across configuration generations and the object's own memory
 * context backing every allocation below; module configurations reference
 * the service by name through cp_module_link_object and resolve it to the
 * embedded struct at execution-context build time.
 */
struct l3b_sample {
	// High bits identify the attempt. Low bits encode its state.
	uint64_t ticket;
	uint64_t generation;
	uint64_t started_ms;
	uint64_t completed_ms;
	uint64_t *counts;
	struct l3s_key *seen;
	uint32_t *positions;
	uint64_t capacity;
	uint32_t valid;
	uint32_t has_back;
};

struct l3b_virtual_service_object {
	struct cp_object cp_object;
	struct virtual_service virtual_service;
	// The version and its canonical export share the generation lifetime.
	uint8_t incarnation[32];
	uint8_t mutation_token[32];
	uint64_t export_size;
	uint8_t *accepted_export;
	struct l3b_sample *samples;
	uint16_t sample_count;
	struct l3b_virtual_service_object *policy_root;
	struct l3b_virtual_service_object *current_policy;
	struct acl_module_config *policy_config;
	uint64_t *policy_counts;
	uint32_t policy_readers;
	uint8_t policy_token[32];
	uint8_t revision_id[32];
	uint8_t policy_digest[32];
	struct l3b_virtual_service_object *previous_version;
	struct l3b_virtual_service_object *next_version;
};

// The roots of a virtual service's source trees a worker's lookups walk
// from and the rows of the root joints they read, resolved once per
// generation into the object's per-context buffer.
struct l3b_virtual_service_prepared {
	struct classify_net4_root src4;
	struct classify_net6_roots src6;
	struct value_rows_pair root_joints;
};

// Every worker's context of every linked service holds one, so it keeps to
// a 64-byte block.
_Static_assert(
	sizeof(struct l3b_virtual_service_prepared) <= 64,
	"the virtual service prepared buffer must fit a 64-byte block"
);
