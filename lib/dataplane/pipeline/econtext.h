#pragma once

#include <stdint.h>

#include "common/cache.h"
#include "common/memory_address.h"
#include "common/rlist.h"
#include "lib/dataplane/device/device.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"

struct counter_value_handle;
struct counter_storage;

struct cp_module;
struct cp_chain;
struct cp_function;
struct cp_pipeline;
struct cp_device;
struct cp_object;

struct cp_config_gen;
struct cp_config_counter_storage_registry;
struct dp_config;

struct device_entry_ectx;

// The sentinel deadline of an entry with no time-driven invocation armed:
// set on every invocation and lowered only by an arm.
#define DEVICE_ENTRY_DEADLINE_NEVER UINT64_MAX

// One routing target of a module device, joining the generation-global
// device id with the target device's entries so the packet hot path
// routes with a single table load.
//
// A device absent from the generation keeps the invalid id and null
// entries; a present device always carries both entries, because its
// context is created as an input/output pair. The entry fields follow
// the offset/absolute pairing of the context structs: linking fills the
// offset twins, the publishing process derives the absolute ones, and
// the packet hot path loads only those.
struct module_device_target {
	uint16_t device_id;
	struct device_entry_ectx *input_entry;
	struct device_entry_ectx *output_entry;
	struct device_entry_ectx *abs_input_entry;
	struct device_entry_ectx *abs_output_entry;
};

struct module_ectx {
	// The module's packet handler.
	module_handler handler;

	// The module's configuration, as an absolute address for the packet
	// hot path.
	struct cp_module *abs_cp_module;

	// The module's counters, as absolute addresses for the packet hot
	// path.
	//
	// The publishing process derives them from the counter registry ids
	// of the configuration and the module's counter storage before the
	// context is released to workers; they are zero until then.
	struct counter_value_handle *rx_counter;
	struct counter_value_handle *tx_counter;
	struct counter_value_handle *drop_counter;
	struct counter_value_handle *reschedule_counter;

	// The module's counter storage, as an absolute address for the packet
	// hot path.
	struct counter_storage *abs_counter_storage;

	// The module's per-worker storages for its runtime counter registries,
	// as absolute addresses for the packet hot path.
	//
	// The storages run parallel to the configuration's runtime counter
	// registries: the count bounds an index into the array, which the
	// publishing process fills from the relative addresses the control
	// plane keeps, and which is zero until then.
	uint64_t runtime_counter_storage_count;
	struct counter_storage **abs_runtime_counter_storages_base;

	// The owning generation, as an absolute address for the packet hot
	// path.
	//
	// Device and module handlers reach the generation's executing entry —
	// and the entry they may arm — through it.
	struct config_gen_ectx *abs_config_gen_ectx;
	uint16_t packet_recirc_limit;

	// The registry device of the pipeline this context executes in.
	//
	// Stamped at creation from the owning device, independent of the
	// module's own device table: a module without device constraints
	// still learns here which device's pipeline placed it.
	uint16_t registry_device_id;

	// The module device id of the device whose entry this context
	// executes under, resolved when the context is linked. Packets
	// placement the module executes on occupies this slot, so
	// per-device classification reads it instead of a per-packet
	// device. Zero when the placement's device names no device of
	// the module — the classifiers' fallback id.
	uint32_t module_device_id;

	uint64_t device_target_count;
	// The module's per-device routing targets, as an absolute address for
	// the packet hot path.
	//
	// One target per device of the module's device list; a device absent
	// from the generation keeps the invalid id and null entries there.
	struct module_device_target *abs_device_targets;

	// One entry per object this module links to, as an absolute address
	// for the packet hot path.
	//
	// Each entry owns a counter storage spawned from the linked object's
	// link counter registry and references that object's per-worker
	// execution context.
	uint64_t object_link_count;
	struct module_object_link_ectx *abs_object_links;

	// The module's private per-context buffer, as an absolute address for
	// the packet hot path.
	//
	// Allocated zeroed by the control plane when the module declares a
	// size. Opaque to the control plane; filled by the module's
	// execution-context commit handler during the absolutization pass.
	void *abs_module_prepared;

