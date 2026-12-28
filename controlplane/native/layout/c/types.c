// The structures the native control plane's views are generated from.
//
// The file is compiled with the project's arguments, and its debug
// information keeps every structure the headers define: shmgen reads the
// layouts the views are generated from out of it, as it would out of the
// dataplane. The structures reach DPDK through pointers only, which the
// views keep opaque, so DPDK's own headers take no part in the layouts.

#include "lib/fwstate/types.h"
#include "common/cache.h"
#include "common/lpm.h"
#include "common/shm_vmap.h"
#include "common/token_bucket.h"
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
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/fwstate/sync.h"
#include "lib/l3state/l3state.h"
#include "lib/statemap/fwmap.h"
#include "modules/acl/dataplane/config.h"
#include "modules/decap/dataplane/config.h"
#include "modules/dscp/dataplane/config.h"
#include "modules/forward/dataplane/config.h"
#include "modules/fwstate/dataplane/config.h"
#include "modules/l3b/dataplane/config.h"
#include "modules/l3b/dataplane/session_table.h"
#include "modules/l3b/dataplane/virtual_service.h"
#include "modules/mirror/dataplane/config.h"
#include "modules/nat64/dataplane/config.h"
#include "modules/nat64s/dataplane/config.h"
#include "modules/pdump/dataplane/config.h"
#include "modules/pdump/dataplane/record.h"
#include "modules/route-mpls/dataplane/config.h"
#include "modules/route/dataplane/config.h"
#include "modules/unrdup/dataplane/config.h"
#include "objects/fwstate/api/fwstate_map_nat64_object.h"
#include "objects/fwstate/api/fwstate_map_v4_object.h"
#include "objects/fwstate/api/fwstate_map_v6_object.h"
#include "objects/ring/api/ring_object.h"
#include "yanet_build_config.h"

