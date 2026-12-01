// The structures the native control plane's views are generated from.
//
// The file is compiled with the project's arguments, and its debug
// information keeps every structure the headers define: shmgen reads the
// layouts the views are generated from out of it, as it would out of the
// dataplane. The structures reach DPDK through pointers only, which the
// views keep opaque, so DPDK's own headers take no part in the layouts.

#include "common/lpm.h"
#include "common/value.h"
#include "devices/trafgen/dataplane/config.h"
#include "devices/vlan/dataplane/config.h"
#include "devices/vxlan/dataplane/config.h"
#include "lib/classify/classifiers/device.h"
#include "lib/classify/classifiers/ipfrag.h"
#include "lib/classify/classifiers/line.h"
#include "lib/classify/classifiers/net4.h"
#include "lib/classify/classifiers/net6.h"
#include "lib/classify/classifiers/port.h"
#include "lib/classify/rule_table.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "modules/acl/dataplane/config.h"
#include "modules/decap/dataplane/config.h"
#include "modules/dscp/dataplane/config.h"
#include "modules/forward/dataplane/config.h"
#include "modules/mirror/dataplane/config.h"
#include "modules/nat64/dataplane/config.h"
#include "modules/route-mpls/dataplane/config.h"
#include "modules/route/dataplane/config.h"
#include "modules/unrdup/dataplane/config.h"

// The versions a native attach expects, which become typed Go constants.
//
// Enumerators ride the debug information the views are read from, so the
// constants come from the same compilation as the layouts. The compiler
// sizes each enumeration to hold its value, which gives the constant its
// width. Each constant is named after its enumerator less the
// enumeration's prefix: dp_config_ready_magic becomes DpConfigReadyMagic,
// module_ABI_version becomes ModuleABIVersion.
enum native_layout_u64 {
	native_layout_dp_config_ready_magic = DP_CONFIG_READY_MAGIC,
};

enum native_layout_u32 {
	native_layout_module_ABI_version = YANET_MODULE_ABI_VERSION,
};

// The block allocator's geometry, which the native allocator must share
// with the C build it shares memory with.
enum native_layout_allocator {
	native_layout_memory_block_allocator_exp = MEMORY_BLOCK_ALLOCATOR_EXP,
	native_layout_memory_block_allocator_min_bits =
		MEMORY_BLOCK_ALLOCATOR_MIN_BITS,
	native_layout_memory_block_allocator_max_align =
		MEMORY_BLOCK_ALLOCATOR_MAX_ALIGN,
	native_layout_memory_block_allocator_max_size =
		MEMORY_BLOCK_ALLOCATOR_MAX_SIZE,
};

// The values module configurations hold as their dataplane reads them.
//
// They are the action codes of an ACL target, the index of an absent fwstate
// map link, the marking modes and the mark's place in the traffic-class
// byte of a dscp configuration, the modes of a forward and a mirror target,
// the types of a route-mpls nexthop and the transport bits of an unrdup
// endpoint.
enum native_layout_modules {
	native_layout_acl_action_allow = ACTION_ALLOW,
	native_layout_acl_action_deny = ACTION_DENY,
	native_layout_acl_action_count = ACTION_COUNT,
	native_layout_acl_action_check_state = ACTION_CHECK_STATE,
	native_layout_acl_action_create_state = ACTION_CREATE_STATE,
	native_layout_acl_action_log = ACTION_LOG,
	native_layout_acl_object_link_none = ACL_OBJECT_LINK_NONE,
	native_layout_dscp_mark_never = DSCP_MARK_NEVER,
	native_layout_dscp_mark_default = DSCP_MARK_DEFAULT,
	native_layout_dscp_mark_always = DSCP_MARK_ALWAYS,
	native_layout_dscp_mark_mask = DSCP_MARK_MASK,
	native_layout_dscp_mark_shift = DSCP_MARK_SHIFT,
	native_layout_forward_mode_none = FORWARD_MODE_NONE,
	native_layout_forward_mode_in = FORWARD_MODE_IN,
	native_layout_forward_mode_out = FORWARD_MODE_OUT,
	native_layout_mirror_mode_none = MIRROR_MODE_NONE,
	native_layout_mirror_mode_in = MIRROR_MODE_IN,
	native_layout_mirror_mode_out = MIRROR_MODE_OUT,
	native_layout_route_mpls_nexthop_type_none =
		ROUTE_MPLS_NEXTHOP_TYPE_NONE,
	native_layout_route_mpls_nexthop_type_v4 = ROUTE_MPLS_NEXTHOP_TYPE_V4,
	native_layout_route_mpls_nexthop_type_v6 = ROUTE_MPLS_NEXTHOP_TYPE_V6,
	native_layout_unrdup_proto_tcp_bit = UNRDUP_PROTO_TCP_BIT,
	native_layout_unrdup_proto_udp_bit = UNRDUP_PROTO_UDP_BIT,
};

// The counter id of an entry that counts nothing, as a route table stores it
// for an uncounted nexthop.
enum native_layout_counters {
	native_layout_counter_invalid = COUNTER_INVALID,
};

int
main(void) {
	return 0;
}