	// What the control plane keeps: the addresses of everything above by
	// relative address, and the address of the array of absolute storage
	// addresses. The builder and the link pass fill them, the publishing
	// process derives the absolute addresses from them, and the free path
	// releases what they name.
	struct cp_module *cp_module;
	struct counter_storage *counter_storage;
	struct counter_storage **runtime_counter_storages;
	struct counter_storage **abs_runtime_counter_storages;
	struct config_gen_ectx *config_gen_ectx;
	struct module_device_target *device_targets;
	struct module_object_link_ectx *object_links;
	void *module_prepared;
	struct module_ectx *previous_committed;
};

// Per-worker, per-link state for a module's link to a cp_object.
//
// counter_storage holds the values for the counters declared in the linked
// object's link counter registry, private to this module link on this worker.
// object_ectx references the linked object's per-worker execution context.
struct module_object_link_ectx {
	// The linked object's context, as an absolute address for the
	// packet hot path.
	//
	// The publishing process copies it from the relative twin below
	// before the context is released to workers; it is zero until then.
	struct object_ectx *abs_object_ectx;
	// The link's counter storage, as an absolute address for the packet
	// hot path.
	//
	// The publishing process copies it from the relative twin below
	// before the context is released to workers; it is zero until then.
	struct counter_storage *abs_counter_storage;

	// What the control plane keeps: the addresses of both by relative
	// address. The builder fills them, the publishing process derives the
	// absolute addresses from them, and the free path releases the
	// storage.
	struct counter_storage *counter_storage;
	struct object_ectx *object_ectx;
};

// Return the object link execution context at the given link index, or NULL
// when the index is out of range (the module has no object link at that slot).
static inline struct module_object_link_ectx *
object_link_get_address(struct module_ectx *module_ectx, uint64_t index) {
	if (index >= module_ectx->object_link_count) {
		return NULL;
	}
	return module_ectx->abs_object_links + index;
}

// Return the per-worker counter storage for the module's runtime counter
// registry at the given index, or NULL when the index is out of range.
static inline struct counter_storage *
module_ectx_counter_storage(struct module_ectx *module_ectx, uint64_t index) {
	if (index >= module_ectx->runtime_counter_storage_count) {
		return NULL;
	}
	return module_ectx->abs_runtime_counter_storages_base[index];
}

// Return the routing target of a module device, or NULL when the index
// is out of range or the device is absent from this generation.
static inline struct module_device_target *
module_ectx_device_target(struct module_ectx *module_ectx, uint64_t index) {
	if (index >= module_ectx->device_target_count) {
		return NULL;
	}
	struct module_device_target *target =
		module_ectx->abs_device_targets + index;
	if (target->device_id == (uint16_t)-1) {
		return NULL;
	}
	return target;
}

// The registry device id of the pipeline this context executes in.
static inline uint16_t
module_ectx_global_device_id(struct module_ectx *module_ectx) {
	return module_ectx->registry_device_id;
}

struct chain_ectx {
	// The chain's counters, as absolute addresses for the packet hot
	// path.
	//
	// The publishing process derives them from the counter registry ids
	// of the configuration and the chain's counter storage before the
	// context is released to workers; they are zero until then.
	struct counter_value_handle *abs_counter_packet_reschedule;
	uint64_t length;

	// The final drop list of the owning worker's round, as an absolute
	// address for the packet hot path.
	//
	// The publishing process derives it from the worker's generation
	// context before the context is released to workers; it is zero
	// until then. Finished chain drop lists are spliced straight there,
	// so the packets never travel the per-stage front merges upward.
	struct packet_list *abs_drop_sink;

	// The chain's arrivals while it does not run: its inbox.
	//
	// A function of several chains lists each packet on the chain its
	// hash selects before any chain runs; the chain then takes its list
	// onto the input side of a front of its own, where its first module
	// finds the output of the function. A function of one chain hands its
	// whole output over on that front, so the inbox stays empty.
	struct packet_inbox schedule;

	// The chain's only module, as an absolute address for the packet hot
	// path.
	//
	// Set when the chain has exactly one module: the worker runs it
	// without an array. NULL with any other length.
	struct module_ectx *abs_module;

	// The chain's modules, as absolute addresses for the packet hot
	// path.
	//
	// With several modules this is the array the publishing process fills
	// from the relative addresses before the context is released to
	// workers. With one module it is the address of the single pointer
	// above, so a walk over the modules by index reads the same either
	// way.
	struct module_ectx **abs_modules;

