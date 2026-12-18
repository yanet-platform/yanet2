// Dataplane helpers over the C the Rust handler runtime builds on.
//
// The shim holds the construction of the plugin descriptors the loaders free,
// the packet redirect of a module to a device entry, the deadline arm of the
// executing device entry, the headroom growth of a frame, the packet parser and
// the packet encapsulation routines, whose sources the build compiles in. It is
// compiled into each module plugin with hidden visibility, so the routing logic
// (recirculation budget, device entry scheduling, reschedule counters), the
// parser and the encapsulation stay the C code every C module runs, and a
// plugin exports and imports none of it: the symbols are hidden, so a call
// resolves inside the plugin at load time. A Rust call site still reaches the
// function through a plugin-local global offset table slot, one extra load per
// call, because stable rustc emits a non-relaxable GOT-relative reference.
//
// The resolution of a multi-extent slice is the one exception: it is the
// dataplane's own mapping registry, which the shim reaches through a weak
// reference to the symbol the dataplane exports.
#pragma once

#include <stddef.h>
#include <stdint.h>

#include "lib/dataplane/module/module.h"
#include "lib/dataplane/object/object.h"

#include "shim_visibility.h"

struct module_ectx;
struct module_device_target;
struct object_ectx;
struct dp_worker;
struct dp_worker_assignment;
struct packet;
struct packet_front;
struct rte_mbuf;
struct shm_vmap_desc;

// Worker index of a module execution context whose worker is not known.
#define YANET_SYS_DP_WORKER_IDX_NONE 0xFFFFFFFFFFFFFFFFULL

// Absolute addresses and dimensions of one physical port and this worker's
// assignments. A null key means that no usable RSS report is available.
struct yanet_sys_dp_port_view {
	const uint8_t *rss_key;
	const uint16_t *rss_reta;
	const struct dp_worker_assignment *assignments;
	uint64_t rss_queue_count;
	uint32_t assignment_count;
	uint16_t rss_key_len;
	uint16_t rss_reta_size;
	uint16_t slot;
};

// Allocates the zeroed descriptor a module plugin's constructor returns, or
// NULL when out of memory.
//
// The C allocator owns it, so the module loader can free it. The name, which
// needs no terminator, is copied up to one byte short of the type field, so
// it stays terminated with zeros after it. The handler, the per-context
// commit hook and the prepared size are stored as given, and the module
// registers no per-generation commit hook.
YANET_SYS_HIDDEN struct module *
yanet_sys_dp_module_new(
	const char *name,
	size_t name_len,
	module_handler handler,
	module_commit_ectx_handler commit_ectx_handler,
	uint64_t prepared_size
);

// As the module descriptor constructor, for an object type: zeroed, or NULL
// when out of memory.
//
// The object loader frees it. The name is bounded and terminated as for a
// module, and an absent per-context commit hook registers none.
YANET_SYS_HIDDEN struct object *
yanet_sys_dp_object_new(
	const char *name,
	size_t name_len,
	object_commit_ectx_handler commit_ectx_handler,
	uint64_t prepared_size
);

// Index of the worker whose execution context holds the module context, for
// its commit handler, which is not told its worker.
//
// The generation keeps one context per worker at the worker's index, so the
// index is where the module's own context appears; it must agree with the
// worker C commit handlers find for the same context. Returns
// YANET_SYS_DP_WORKER_IDX_NONE when the context is not among them.
YANET_SYS_HIDDEN uint64_t
yanet_sys_dp_module_worker_idx(struct module_ectx *module_ectx);

// dp_vmap_resolve (lib/dataplane/config/vmap.h) in the dataplane of a
// module context's generation. Returns 0 with the contiguous base of a
// descriptor's values and the bytes the view spans stored, or with NULL and 0
// for a NULL or empty descriptor. Otherwise stores NULL and 0 and returns a
// negative errno.
//
// The plugin binds the dataplane's symbol weakly when it is loaded. A host
// that does not export it, such as a host test of the SDK, refuses every
// descriptor with -ENOSYS.
YANET_SYS_HIDDEN int
yanet_sys_dp_module_vmap_resolve(
	struct module_ectx *module_ectx,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
);

// As yanet_sys_dp_module_vmap_resolve, for an object context.
//
// An object context names no generation, so the dataplane is the one the
// object's agent is attached to, which prepares the object.
YANET_SYS_HIDDEN int
yanet_sys_dp_object_vmap_resolve(
	struct object_ectx *object_ectx,
	const struct shm_vmap_desc *desc,
	void **base,
	uint64_t *bytes
);

