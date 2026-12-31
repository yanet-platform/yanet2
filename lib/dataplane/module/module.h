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
// 62: struct config_gen_ectx gained the number of its generation; struct
// module_object_link_ectx and struct object_ectx gained the absolute
// address of their counter storage.
// 63: the module, device, function, pipeline and chain contexts list what
// the worker reads before what the control plane keeps. A device entry
// and a function keep a single child inline and allocate the pointer
// arrays only for several children; the pipeline, chain and device entry
// schedules shrank from a packet front to an input inbox, because every
// stage but the round now runs on a front of its own on the stack.
// 64: the module, chain, function, pipeline and device entry contexts
// count the packets a stage routes to the schedule of a device entry in
// one counter, where the routes to an input entry and the routes to an
// output entry had one each, and the packet front keeps one tally of
// them.
// 65: a device entry context reaches its six counters from one handle,
// the first of the row they stand in, where it kept one handle each.
// 66: a chain context of one module and a pipeline context of one
// function keep that module and that function in the context itself,
// where every chain and every pipeline ended in an array of absolute
// addresses, and what the control plane keeps follows what the worker
// reads.
// 67: Rust SDK worker state places one whole record per worker, whose
// chunks keep a table of their own, where every worker's chunks shared
// one table, and a derived component stores a record without placement.
// 68: the execution-context commit handlers of modules and objects return
// zero or a negative errno that refuses the generation, struct cp_config
// gained the proposal slot and struct cp_config_gen the verdict record.
// 69: struct cp_entity gained multi-extent virtual mapping metadata, and
// struct dp_config gained the backing page size.
// 70: a Rust SDK record stores a borrowed slice as a struct shm_vmap_desc,
// where it kept a pointer and a length or a chunk table, and a Rust plugin
// resolves one of several extents through dp_vmap_resolve.
// 71: struct lpm keeps its 1 KiB pages of 4-byte slots in a struct
// shm_vmap_desc, linked by page index, where it kept a chunk directory of
// 2 KiB pages of 8-byte self-relative slots, and its values shrank to 31
// bits. Every prefix lookup takes the tree's root, which the module or
// object resolves at commit through a commit handler and keeps in its
// prepared state.
// 72: struct value_table keeps its v_dim * h_dim cells row after row in a
// struct shm_vmap_desc, where it kept an array of row pointers to one block
// per row, and grew from 24 to 56 bytes. Every join reads the table's
// struct value_rows, which the module or object resolves at commit through
// value_rows_resolve and keeps in its prepared state.
// 73: context-owned item references, paired release hooks and instance
// acknowledgement.
// 74: struct rule_table keeps its class_count * h_dim cells row after row in
// a struct shm_vmap_desc, where it kept an array of row pointers to one
// block per row, and grew from 56 to 80 bytes. Every rule lookup reads the
// table's struct rule_rows, which the module resolves at commit through
// rule_rows_resolve and keeps in its prepared state.
// 75: multi-extent views resolve through their owning configuration item.
// 76: struct shm_vmap_desc has a back link where it kept its extent count,
// which moved into the first struct shm_vmap_extent of its table, next to a
// byte count now 32 bits wide. struct cp_entity keeps its slices in a list
// with the page size their extents are mapped at, in place of a list head and
// an extent count. No structure changed its size.
// 77: struct shm_vmap_desc ends with the dataplane's address of its first
// element and grew from 32 to 40 bytes, and with it struct lpm, struct
// value_table and struct rule_table. The mount of the owning item writes the
// address, and handlers read it there. The dataplane no longer exports a
// lookup of it, and every non-empty slice links to its item.
// lpm_resolve and rule_rows_resolve are gone. Handlers call lpm_root,
// value_table_rows, rule_table_rows, classify_net4_root_of and
// classify_net6_roots_of, which cannot fail. The item's commit handler must
// call lpm_check, value_table_check, rule_table_check, classify_net4_check or
// classify_net6_check on every table and tree the handlers read.
// value_rows_resolve, classify_net4_resolve and classify_net6_resolve stay for
// an owner that keeps a copy per context, and check what they store.
// 78: struct rule_table keeps its class map and its rows in one struct
// shm_vmap_desc, the v_dim cells of the map before the class_count * h_dim of
// the rows, where it kept the map in a struct vline of one block. Its
// class_count lies before the descriptor, and the table shrank from 88 to 64
// bytes. Readers still go through rule_table_rows and rule_table_check.
// 79: Plain devices pass packets directly to their pipelines. Device
// descriptors lose the packet callbacks and their contexts lose the
// back-references used only during those callbacks.
// 80: forward family roots are rule tables with tagged terminal decisions
// and compact continuation rows.
// 81: ACL transport class maps and TCP port rows use tagged tree
// decisions. The flags joint holds only unresolved TCP flag rows.
// The IPv6 ACL core shares destination decisions across workers.
// 82: Stage contexts keep only local counter handles. Each worker's
// counter registry holds the aggregation plan and retired totals.
// 83: L3B v2 changes session records, real bindings and packet metadata.
// Workers process object requests through the new dp_object handler and
// config_gen_ectx.pending_object. Reverse ownership uses an object link.
// 84: struct device_entry_ectx keeps the module calls of an entry with a
// single way through it, ahead of what the control plane keeps.
// 85: struct module_ectx and struct device_entry_ectx start with the fields
// that most calls and every scheduled packet read. Their sizes stay.
// 86: A device entry that is not queued is on a list only while it has a
// deadline. The scheduling code inlined into modules has to follow the
// same rule.
#define YANET_MODULE_ABI_VERSION 86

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

// The first context acquires the item. The last releases it after its
// context cleanup, including during refusal and shutdown.
//
// A commit returns zero or a negative errno and cleans up its own failure.
// Item state must be independent of the generation and worker. Hooks run
// on the dataplane side and must never acquire the configuration lock.
typedef int (*module_commit_handler)(struct dp_config *, struct cp_module *);
typedef void (*module_release_handler)(struct dp_config *, struct cp_module *);

// Each successful context commit is paired with cleanup before the item
// reference is dropped. A failing hook cleans up its own partial work.
typedef int (*module_commit_ectx_handler)(struct module_ectx *, struct cp_module *);
typedef void (*module_release_ectx_handler)(struct module_ectx *, struct cp_module *);

struct module {
	char name[MODULE_TYPE_LEN];
	module_handler handler;
	module_commit_handler commit_handler;
	module_release_handler release_handler;
	module_commit_ectx_handler commit_ectx_handler;
	module_release_ectx_handler release_ectx_handler;
	// Size of the module's private per-context buffer, zero when the
	// module needs none. The control plane allocates a zeroed buffer
	// of this size for every module execution context it builds.
	uint64_t prepared_size;
};

typedef struct module *(*module_load_handler)();
