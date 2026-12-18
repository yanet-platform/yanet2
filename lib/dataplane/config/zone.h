#pragma once

#include <pthread.h>
#include <stdbool.h>
#include <stdint.h>
#include <sys/types.h>

#include "lib/dataplane/device/device.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/object/object.h"

#include "lib/dataplane/time/clock.h"

#include "lib/dataplane/config/topology.h"

#include "lib/counters/counters.h"

struct cp_config;
struct cp_config_gen;
struct rte_mempool;

struct dp_module {
	char name[80];
	module_handler handler;
	module_commit_handler commit_handler;
	module_commit_ectx_handler commit_ectx_handler;
	// Size of the module's private per-context buffer, zero when the
	// module needs none; mirrors the loaded module's declaration.
	uint64_t prepared_size;
};

struct dp_device {
	char name[DEVICE_TYPE_LEN];
	device_handler input_handler;
	device_handler output_handler;
	device_commit_handler commit_handler;
};

/*
 * Dataplane-side descriptor for a loaded object type.
 *
 * Objects take no per-packet action, so there is no packet handler slot;
 * the execution-context commit handler and the prepared buffer size it
 * fills mirror the module slots of the same names.
 */
struct dp_object {
	char name[OBJECT_TYPE_LEN];
	object_commit_ectx_handler commit_ectx_handler;
	// Size of the object's private per-context buffer, zero when the
	// object needs none; mirrors the loaded object's declaration.
	uint64_t prepared_size;
};

// Per-DPDK-port counter registry and storage.
//
// Each physical port owns a distinct registry (xstat schema) and storage
// (values), so a port's counter lifecycle is independent of the others. All
// port storages are spawned directly from the dp_config memory context.
struct dp_port_counters {
	uint16_t port_id;
	char port_name[80];
	struct counter_registry registry;
	struct counter_storage *storage;
};

// One (device, queue) pair a worker polls and transmits on.
//
// The weight is the assignment's rx service: up to weight bursts in a
// worker round, always at least 1.
struct dp_worker_assignment {
	uint32_t device_id;
	uint32_t queue_id;
	uint32_t weight;
};

struct dp_worker {
	uint64_t idx;

	uint64_t gen;

	// Allows to get current worker time.
	//
	// Currently, we init it only once and never re-adjust it. The TSC
	// crystal drifts against real time by a small ppm-scale rate (see
	// tsc_clock docs), so the longer the worker runs without a fresh
	// tsc_clock_adjust call, the further current_time strays from real
	// time. It is not important for now and fix should be easy, but
	// need discuss.
	//
	// TODO: FIXME
	struct tsc_clock clock;

	// Current worker time in nanoseconds,
	// initialized on the start of the current
	// loop round.
	//
	// Also read by processes attached to this zone.
	uint64_t current_time;

	uint64_t *iterations;

	uint64_t *rx_count;
	uint64_t *rx_size;

	uint64_t *tx_count;
	uint64_t *tx_size;

	uint64_t *remote_rx_count;
	uint64_t *remote_tx_count;

	// Packets dropped because the local NIC TX burst could not accept them.
	uint64_t *local_tx_drops;
	// Packets dropped because the inter-worker data pipe was full or
	// absent.
	uint64_t *remote_tx_drops;
	// Packets dropped at ingress because the mbuf arrived chained, in
	// violation of the single-segment pipeline invariant.
	uint64_t *rx_chained_drops;
	// Total packets this worker itself freed rather than forwarding.
	//
	// Includes both transmit drops and the chained ingress drops above;
	// excludes packets lost below the worker, such as a receive-ring
	// overflow.
	uint64_t *disposed_count;

	// Packet source pool of the worker's first assignment.
	//
	// A worker with several assignments owns one pool per assignment; this
	// names the primary one, from which helper paths (unit-test packet
	// injection, packet cloning) allocate.
	struct rte_mempool *rx_mempool;

	uint64_t *rx_bursts;
	uint32_t core_id;
	uint32_t rx_burst_size;

	// The (device, queue) pairs this worker polls, in configuration
	// order.
	//
	// An offset pointer into the same zone, filled in before the worker
	// is appended to dp_config->workers, so a reader bounded by
	// worker_count only ever observes live assignments.
	uint32_t assignment_count;
	struct dp_worker_assignment *assignments;

	// Offset pointer to the execution context this worker runs,
	// taken from the generation most recently assigned to it.
	//
	// Written by the instance's config assigner with release ordering
	// whenever a new generation is published; read by the worker at
	// the start of every round with acquire ordering. NULL until the
	// first generation carrying execution contexts is assigned, which
	// keeps the worker on the pre-configuration drop path.
	struct config_gen_ectx *config_gen_ectx;
};