// The values the native control plane builds with, which become typed Go
// constants.
//
// Enumerators ride the debug information the views are read from, so the
// constants come from the same compilation as the layouts. The compiler
// sizes each enumeration to hold its value, which gives the constant its
// width. Each constant is named after its enumerator less the
// enumeration's prefix: dp_config_ready_magic becomes DpConfigReadyMagic,
// module_ABI_version becomes ModuleABIVersion.
enum native_layout_u64 {
	native_layout_dp_config_ready_magic = DP_CONFIG_READY_MAGIC,
	native_layout_cache_line_size = YANET_CACHE_LINE_SIZE,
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
// They are the tunnel families and real states of an l3b service with its
// behavior, marking and scheduling flags, the action codes of an ACL target,
// the index of an absent fwstate
// map link, the marking modes and the mark's place in the traffic-class
// byte of a dscp configuration, the modes of a forward and a mirror target,
// the types of a route-mpls nexthop, the transport bits of an unrdup
// endpoint, the capture modes, rate bound, snapshot length, record magic,
// smallest ring and absent ring link of a pdump configuration, and the
// record frame, eviction chunk and publish batch bounds of a ring.
enum native_layout_modules {
	native_layout_l3b_ip4 = ip_family_ip4,
	native_layout_l3b_ip6 = ip_family_ip6,
	native_layout_l3b_real_disabled = real_state_disabled,
	native_layout_l3b_real_enabled = real_state_enabled,
	native_layout_l3b_flag_fix_mss = L3B_FLAG_FIX_MSS,
	native_layout_l3b_flag_pure_l3 = L3B_FLAG_PURE_L3,
	native_layout_l3b_dscp_mark_never = L3B_DSCP_MARK_NEVER,
	native_layout_l3b_dscp_mark = L3B_DSCP_MARK,
	native_layout_l3b_dscp_mark_always = L3B_DSCP_MARK_ALWAYS,
	native_layout_l3b_scheduler_counter = L3B_SCHEDULER_COUNTER,
	native_layout_acl_action_allow = ACTION_ALLOW,
	native_layout_acl_action_deny = ACTION_DENY,
	native_layout_acl_action_count = ACTION_COUNT,
	native_layout_acl_action_check_state = ACTION_CHECK_STATE,
	native_layout_acl_action_create_state = ACTION_CREATE_STATE,
	native_layout_acl_action_log = ACTION_LOG,
	native_layout_acl_action_bits = ACL_ACTION_BITS,
	native_layout_acl_max_actions = ACL_MAX_ACTIONS,
	native_layout_acl_object_link_none = ACL_OBJECT_LINK_NONE,
	native_layout_acl_graph_fragment_base = ACL_GRAPH_FRAGMENT_BASE,
	native_layout_acl_graph_tcp_base = ACL_GRAPH_TCP_BASE,
	native_layout_acl_graph_icmp_base = ACL_GRAPH_ICMP_BASE,
	native_layout_acl_graph_protocol_points = ACL_GRAPH_PROTOCOL_POINTS,
	native_layout_acl_graph_max_direct_classes =
		ACL_GRAPH_MAX_DIRECT_CLASSES,
	native_layout_acl_graph_page_size = ACL_GRAPH_PAGE_SIZE,
	native_layout_acl_fieldmark_page_size = ACL_FIELDMARK_PAGE_SIZE,
	native_layout_acl_source_lanes = ACL_SOURCE_LANES,
	native_layout_acl_graph_fieldmark = ACL_GRAPH_FIELDMARK,
	native_layout_acl_graph_axis_device = ACL_GRAPH_AXIS_DEVICE,
	native_layout_acl_graph_axis_protocol = ACL_GRAPH_AXIS_PROTOCOL,
	native_layout_acl_graph_axis_src_port = ACL_GRAPH_AXIS_SRC_PORT,
	native_layout_acl_graph_axis_dst_port = ACL_GRAPH_AXIS_DST_PORT,
	native_layout_acl_graph_axis_dst = ACL_GRAPH_AXIS_DST,
	native_layout_acl_graph_axis_src = ACL_GRAPH_AXIS_SRC,
	native_layout_acl_graph_root = ACL_GRAPH_ROOT,
	native_layout_acl_graph_dst_port = ACL_GRAPH_DST_PORT,
	native_layout_acl_graph_dst_high = ACL_GRAPH_DST_HIGH,
	native_layout_acl_graph_dst_low = ACL_GRAPH_DST_LOW,
	native_layout_acl_graph_src_high = ACL_GRAPH_SRC_HIGH,
	native_layout_acl_graph_src_low = ACL_GRAPH_SRC_LOW,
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
	native_layout_pdump_rate_pps_max = PDUMP_RATE_PPS_MAX,
	native_layout_pdump_record_magic = PDUMP_RECORD_MAGIC,
	native_layout_pdump_min_ring_capacity = PDUMP_MIN_RING_CAPACITY,
	native_layout_pdump_ring_link_none = PDUMP_RING_LINK_NONE,
	native_layout_mbuf_max_size = MBUF_MAX_SIZE,
	native_layout_ring_record_frame_size = RING_RECORD_FRAME_SIZE,
	native_layout_ring_publish_batch_default = RING_PUBLISH_BATCH_DEFAULT,
	native_layout_ring_publish_batch_max = RING_PUBLISH_BATCH_MAX,
	native_layout_ring_evict_chunk_max = RING_EVICT_CHUNK_MAX,
	native_layout_ring_evict_chunk_share = RING_EVICT_CHUNK_SHARE,
};

// The values of the state maps and of fwstate: the ids of the functions a
// map layer names for the dataplane, which resolves each through its own
// registry, and a layer bucket's entries; the address families a sync
// frame names, the stash sizes a map takes, the sync MTUs and timeout a
// configuration starts from, the largest entry TTL, the index of an absent
// map link and the packet flag of a local sync emission.
//
// A sync record packs its frame and status to 57 bytes, which no Go view
// can take, so its geometry and statuses come as values instead.
enum native_layout_state {
	native_layout_l3s_index_size = L3S_INDEX_SIZE,
	native_layout_l3s_extra_buckets = L3S_EXTRA_BUCKETS,
	native_layout_fwmap_promote_value_keep_old =
		FWMAP_PROMOTE_VALUE_KEEP_OLD,
	native_layout_l3b_session_table_object_align =
		_Alignof(struct l3b_session_table_object),
	native_layout_l3s_key_align = _Alignof(struct l3s_key),
	native_layout_l3s_value_align = _Alignof(struct l3s_value),
	native_layout_fwmap_align = _Alignof(fwmap_t),
	native_layout_fwmap_bucket_align = _Alignof(fwmap_bucket_t),
	native_layout_fwmap_counter_align = _Alignof(fwmap_counter_t),
	native_layout_fwmap_uninitialized = FWMAP_UNINITIALIZED,
	native_layout_fwmap_hash_fnv1a = FWMAP_HASH_FNV1A,
	native_layout_fwmap_key_equal_default = FWMAP_KEY_EQUAL_DEFAULT,
	native_layout_fwmap_rand_lcg = FWMAP_RAND_LCG,
	native_layout_fwmap_rand_secure = FWMAP_RAND_SECURE,
	native_layout_fwmap_copy_key_default = FWMAP_COPY_KEY_DEFAULT,
	native_layout_fwmap_update_value_default = FWMAP_UPDATE_VALUE_DEFAULT,
	native_layout_fwmap_promote_value_default = FWMAP_PROMOTE_VALUE_DEFAULT,
	native_layout_fwmap_copy_key_fw4 = FWMAP_COPY_KEY_FW4,
	native_layout_fwmap_copy_key_fw6 = FWMAP_COPY_KEY_FW6,
	native_layout_fwmap_update_value_fwstate = FWMAP_UPDATE_VALUE_FWSTATE,
	native_layout_fwmap_promote_value_fwstate = FWMAP_PROMOTE_VALUE_FWSTATE,
	native_layout_fwmap_key_equal_fw4 = FWMAP_KEY_EQUAL_FW4,
	native_layout_fwmap_key_equal_fw6 = FWMAP_KEY_EQUAL_FW6,
	native_layout_fwmap_key_equal_nat64state_lan =
		FWMAP_KEY_EQUAL_NAT64STATE_LAN,
	native_layout_fwmap_key_equal_nat64state_wan =
		FWMAP_KEY_EQUAL_NAT64STATE_WAN,
	native_layout_fwmap_hash_nat64state_lan = FWMAP_HASH_NAT64STATE_LAN,
	native_layout_fwmap_hash_nat64state_wan = FWMAP_HASH_NAT64STATE_WAN,
	native_layout_fwmap_update_value_nat64state =
		FWMAP_UPDATE_VALUE_NAT64STATE,
	native_layout_fwmap_promote_value_nat64state =
		FWMAP_PROMOTE_VALUE_NAT64STATE,
	native_layout_fwmap_bucket_entries = FWMAP_BUCKET_ENTRIES,
	native_layout_fwstate_sync_frame_size =
		sizeof(struct fw_state_sync_frame),
	native_layout_fw_state_addr_type_ip4 = FW_STATE_ADDR_TYPE_IP4,
	native_layout_fw_state_addr_type_ip6 = FW_STATE_ADDR_TYPE_IP6,
	native_layout_fwstate_sync_record_size =
		sizeof(struct fwstate_sync_record),
	native_layout_fwstate_sync_record_status_offset =
		offsetof(struct fwstate_sync_record, status),
	native_layout_fwstate_sync_record_pending = FWSTATE_SYNC_RECORD_PENDING,
	native_layout_fwstate_sync_record_applied = FWSTATE_SYNC_RECORD_APPLIED,
	native_layout_fwstate_sync_record_suppressed =
		FWSTATE_SYNC_RECORD_SUPPRESSED,
	native_layout_fwstate_stash_default_size = FWSTATE_STASH_DEFAULT_SIZE,
	native_layout_fwstate_stash_min_size = FWSTATE_STASH_MIN_SIZE,
	native_layout_fwstate_stash_max_size = FWSTATE_STASH_MAX_SIZE,
	native_layout_fwstate_sync_default_mtu = FWSTATE_SYNC_DEFAULT_MTU,
	native_layout_fwstate_sync_min_mtu = FWSTATE_SYNC_MIN_MTU,
	native_layout_fwstate_ttl48_max = FWSTATE_TTL48_MAX,
	native_layout_fw_state_default_timeout = FW_STATE_DEFAULT_TIMEOUT,
	native_layout_fwstate_object_link_none = FWSTATE_OBJECT_LINK_NONE,
	native_layout_nat64state_udp_min = NAT64STATE_UDP_MIN,
	native_layout_nat64state_tcp_transitory_min =
		NAT64STATE_TCP_TRANSITORY_MIN,
	native_layout_nat64state_tcp_established_min =
		NAT64STATE_TCP_ESTABLISHED_MIN,
	native_layout_nat64state_timeout_max = NAT64STATE_TIMEOUT_MAX,
	native_layout_nat64s_object_link_none = NAT64S_OBJECT_LINK_NONE,
	native_layout_nat64s_stat_count = NAT64S_STAT_COUNT,
	native_layout_packet_flag_fwstate_sync_internal =
		PACKET_FLAG_FWSTATE_SYNC_INTERNAL,
};

// The stages of the dataplane's verdict on a proposed generation and what
// its refusal names.
enum native_layout_verdict {
	native_layout_cp_config_gen_verdict_none = CP_CONFIG_GEN_VERDICT_NONE,
	native_layout_cp_config_gen_verdict_pending =
		CP_CONFIG_GEN_VERDICT_PENDING,
	native_layout_cp_config_gen_verdict_accepted =
		CP_CONFIG_GEN_VERDICT_ACCEPTED,
	native_layout_cp_config_gen_verdict_refused =
		CP_CONFIG_GEN_VERDICT_REFUSED,
	native_layout_cp_config_gen_verdict_generation =
		CP_CONFIG_GEN_VERDICT_GENERATION,
	native_layout_cp_config_gen_verdict_module =
		CP_CONFIG_GEN_VERDICT_MODULE,
	native_layout_cp_config_gen_verdict_object =
		CP_CONFIG_GEN_VERDICT_OBJECT,
	native_layout_cp_config_gen_verdict_device =
		CP_CONFIG_GEN_VERDICT_DEVICE,
};

// The counter id of an entry that counts nothing, as a route table stores it
// for an uncounted nexthop.
enum native_layout_counters {
	native_layout_counter_invalid = COUNTER_INVALID,
	native_layout_counter_name_chunk_len = COUNTER_NAME_CHUNK_LEN,
};

int
main(void) {
	return 0;
}
