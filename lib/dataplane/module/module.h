#pragma once

#include <stdint.h>

#define MODULE_TYPE_LEN 80

// Dataplane <-> module .so ABI version.
//
// Bump this monotonically whenever the layout of a struct or function
// signature shared between the dataplane binary and a module .so changes.
//
// The dataplane's plugin loader rejects a .so whose exported version does
// not match this constant.
//
// 32: struct packet dropped the module_device_id field (56 -> 48 bytes).
// 33: struct module_ectx replaced the device index tables with the
// per-device routing targets and the module device id.
// 34: struct object_ectx gained the object's private per-context
// prepared buffer fields and the owning worker index.
// 35: struct device_entry_ectx took the padding after the direction
// field for the device index routing stamps onto packets.
// 36: struct config_gen_ectx gained the egress backing table with its
// absolute copy and the worker's receive device slot; struct
// device_ectx gained its registry device index.
// 37: struct config_gen_ectx gained the per-physical-device transmit
// buckets the output-entry terminals fill and the write stage drains.
// 38: struct packet dropped the unused receive device field.
// 39: struct dp_worker replaced its single device_id/queue_id pair with
// an assignment list (device, queue per polled queue), and struct
// config_gen_ectx replaced the worker's receive device slot with the
// reverse backing table and its absolute copy.
// 40: struct packet dropped its device field — the executing device is
// derived from the pipeline context, and struct module_ectx gained the
// registry device of its placement.
// 41: struct dp_config gained the last committed generation pointer.
// 42: struct module and struct dp_module gained config_layout.
// 43: struct registry_item lost the destroying flag, changing the layout
// of every module, device and object embedding it.
// 44: struct module and struct dp_module lost config_layout.
// 45: the acl filter structs carry interned first-match rule tables
// in place of the path joints with their decoders.
// 46: struct cp_module, cp_device and cp_object gained the embedded
// cp_entity base holding the registry item, the agent pointer and the
// memory context; the former config_item, agent and memory_context
// members are reached through the base now.
// 47: struct dp_port gained rss_queue_count.
// 48: struct dp_worker_assignment gained the assignment's rx service
// weight; the list stays part of dp_worker's plugin-visible contract.
// 49: struct dp_worker gained the rx_chained_drops counter pointer.
// 50: struct device_entry_ectx gained deadline_ns; struct config_gen_ectx
// gained nearest_deadline_ns and the current_entry back-reference for the
// device-entry deadline scheduler.
// 51: struct device_ectx gained the config_gen_ectx offset/absolute pair,
// so device handlers reach the executing entry they may arm.
// 53: struct spinlock widened from a byte to a 32-bit word, which
// widens every block allocator's lock and moves cp_config's agent lock.
// 54: the Rust SDK mutex's lock widened from a byte to a 32-bit word,
// which moves the value of every mutex in a plugin's configuration.
// 55: the route-mpls configuration carries per-family destination
// classifiers with rule maps in place of its filters.
// 56: the unrdup configuration carries per-family endpoint classifiers in
// place of its filters.
// 57: the forward configuration resolves the core class of every VLAN in
// the commit of a context and decodes its family root joints in place.
// 59: the acl configuration decodes its family root joints in place and
// keeps no family rule maps.
// 60: Rust SDK worker chunks store the total element count and the
// nominal chunk length instead of the chunk count and equal length.
// 61: counter registries store names in chunks.
// 62: L3B sessions store the inner flow and the exact real incarnation.
// 63: L3B publishes sequenced records with monotonic millisecond deadlines.
// 64: L3B session and eligibility deadlines include host suspend time.
// 65: the L3B session table owns each worker's WRR position.
// 66: per-worker object requests.
// 67: L3B sample storage.
// 68: L3B bindings.
// 69: L3B Echo groups.
// 70: L3B packet admission reasons.
// 71: counter periods.
// 72: the module position index.
// 73: worker stamp for coherent counter reads.
// 74: managed packet counters reserve private words in the native pool.
// 75: L3B reals carry a resolved source.
// 76: L3B reals carry the IPv6 splice offset.
// 77: L3B counts encapsulation refusals per module, VS and real.
// 78: L3B registers contiguous forwarding outcomes for each scope.
// 79: adjacent placements.
// 80: incarnation-bound error distribution.
// 81: per-service clone ingress.
// 82: worker-shared fanout credit.
// 83: retired configurations retain management state without placement.
// 84: recoverable session growth.
// 85: per-worker round acknowledgement.
// 86: session layer retirement state.
// 87: written L3B counter heads store the inverse even for period zero.
// 88: L3B v2 and fixed-size counter name chunks land together.
#define YANET_MODULE_ABI_VERSION 88

// Symbol name a module .so exports carrying its compiled-against
// YANET_MODULE_ABI_VERSION, as a uint32_t global.
#define YANET_MODULE_ABI_VERSION_SYMBOL "yanet_module_abi_version"

// Marks the module constructor symbol for export from the module object.
//
// Module dataplane objects are compiled with hidden visibility, so the
// new_module_<name> constructor would otherwise be unreachable by the
// plugin loader. Default visibility exports exactly that one symbol.
#define YANET_MODULE_EXPORT __attribute__((visibility("default")))

struct packet_front;
struct module_ectx;
struct dp_worker;
struct dp_config;
struct cp_module;

/*
 * Module handler called for a pipeline front.
 * Module should go through the front and handle packets.
 * For each input packet module should put into output or drop list of the
 * front.
 * Also module may create new packet and put the into output queue.
 */
typedef void (*module_handler)(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
);

// Commit handler: a preparation hook, run exactly once per config
// item, before any worker can see it.
//
// Runs inside the dataplane address space, from exactly one thread,
// when the item first appears in a published generation; a later
// generation carrying the same item does not run it again. Only
// generation-invariant derivation — from the item's own content
// alone, like absolutizing its own internal pointers — may be
// written. Controlplane-owned relative fields stay authoritative,
// and anything per-worker or referencing generation-owned memory
// belongs in the ectx layer instead. The thread holds no
// control-plane lock in production and is the installer holding the
// control-plane configuration lock in the harness; taking that lock
// self-deadlocks.
typedef void (*module_commit_handler)(
	struct dp_config *dp_config, struct cp_module *cp_module
);

// Execution-context commit handler: a per-worker derivation hook,
// run once per module
// execution context per published generation.
//
// Runs inside the dataplane address space during the per-worker
// absolutization pass, which re-derives everything from the
// authoritative fields, so a repeated pass rewrites the same values.
// Writes only the module's own private per-context buffer reached
// through the execution context; the shared module config and the
// context's authoritative fields are read-only here. Values that vary
// per worker belong in this hook, generation-invariant ones in the
// commit handler.
typedef void (*module_commit_ectx_handler)(
	struct module_ectx *module_ectx, struct cp_module *cp_module
);

struct module {
	char name[MODULE_TYPE_LEN];
	module_handler handler;
	module_commit_handler commit_handler;
	module_commit_ectx_handler commit_ectx_handler;
	// Size of the module's private per-context buffer, zero when the
	// module needs none. The control plane allocates a zeroed buffer
	// of this size for every module execution context it builds.
	uint64_t prepared_size;
};

typedef struct module *(*module_load_handler)();