// Value written to dp_config.ready_magic by dp_config_mark_ready once the
// instance is fully initialised and cp_config has been released.
//
// The writer uses release ordering; readers use acquire ordering before
// attempting to attach, so observing this value guarantees the instance is
// ready and its cp_config lock is free.
//
// The value also versions the shared-memory layout: a process built
// against a different layout of the control-plane zone or the dataplane
// structures recognises a foreign magic and refuses the attach instead
// of misreading shifted fields.
//
// The high word is 0xDEAD10CC. YANET_MODULE_ABI_VERSION rides along in
// bits 16-31, so every ABI bump changes the magic, and the low 16 bits
// hold DP_CONFIG_READY_LAYOUT: bump that counter for a layout change the
// ABI asserts of plugin_abi_assert.h miss, such as a change to the
// control-plane zone alone.
#define DP_CONFIG_READY_LAYOUT 0x0016
#define DP_CONFIG_READY_MAGIC                                                  \
	(UINT64_C(0xDEAD10CC) << 32 |                                          \
	 (uint64_t)(YANET_MODULE_ABI_VERSION) << 16 |                          \
	 (uint64_t)(DP_CONFIG_READY_LAYOUT))

_Static_assert(
	YANET_MODULE_ABI_VERSION >= 0 && YANET_MODULE_ABI_VERSION <= 0xFFFF,
	"YANET_MODULE_ABI_VERSION no longer fits the ready magic's 16 bits"
);
_Static_assert(
	DP_CONFIG_READY_LAYOUT >= 0 && DP_CONFIG_READY_LAYOUT <= 0xFFFF,
	"DP_CONFIG_READY_LAYOUT no longer fits the ready magic's 16 bits"
);

struct dp_config {
	uint32_t instance_count;
	uint32_t instance_idx;

	/*
	 * Use it to attach workers
	 */
	uint32_t numa_idx;
	uint16_t packet_recirc_limit;

	uint64_t storage_size;

	struct block_allocator block_allocator;
	struct memory_context memory_context;

	pid_t config_lock;

	struct dp_topology dp_topology;

	uint64_t module_count;
	struct dp_module *dp_modules;

	uint64_t device_count;
	struct dp_device *dp_devices;

	uint64_t object_count;
	struct dp_object *dp_objects;

	struct cp_config *cp_config;

	// Both fields are filled in by dataplane_worker_init during dataplane
	// startup and stay unchanged afterwards.
	uint64_t worker_count;
	struct dp_worker **workers;

	struct counter_registry worker_counters;

	// Per-worker worker-counter storages.
	//
	// worker_counter_storages points to an array of
	// worker_counter_storage_count offset pointers, one single-instance
	// storage per worker.
	uint64_t worker_counter_storage_count;
	struct counter_storage **worker_counter_storages;

	uint64_t port_count;
	struct dp_port_counters *port_counters;

	// Commit-pass bookkeeping, mutated only under the process-wide
	// commit lock shared by every commit pass.
	//
	// The record stores the encoded generation sequence: 0 means
	// none, otherwise the generation number plus one. Generation
	// numbers advance monotonically per zone — a superseded
	// generation is freed only after every worker moved to its
	// successor, and a refused one is never recorded — so the record
	// names exactly one generation: the last the dataplane accepted.
	// The pointer below names the same generation. The next pass
	// skips the items it inherits from it. Both are written and read
	// only under the commit lock, by one process's assigner threads
	// or harness round driver. No reader in another process exists.
	uint64_t committed_gen_seq;
	struct cp_config_gen *committed_gen;

	// Selects the synchronous generation hand-off used by in-process
	// harnesses; production leaves it clear.
	//
	// Set once before the instance is marked ready, when no worker
	// threads exist and rounds run on caller threads: the generation
	// waiter then delivers contexts to the workers itself,
	// synchronously, under the round lock below.
	bool external_worker_rounds;

	// Storage of the harness round lock.
	//
	// pthread_mutex_t sizing differs between architectures, so the
	// lock lives in fixed-size storage to keep the shared-memory
	// layout architecture-independent. Only a harness that set
	// external_worker_rounds initializes and locks it.
	uint64_t external_round_lock_storage[6];

	// Written by dp_config_mark_ready with release ordering after the
	// dataplane releases cp_config and finishes initialising the instance.
	//
	// Readers check this with acquire ordering before attaching. Observing
	// the magic guarantees the instance is fully initialised and that
	// cp_config is not held, so an attacher will not block on the lock.
	// Keep this field at its existing offset so older readers report a
	// version mismatch immediately rather than waiting for readiness.
	uint64_t ready_magic;

	// Fault granularity of the backing shared-memory file in bytes.
	//
	// Published once backing storage is attached so control-plane builders
	// know the alignment required for multi-extent virtual mappings.
	uint64_t vmap_page_size;