	// What the control plane keeps: the configuration, the counter
	// storage and the modules.
	//
	// The builder fills them, the link pass and the publishing process
	// read them by relative address, the latter to derive the absolute
	// addresses, and the free path releases what they name. A chain of one
	// module keeps that module in the context itself and allocates no
	// arrays. A chain of several keeps the modules in one array by
	// relative address, and the address of the array of absolute
	// addresses in the other, which the publishing process fills and the
	// free path releases.
	struct cp_chain *cp_chain;
	struct counter_storage *counter_storage;
	struct module_ectx *module;
	struct module_ectx **module_ptrs;
	struct module_ectx **modules;
};

struct function_ectx {
	// The function's counters, as absolute addresses for the packet hot
	// path.
	//
	// The publishing process derives them from the counter registry ids
	// of the configuration and the function's counter storage before the
	// context is released to workers; they are zero until then.
	struct counter_value_handle *abs_counter_packet_in;
	struct counter_value_handle *abs_counter_packet_out;
	struct counter_value_handle *abs_counter_packet_drop;
	struct counter_value_handle *abs_counter_packet_reschedule;
	uint64_t chain_count;
	uint64_t chain_map_size;

	// The function's only chain, as an absolute address for the packet
	// hot path.
	//
	// Set when the function has exactly one chain: the hash demux is
	// skipped and no pointer array exists. A packet takes the chain when
	// its weight is positive, and none does when the weight is zero.
	// NULL with any other chain count.
	struct chain_ectx *abs_chain;

	// The function's chains, as absolute addresses for the packet hot
	// path.
	//
	// With several chains this is the array the publishing process fills
	// from the relative addresses before the context is released to
	// workers. With one chain it is the address of the single pointer
	// above, so a walk over the chains by index reads the same either
	// way.
	struct chain_ectx **abs_chains;

	// What the control plane keeps: the configuration, the counter
	// storage and the chains.
	//
	// The builder fills them, the link pass and the publishing process
	// read them by relative address, the latter to derive the absolute
	// addresses, and the free path releases what they name. A function of
	// one chain keeps that chain in the context itself and allocates no
	// arrays. A function of several keeps the chains in one array by
	// relative address, and the address of the array of absolute
	// addresses in the other, which the publishing process fills and the
	// free path releases.
	struct cp_function *cp_function;
	struct counter_storage *counter_storage;
	struct chain_ectx *chain;
	struct chain_ectx **chain_ptrs;
	struct chain_ectx **chains;

	// The function's chains, indexed by packet hash for the demux.
	//
	// Creation writes relative addresses; the publishing process
	// recodes them to absolute ones in place, re-deriving the
	// weighted expansion from the chains array and the controlplane
	// weights so repeated passes stay correct.
	struct chain_ectx *chain_map[];
};

struct pipeline_ectx {
	// The pipeline's counters, as absolute addresses for the packet hot
	// path.
	//
	// The publishing process derives them from the counter registry ids
	// of the configuration and the pipeline's counter storage before the
	// context is released to workers; they are zero until then.
	struct counter_value_handle *abs_counter_packet_in;
	struct counter_value_handle *abs_counter_packet_out;
	struct counter_value_handle *abs_counter_packet_drop;
	struct counter_value_handle *abs_counter_packet_reschedule;
	uint64_t length;

	// The pipeline's arrivals while it does not run: its inbox.
	//
	// A device entry of several pipelines lists each packet on the
	// pipeline its hash selects before any pipeline runs; the pipeline
	// then takes its list onto the output side of a front of its own,
	// where its first function finds the output of the entry. When the
	// only pipeline is enabled, it bypasses its inbox. Without functions
	// it needs no separate front either.
	struct packet_inbox schedule;

	// The pipeline's only function, as an absolute address for the packet
	// hot path.
	//
	// Set when the pipeline has exactly one function: the worker runs it
	// without an array. NULL with any other length.
	struct function_ectx *abs_function;

	// The pipeline's functions, as absolute addresses for the packet hot
	// path.
	//
	// With several functions this is the array the publishing process
	// fills from the relative addresses before the context is released to
	// workers. With one function it is the address of the single pointer
	// above, so a walk over the functions by index reads the same either
	// way.
	struct function_ectx **abs_functions;

	// What the control plane keeps: the configuration, the counter
	// storage and the functions.
	//
	// The builder fills them, the link pass and the publishing process
	// read them by relative address, the latter to derive the absolute
	// addresses, and the free path releases what they name. A pipeline of
	// one function keeps that function in the context itself and
	// allocates no arrays. A pipeline of several keeps the functions in
	// one array by relative address, and the address of the array of
	// absolute addresses in the other, which the publishing process fills
	// and the free path releases.
	struct cp_pipeline *cp_pipeline;
	struct counter_storage *counter_storage;
	struct function_ectx *function;
	struct function_ectx **function_ptrs;
	struct function_ectx **functions;
};