// Direct physical backing of a registry device in the current generation.
// The slot is UINT16_MAX when no direct backing exists.
YANET_SYS_HIDDEN struct yanet_sys_dp_port_view
yanet_sys_dp_physical_port(
	struct module_ectx *module_ectx,
	const struct dp_worker *worker,
	uint16_t device
);

// Routes a packet to a module device target, to its input entry when the
// selector is non-zero and to its output entry otherwise.
//
// The packet lands on the schedule of the target entry and counts as one
// reschedule on the packet front. An exhausted recirculation budget drops
// the packet on the front instead, counted as rescheduled all the same,
// and counts the drop on the entry.
YANET_SYS_HIDDEN void
yanet_sys_dp_redirect(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct module_device_target *target,
	int to_input,
	struct packet *packet
);

// device_entry_ectx_arm (lib/dataplane/pipeline/schedule.h) on the device
// entry executing the module: lowers its deadline to deadline_ns.
//
// The entry's deadline and the generation's earliest one only decrease, so
// a later deadline leaves an earlier one in place, and a deadline at or
// before the round's time leaves the entry due for the next sweep. Outside
// a handler invocation no entry executes, and the call does nothing.
YANET_SYS_HIDDEN void
yanet_sys_dp_arm(struct module_ectx *module_ectx, uint64_t deadline_ns);

// packet_headroom_prepend (lib/dataplane/packet/data.h): grows the first
// segment of the mbuf at the front; NULL, mbuf unchanged, when out of room.
//
// The growth is by len bytes into the headroom the packet descriptor sharing
// the buffer leaves; the return value is the new start of the data. The Rust
// runtime inlines its own twin; a test compares the two.
YANET_SYS_HIDDEN char *
yanet_sys_dp_headroom_prepend(struct rte_mbuf *mbuf, uint16_t len);

// packet_front_pass (lib/dataplane/module/packet_front.h): moves the whole
// input list to the output with the input counters.
//
// The Rust runtime inlines its own twin; a test compares the two.
YANET_SYS_HIDDEN void
yanet_sys_dp_front_pass(struct packet_front *packet_front);

// parse_packet (lib/dataplane/packet/packet.h): parses the frame as the
// dataplane parses a received packet; 0 on success, -1 when it refuses it.
//
// It writes the header types and offsets, the VLAN id of a tagged frame, the
// flow hash and the fragment fields of the packet, and reads its first
// segment within the packet length.
YANET_SYS_HIDDEN int
yanet_sys_dp_parse(struct packet *packet);

// The packet encapsulation of lib/dataplane/packet, as the C modules call it.
//
// Each returns 0 on success and -1 when the packet cannot take the header.

// packet_ip4_encap: prepends an outer IPv4 header of dst and src to an IPv4
// or IPv6 packet.
//
// The addresses are 4 bytes each in network order; dscp_flag is a
// DSCP_MARK_* value.
YANET_SYS_HIDDEN int
yanet_sys_dp_ip4_encap(
	struct packet *packet,
	const uint8_t *dst,
	const uint8_t *src,
	uint8_t dscp_flag
);

// packet_ip6_encap: as yanet_sys_dp_ip4_encap with an outer IPv6 header
// (16-byte addresses).
YANET_SYS_HIDDEN int
yanet_sys_dp_ip6_encap(
	struct packet *packet,
	const uint8_t *dst,
	const uint8_t *src,
	uint8_t dscp_flag
);

// packet_mpls_encap: prepends one MPLS label stack entry to the packet's
// network header.
YANET_SYS_HIDDEN int
yanet_sys_dp_mpls_encap(
	struct packet *packet,
	uint32_t label,
	uint8_t tc,
	uint8_t bottom,
	uint8_t ttl
);

// packet_ip4_encap_udp: wraps the network packet in UDP over IPv4 (4-byte
// addresses, network order) with the given host-order ports.
YANET_SYS_HIDDEN int
yanet_sys_dp_ip4_encap_udp(
	struct packet *packet,
	const uint8_t *src,
	const uint8_t *dst,
	uint16_t src_port,
	uint16_t dst_port
);

// packet_ip6_encap_udp: as yanet_sys_dp_ip4_encap_udp over IPv6 (16-byte
// addresses).
YANET_SYS_HIDDEN int
yanet_sys_dp_ip6_encap_udp(
	struct packet *packet,
	const uint8_t *src,
	const uint8_t *dst,
	uint16_t src_port,
	uint16_t dst_port
);

// packet_decap: removes the IP-in-IP or GRE tunnel headers of the packet.
YANET_SYS_HIDDEN int
yanet_sys_dp_decap(struct packet *packet);