	// Conservative per-instance admission bound on active multi-extent
	// virtual memory areas per generation.
	//
	// Computed from the kernel map limit minus baseline process mappings
	// and a growth margin, partitioned across all instances sharing the
	// process with twofold replacement headroom, or zero when the backing
	// page size exceeds the allocator's alignment guarantee.
	uint64_t vmap_vma_budget;
};

_Static_assert(
	offsetof(struct dp_config, ready_magic) == 1416,
	"struct dp_config.ready_magic offset must stay fixed for version checks"
);

// The harness round lock, reached through its fixed-size storage.
static inline pthread_mutex_t *
dp_config_external_round_lock(struct dp_config *dp_config) {
	return (pthread_mutex_t *)dp_config->external_round_lock_storage;
}

_Static_assert(
	sizeof(((struct dp_config *)NULL)->external_round_lock_storage) >=
		sizeof(pthread_mutex_t),
	"external_round_lock_storage no longer fits pthread_mutex_t"
);

/*
 * Returns dp_config of k-th instance from current.
 */
struct dp_config *
dp_config_nextk(struct dp_config *current, uint32_t k);

bool
dp_config_try_lock(struct dp_config *dp_config);

void
dp_config_lock(struct dp_config *dp_config);

bool
dp_config_unlock(struct dp_config *dp_config);

int
dp_config_lookup_module(
	struct dp_config *dp_config, const char *name, uint64_t *index
);

int
dp_config_lookup_device(
	struct dp_config *dp_config, const char *name, uint64_t *index
);

int
dp_config_lookup_object(
	struct dp_config *dp_config, const char *name, uint64_t *index
);

// Count of workers bound to device_id, across every instance.
//
// O(1), reading a count dp_topology_set_device_queue_counts publishes per
// device. Zero for an out-of-range device_id or one whose count was never
// set.
uint64_t
dp_config_device_worker_count(struct dp_config *dp_config, uint32_t device_id);

// Count of device_id's queues the RSS table spreads traffic over.
//
// O(1), reading a count dp_topology_set_device_queue_counts publishes
// per device. Zero for an out-of-range device_id or one whose count was
// never set.
uint64_t
dp_config_device_rss_queue_count(
	struct dp_config *dp_config, uint32_t device_id
);

// Prepares a generation for its workers, once per generation, or refuses
// it.
//
// Mounts the virtual mappings of the entities the generation adds within
// its mapping budget, runs the commit handlers of its new config items and
// the execution-context commit handlers of every worker's context, then
// retires the mappings of the entities it drops and records the commit.
// Returns 0, also for the generation committed last, or the negative
// errno of a refusal, which the generation's verdict describes. A refusal
// unmaps this pass's mappings and records nothing, so no worker switches
// to the generation and the previous one stays committed. Runs inside the
// dataplane address space, single-writer under a process-wide lock. An
// absent generation commits nothing.
int
dp_config_prepare_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
);

// Proposes a built generation to the dataplane and returns its verdict: 0
// once it is prepared for every worker, or the negative errno of a refusal
// the generation's verdict describes.
//
// The caller holds the control-plane config lock and publishes the
// generation only on acceptance, or else frees it. A dataplane with
// workers of its own prepares the generation on its assigner thread, and
// the call waits for that verdict with no timeout. A harness that runs
// worker rounds on request delivers the generation here instead.
int
dp_config_propose_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
);

// Prepares the generation a publisher proposed to the instance, if any,
// and answers the proposal through its verdict.
//
// Runs on the instance's assigner thread.
void
dp_config_prepare_proposal(struct dp_config *dp_config);

// Delivers a proposed generation to a harness that runs worker rounds on
// request: prepares it and, on acceptance, hands each worker its context,
// all under the round lock.
//
// Answers the proposal through the generation's verdict and returns 0 or
// the negative errno of the refusal, as a proposal to an assigner does.
int
dp_config_deliver_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
);

// Deliver each worker of dp_config the execution context built for it in
// config_gen.
//
// The contexts of a proposed generation are already prepared, so the pass
// only switches the workers' pointers. A generation published without a
// proposal, such as the dataplane's bootstrap generation, is prepared here
// and aborts the dataplane on refusal. A context of NULL is valid and
// returns the worker to the pre-configuration drop path. It is what
// generations without per-worker contexts assign.
void
dp_config_assign_worker_ectxs(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
);

// Waits for every worker of dp_config to hold the execution context of
// config_gen and to have acknowledged that generation.
//
// This is the grace period the publisher needs before it may reclaim the
// generation config_gen superseded. Blocks with no timeout, by design: an
// early return would let an owner reclaim memory an unacknowledged worker
// may still dereference.
void
dp_config_wait_for_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
);