enum device_entry_direction {
	device_entry_direction_input,
	device_entry_direction_output,
};

// Worklist state of a device entry, for the owning worker only.
//
// The ready state rides the generation's ready list and the home
// state its home list. The scheduling path moves an entry to ready
// from the home list, and the round works every ready entry back
// home.
enum device_entry_schedule_state {
	device_entry_schedule_ready = 0,
	device_entry_schedule_home = 1,
};

// The counters of a device entry, in the order they stand in the counter
// storage of the device.
//
// The execution context of the entry reaches all of them from the first.
// The control plane keeps them together in the registry of the device
// and refuses one whose counters stand apart, and a pool of counter
// values never starts where the two rows of a device would leave their
// page.
enum device_entry_counter {
	device_entry_counter_rx,
	device_entry_counter_entry,
	device_entry_counter_tx,
	device_entry_counter_drop,
	device_entry_counter_recirc_drop,
	device_entry_counter_reschedule,
};

// The values one counter of a device entry takes: packets and bytes.
#define DEVICE_ENTRY_COUNTER_SIZE 2

typedef void (*device_entry_runner)(struct dp_worker *, struct device_entry_ectx *, struct packet_front *);

struct device_entry_ectx {
	device_handler handler;

	// The entry's next time-driven invocation, in nanoseconds.
	//
	// The owning worker's business only, like the schedule lists: built
	// to zero at the first worklist build (so the entry fires once right
	// after the generation applies), reset to the never sentinel before
	// each invocation, and lowered — never raised — by every arm.
	uint64_t deadline_ns;

	// Worker-side worklist membership and round dispatch.
	//
	// The node links this entry into one of the generation's two
	// worklists and the direction selects input or output processing;
	// the back reference reaches the owning device without an array
	// walk (an offset pointer filled by the control plane, as is the
	// direction). List links are the owning worker's business only.
	struct rlist schedule_node;
	uint8_t schedule_list;
	uint8_t direction;
	// The device this entry belongs to, as an index into the
	// generation's device table.
	//
	// The output-entry terminal resolves the entry's whole output
	// through the egress backing table by this index.
	uint16_t device_id;
	// The sum of pipeline weights is bounded at 65535. Keeping it here
	// leaves the entry and its trailing map in the same allocation class.
	uint32_t pipeline_map_size;
	// The owning device, as an absolute address for the packet hot
	// path.
	//
	// The publishing process copies it from the relative twin below
	// before the context is released to workers; it is zero until then.
	struct device_ectx *abs_device_ectx;

	// The entry's counters, as one absolute address for the packet hot
	// path: of the first, the packets the entry received.
	//
	// The six stand in a row behind it on one page of the storage, two
	// values apart, each in its place of the enumeration of the counters.
	// The publishing process derives the address from the counter
	// registry id of the first and the device's counter storage before
	// the context is released to workers; it is zero until then.
	struct counter_value_handle *counter_packet;
	uint64_t pipeline_count;

	// Selected after all children of this entry have been resolved.
	device_entry_runner run;

	// The entry's only pipeline, as an absolute address for the packet
	// hot path.
	//
	// Set when the entry has exactly one pipeline: the hash demux is
	// skipped and no pointer array exists. A packet takes the pipeline
	// when its weight is positive, and none does when the weight is zero.
	// NULL with any other pipeline count.
	struct pipeline_ectx *abs_pipeline;

	// The entry's pipelines, as absolute addresses for the packet hot
	// path.
	//
	// With several pipelines this is the array the publishing process
	// fills from the relative addresses before the context is released
	// to workers. With one pipeline it is the address of the single
	// pointer above, so a walk over the pipelines by index reads the
	// same either way.
	struct pipeline_ectx **abs_pipelines;

	// The input side of the entry's stage: its inbox for packets awaiting
	// processing.
	//
	// The worker detaches each batch onto a front of its own before
	// invoking the entry, so packets routed back here during processing
	// remain queued for the next traversal.
	struct packet_inbox schedule;

	// What the control plane keeps: the owning device and the pipelines.
	//
	// The builder fills them, the link pass and the publishing process
	// read them by relative address, the latter to derive the absolute
	// addresses, and the free path releases what they name. An entry of
	// one pipeline keeps that pipeline in the context itself and
	// allocates no arrays. An entry of several keeps the pipelines in one
	// array by relative address, and the address of the array of absolute
	// addresses in the other, which the publishing process fills and the
	// free path releases.
	struct device_ectx *device_ectx;
	struct pipeline_ectx *pipeline;
	struct pipeline_ectx **pipeline_ptrs;
	struct pipeline_ectx **pipelines;

	// The entry's pipelines, indexed by packet hash for the demux.
	//
	// Creation writes relative addresses; the publishing process
	// recodes them to absolute ones in place, re-deriving the
	// weighted expansion from the pipelines array and the
	// controlplane weights so repeated passes stay correct.
	struct pipeline_ectx *pipeline_map[];
};

struct device_ectx {
	// The device's entries, as absolute addresses for the packet hot
	// path.
	//
	// The publishing process copies them from the relative twins below
	// before the context is released to workers; they are zero until
	// then, and the packet hot path loads them directly.
	struct device_entry_ectx *abs_input_pipelines;
	struct device_entry_ectx *abs_output_pipelines;
	// The same device, as an absolute address for the packet hot path.
	//
	// The publishing process copies it from the relative twin below
	// before the context is released to workers; it is zero until then.
	struct cp_device *abs_cp_device;
	// The owning generation, as an absolute address for the packet hot
	// path.
	//
	// The publishing process copies it from the relative twin below
	// before the context is released to workers; it is zero until then.
	// Device handlers reach the generation's executing entry — and the
	// entry they may arm — through it.
	struct config_gen_ectx *abs_config_gen_ectx;
	// The device's index in the generation's device table.
	//
	// Module contexts created under this device stamp it as their
	// placement, so handlers resolve the pipeline they execute in
	// without per-packet state.
	uint16_t device_id;

	// What the control plane keeps: the addresses of everything above by
	// relative address. The builder fills them, the link pass and the
	// publishing process read them, the latter to derive the absolute
	// addresses, and the free path releases what they name. The vxlan
	// handlers read the configuration of their device through it on every
	// invocation.
	struct cp_device *cp_device;
	struct counter_storage *counter_storage;
	struct device_entry_ectx *input_pipelines;
	struct device_entry_ectx *output_pipelines;
	struct config_gen_ectx *config_gen_ectx;
	struct device_ectx *previous_committed;
};

// One counter of a device entry, by its place in the row the six stand
// in from the first.
static inline struct counter_value_handle *
device_entry_ectx_counter(
	struct device_entry_ectx *entry_ectx, enum device_entry_counter counter
) {
	return (struct counter_value_handle
			*)((uint64_t *)entry_ectx->counter_packet +
			   DEVICE_ENTRY_COUNTER_SIZE * (uint64_t)counter);
}

// The modules of a chain context, by relative address: one slot per
// module, the length of the context bounding the walk.
//
// A chain of one module keeps that module in the context itself and has
// no pointer array, so its single field stands in for the array: a walk
// over the slots by index resolves each module the same way for either
// length. The slots belong to the control plane.
static inline struct module_ectx **
chain_ectx_module_slots(struct chain_ectx *chain_ectx) {
	if (chain_ectx->length == 1) {
		return &chain_ectx->module;
	}
	return ADDR_OF(&chain_ectx->module_ptrs);
}

// The functions of a pipeline context, by relative address, as the
// modules of a chain come by chain_ectx_module_slots.
static inline struct function_ectx **
pipeline_ectx_function_slots(struct pipeline_ectx *pipeline_ectx) {
	if (pipeline_ectx->length == 1) {
		return &pipeline_ectx->function;
	}
	return ADDR_OF(&pipeline_ectx->function_ptrs);
}

// The chains of a function context, by relative address: one slot per
// chain, the count of the context bounding the walk.
//
// A function of one chain keeps that chain in the context itself and has
// no pointer array, so its single field stands in for the array: a walk
// over the slots by index resolves each chain the same way for either
// count. The slots belong to the control plane.
static inline struct chain_ectx **
function_ectx_chain_slots(struct function_ectx *function_ectx) {
	if (function_ectx->chain_count == 1) {
		return (struct chain_ectx **)&function_ectx->chain;
	}
	return ADDR_OF(&function_ectx->chain_ptrs);
}

// The pipelines of a device entry context, by relative address, as a
// function's chains come by function_ectx_chain_slots.
static inline struct pipeline_ectx **
device_entry_ectx_pipeline_slots(struct device_entry_ectx *entry_ectx) {
	if (entry_ectx->pipeline_count == 1) {
		return (struct pipeline_ectx **)&entry_ectx->pipeline;
	}
	return ADDR_OF(&entry_ectx->pipeline_ptrs);
}

// Per-worker execution context for a cp_object.
//
// Owns the counter_storage spawned from the object's counter_registry for this
// worker. Counters are read by name through the storage, and the storage is
// reachable through the config generation's tag-indexed counter storage
// registry under the object_type and object_name tags. Only an object a module
// configuration of the generation links has one: the contexts of the modules
// linking it reach it through their object links.
struct object_ectx {
	struct cp_object *cp_object;
	// The same object, as an absolute address for the packet hot
	// path.
	//
	// The publishing process copies it from the relative field above
	// before the context is released to workers; it is zero until
	// then.
	struct cp_object *abs_cp_object;
	struct counter_storage *counter_storage;
	// The same storage, as an absolute address for the packet hot
	// path.
	//
	// The publishing process copies it from the relative field above
	// before the context is released to workers; it is zero until
	// then.
	struct counter_storage *abs_counter_storage;
	// Offset pointer to the object's private per-context buffer,
	// allocated zeroed by the control plane when the object declares a
	// size. Opaque to the control plane; filled by the object's
	// execution-context commit handler during the absolutization pass.
	void *object_prepared;
	// The same buffer, as an absolute address for the packet hot
	// path.
	//
	// The publishing process copies it from the relative field above
	// before the context is released to workers; it is zero until
	// then.
	void *abs_object_prepared;

	// Index of the worker this context belongs to, fixed when the
	// context is built. A commit hook preparing worker-indexed state
	// selects its slot through it; objects have no generation back
	// reference to recover the index from, unlike module contexts.
	uint64_t worker_idx;
	struct object_ectx *previous_committed;
};

struct config_gen_ectx {
	struct cp_config_gen *cp_config_gen;
	// The number of the generation this context belongs to, copied from
	// the control-plane generation when the context is built.
	//
	// It is fixed for the life of the context, so a round reads it from
	// the context it snapshotted instead of chasing the control-plane
	// generation for it.
	uint64_t gen;
	struct phy_device_map *phy_device_maps;

	struct cp_config_counter_storage_registry *counter_storage_registry;

	// Offset pointer to a separately allocated array of object_ectx offset
	// pointers, one per object index, parallel to devices below. Lives in
	// its own allocation because devices[] is the trailing flexible array
	// member.
	//
	// The slot of an object no module configuration of the generation
	// links stays empty.
	uint64_t object_count;
	struct object_ectx **objects;

	// Per-worker scratch front reused across worker rounds.
	//
	// Initialized once when the ectx is created and left clean at the
	// end of every worker round, so the worker loop reuses it in place
	// instead of reinitializing a fresh front on each iteration. The
	// drop list doubles as the round's final drop list: finished chain
	// drop lists are spliced into it directly, bypassing the per-stage
	// front merges.
	struct packet_front packet_front;

	// The device-entry home list.
	//
	// At rest every entry is linked onto it. The first build links
	// each device's input entry before its output one; entries that
	// run in a round return to the tail, while idle entries stay in
	// place. Links are raw pointers built only by the owning worker,
	// which also raises the ready flag on first build; the control
	// plane leaves these fields zeroed.
	struct rlist entry_list;
	// The queue of entries scheduled to run this round.
	//
	// Filled by packet scheduling and the due-entry sweep, and
	// drained by the round, which moves each entry back to the home
	// list before running it; empty between rounds. Shares the link
	// contract of the home list.
	struct rlist ready_list;
	uint8_t schedules_ready;

	// The earliest armed deadline over the generation's entries.
	//
	// The owning worker's business only, lowered by every arm and
	// recomputed by the due-entry sweep; a stale-low value costs one
	// extra sweep that finds nothing due.
	uint64_t nearest_deadline_ns;
	// The device entry the worker is currently dispatching.
	//
	// Set around each entry invocation and restored afterwards, so a
	// module handler reaches the entry it executes under — and the entry
	// it may arm — through its generation context. NULL between
	// invocations.
	struct device_entry_ectx *current_entry;

	// Offset pointer to an array of per-slot offset pointers to the
	// devices, mirroring the tail below.
	//
	// Owned by the control plane: creation fills it and the free,
	// link and module-build paths walk it, so the relative addresses
	// stay available after the tail is turned into absolute ones.
	struct device_ectx **device_ptrs;
	uint64_t device_count;
	// The registry slot of each physical device.
	//
	// Resolved at build by reversing the egress backing table, so the
	// receive stamp — which starts from the assignment's physical
	// device — names a registry device without assuming any alignment
	// between the two device namespaces. A device no registry entry
	// backs reads as the no-port sentinel, and receive on it then
	// drops into the absent-device path.
	uint64_t backing_registry_count;
	uint16_t *backing_registry;
	// The same table, as an absolute address for the packet hot path.
	//
	// The publishing process copies it from the relative field above
	// before the context is released to workers; it is zero until
	// then.
	uint16_t *abs_backing_registry;
	// Registry slot to physical transmit device, resolved once at
	// build by name against the port topology.
	//
	// The no-port sentinel marks a device whose egress has no port
	// counterpart. The write stage resolves every outgoing packet
	// through this table, so registry order never has to agree with
	// topology order for a packet to reach the right port.
	uint16_t *egress_backing;
	// The same table, as an absolute address for the packet hot path.
	//
	// The publishing process copies it from the relative field above
	// before the context is released to workers; it is zero until
	// then.
	uint16_t *abs_egress_backing;

	// Transmit output buckets, one per physical device, filled by the
	// output-entry terminals as they decide each packet's egress.
	//
	// A packet lands in the bucket of the port it will leave through,
	// so the write stage drains whole buckets — its own device into the
	// local burst, every other into that device's pipes — without
	// reading a per-packet destination again. The lists are round
	// scratch like the round front: empty at the end of every round.
	uint32_t tx_bucket_count;
	struct packet_list *tx_buckets;
	// The same array, as an absolute address for the packet hot path.
	//
	// The publishing process copies it from the relative field above
	// before the context is released to workers; it is zero until
	// then.
	struct packet_list *abs_tx_buckets;
	// Only successful acquisitions join these reverse-order release lists.
	struct module_ectx *committed_modules;
	struct device_ectx *committed_devices;
	struct object_ectx *committed_objects;
	// The generation's devices, as absolute addresses for the packet
	// hot path.
	//
	// The publishing process copies them from the device_ptrs array
	// before the context is released to workers; they are zero until
	// then, and the packet hot path loads them directly.
	struct device_ectx *devices[];
};

// Size of a generation context's transmit bucket array allocation.
//
// One packet list per physical port, and never less than a cache line.
// The block allocator packs blocks smaller than a line of neighbouring
// workers into one line, and a worker writes its buckets for every
// packet an output entry finishes, so the array takes a whole line that
// keeps it clear of the buckets of another worker. An array of as many
// ports as a line holds lists is a line or more by itself. No port takes
// no block.
static inline size_t
config_gen_ectx_tx_buckets_size(uint32_t tx_bucket_count) {
	size_t size = sizeof(struct packet_list) * (size_t)tx_bucket_count;
	if (tx_bucket_count != 0 && size < YANET_CACHE_LINE_SIZE) {
		size = YANET_CACHE_LINE_SIZE;
	}
	return size;
}

// Returns the dp_config that the worker's active config generation
// belongs to, reached through the module_ectx -> config_gen_ectx ->
// cp_config_gen offset-pointer chain.
//
// Returns NULL if any hop of the chain is not wired, so callers must treat
// a NULL result as "unavailable" and fall back accordingly rather than
// dereferencing it.
struct dp_config *
module_ectx_dp_config(struct module_ectx *module_ectx);

static inline struct device_ectx *
config_gen_ectx_get_device(
	struct config_gen_ectx *config_gen_ectx, uint64_t index
) {
	if (index >= config_gen_ectx->device_count) {
		return NULL;
	}
	return config_gen_ectx->devices[index];
}

// Return the object execution context installed at the given object index, or
// NULL when the index is out of range or no context was created for that slot.
static inline struct object_ectx *
config_gen_ectx_get_object(
	struct config_gen_ectx *config_gen_ectx, uint64_t index
) {
	if (index >= config_gen_ectx->object_count) {
		return NULL;
	}
	struct object_ectx **objects = ADDR_OF(&config_gen_ectx->objects);
	return ADDR_OF(objects + index);
}
