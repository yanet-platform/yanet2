#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "lib/dataplane/packet/packet.h"

struct block_allocator;
struct cp_module;
struct rte_mbuf;
struct timespec;
struct yanet_shm;
struct dataplane_ut;

// One worker's device and queue assignment, mirroring the per-worker rx/tx
// port binding the real dataplane sets up before entering its poll loop.
struct dataplane_ut_worker_spec {
	uint16_t device_id;
	uint16_t queue_id;
};

// Construction parameters for an in-process dataplane harness.
// worker_count must be >= 1.
//
// The four list pairs may be empty.
struct dataplane_ut_config {
	size_t cp_memory;
	size_t dp_memory;
	size_t worker_count;
	// Zero selects PACKET_RECIRC_LIMIT_DEFAULT.
	uint16_t packet_recirc_limit;

	const char *const *devices;
	size_t device_count;

	const char *const *modules;
	size_t module_count;

	// Directory scanned for .so plugins providing modules or object
	// types. NULL or empty loads only statically-linked built-ins.
	const char *plugin_dir;

	const char *const *devices_to_load;
	size_t devices_to_load_count;

	// Object type names to load; a repeated name loads once. May be empty.
	//
	// A type's constructor resolves from the main binary or from a plugin
	// in the plugin directory, so a plugin-provided type needs it set.
	const char *const *objects_to_load;
	size_t objects_to_load_count;

	// Optional per-worker device/queue assignment, one entry per worker.
	//
	// NULL reproduces the long-standing default: every worker is assigned
	// device id 0 with queue id equal to its index. When non-NULL, this
	// must point to exactly worker_count entries, and entry idx configures
	// worker idx.
	const struct dataplane_ut_worker_spec *workers;

	// Optional caller-owned storage of cp_memory + dp_memory bytes.
	//
	// NULL makes the harness allocate its own. Otherwise the harness lays
	// its storage out in this memory and neither zeroes nor frees it: the
	// caller hands it in zero-filled and aligned for the dataplane zone,
	// and keeps it alive until the harness is freed.
	void *storage;

	// Optional allocator of the pool's mbufs and of the packets the caller
	// builds itself, NULL for the heap.
	//
	// A packet of no pool is the caller's. The harness frees one into the
	// allocator once it is on a result the harness frees, so such a packet
	// has one mbuf per segment, each the start of an allocation of the mbuf
	// and its buffer; a packet the harness never frees may lie anywhere.
	struct block_allocator *packet_allocator;
};

// Construct an in-process dataplane harness.
//
// Returns the harness handle on success, or NULL if any allocation or
// loader step fails. The caller releases it with dataplane_ut_free.
struct dataplane_ut *
dataplane_ut_new(const struct dataplane_ut_config *cfg);

// Tear down a harness previously returned by dataplane_ut_new. NULL-safe.
void
dataplane_ut_free(struct dataplane_ut *ut);

// Return the shared-memory handle backing this harness.
//
// Suitable for passing to agent_attach. The handle is owned by the harness
// and lives until dataplane_ut_free; it must not be detached.
struct yanet_shm *
dataplane_ut_shm(struct dataplane_ut *ut);

// Install a wall-time value used by the next dataplane_ut_run call.
//
// Useful for driving time-sensitive module logic such as TTLs and NAT timeouts.
void
dataplane_ut_set_time_ns(struct dataplane_ut *ut, uint64_t ns);

// Read the currently installed wall-time value.
uint64_t
dataplane_ut_get_time_ns(struct dataplane_ut *ut);

// Allocate an mbuf from the harness mempool.
//
// Returns NULL on exhaustion. The caller frees with rte_pktmbuf_free.
struct rte_mbuf *
dataplane_ut_alloc_mbuf(struct dataplane_ut *ut);

// Build a parsed packet of a frame in an mbuf of the harness mempool.
//
// Returns 0 with *packet set, or -ENOMEM when the mempool is empty,
// -EMSGSIZE when the frame does not fit an mbuf and -EINVAL when it does
// not parse. The caller frees the packet's mbuf as a round result's.
int
dataplane_ut_frame_packet(
	struct dataplane_ut *ut,
	const uint8_t *frame,
	size_t len,
	struct packet **packet
);

// Result of one pipeline round. The caller owns the mbufs in both lists
// and must free them when done.
struct dataplane_ut_round_result {
	struct packet_list output;
	struct packet_list drop;
};

// Release all mbufs owned by a completed round result.
void
dataplane_ut_round_result_free(
	struct dataplane_ut *ut, struct dataplane_ut_round_result *result
);

// A chained mbuf refuses the entire list before parsing, with all verdicts
// zero. Otherwise each packet gets its own parse verdict.
//
// Returns how many parse and optionally writes one byte per packet, 1 for
// success and 0 for failure. Each packet holds nothing but its mbuf.
size_t
dataplane_ut_parse(const struct packet_list *list, uint8_t *verdicts);

// Return the number of mock-mempool mbufs currently owned by callers.
size_t
dataplane_ut_mempool_outstanding(struct dataplane_ut *ut);

// One call of the prepare probe's recording hook, as offsets of the
// harness storage, zero for none: the module context, its configuration
// and the prepared buffer it was handed.
struct dataplane_ut_probe_call {
	uint64_t module_ectx;
	uint64_t cp_module;
	uint64_t buffer;
};

// The calls the probe's log holds; a call past them is lost.
#define DATAPLANE_UT_PROBE_LOG_SIZE 64

// How the prepare probe patches a module type.
struct dataplane_ut_prepare_probe {
	// Size of the buffer each context of the type gets.
	uint64_t prepared_size;
	// Whether the hook logs its calls.
	bool record;
	// Positive errno the hook refuses with in the contexts of the
	// refusing worker, or zero for none.
	int refusal;
	uint64_t refusing_worker;
};

// Probe the per-context prepare pass of a loaded module type.
//
// Overrides the prepared buffer size and the execution-context commit hook
// the type's constructor declared: the hook becomes the probe's, or none
// when it neither records nor refuses. The generations prepared from then
// on give each context of the type a buffer of the size, every call of a
// recording hook is logged for the reader below, and a refusing hook
// refuses the generation in the contexts of its worker. Returns 0, or -1
// when the dataplane loaded no module type of the name or the process
// holds too many patches.
int
dataplane_ut_module_prepare_probe(
	struct dataplane_ut *ut,
	const char *module,
	const struct dataplane_ut_prepare_probe *probe
);

// Copy the logged calls of the prepare probe in this harness, in call
// order, into calls.
//
// Returns how many were logged, or -1 when the log lost a call or holds
// more than capacity.
int
dataplane_ut_probe_calls(
	struct dataplane_ut *ut,
	struct dataplane_ut_probe_call *calls,
	size_t capacity
);

// Run the assignment pass of the published generation again, under the
// round lock, as its delivery ran it, with the generation pinned.
//
// Returns 0, or -1 when no generation is published.
int
dataplane_ut_reassign(struct dataplane_ut *ut);

// Run one pipeline round on worker_idx with parsed input.
//
// input is drained to empty on return; result->output and result->drop
// hold the post-pipeline packets, whose mbuf ownership transfers to the caller.
// Returns -EINVAL for a chained mbuf, freeing the whole input and leaving
// both results empty without advancing the worker. Otherwise returns 0,
// including when an out-of-range worker_idx sends all input to drop.
//
// The harness is single-threaded with one pairing: an install
// running concurrently with a round serializes with it on the harness
// round lock. Every other concurrent pairing on the same handle races
// on dp_worker state and the shared mempool. Use the paired operation
// for two workers.
int
dataplane_ut_run(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result
);

// Run a round with a count-prefixed sequence of boot times in milliseconds.
// UINT64_MAX and missing samples fail the clock read. Return the round
// status and report the read count even on refusal.
int
dataplane_ut_run_timed(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result,
	const uint64_t *script,
	uint64_t *reads
);

// Pause at the first instrumented point without reading a clock.
#define DATAPLANE_UT_CHECKPOINT UINT32_MAX

void
dataplane_ut_checkpoint(void);

// A gate selects a checkpoint or a one-based boot-clock read.
// A zero second gate runs worker 1 entirely inside worker 0's stop.
// On failure the caller still owns both remaining inputs and results.
struct dataplane_ut_lane {
	struct packet_list input;
	struct dataplane_ut_round_result result;
	const uint64_t *script;
	uint64_t gate;
	uint64_t reads;
};

// With a zero second gate, an optional pause runs after worker 1 finishes.
// It returns zero or a positive errno and shares the monotonic deadline.
int
dataplane_ut_run_pair(
	struct dataplane_ut *ut,
	uint16_t device,
	struct dataplane_ut_lane lanes[2],
	int (*pause)(const struct timespec *)
);

// Report whether this dataplane build is suitable for benchmarking:
// compiled with optimizations enabled and neither AddressSanitizer nor a
// Meson-selected sanitizer enabled.
//
// The Go harness warns when this returns 0 because the benchmark is not
// representative for that build.
int
dataplane_ut_build_optimized(void);

// What a benchmark run puts back into every packet before each round.
//
// The values combine with a bitwise or. A handler that prepends or strips a
// header also overwrites bytes of the frame, so its run takes both.
enum dataplane_ut_reset {
	// The bytes of the frame, for handlers that rewrite them in place.
	DATAPLANE_UT_RESET_PAYLOAD = 1 << 0,
	// The data offset and the lengths of the first segment, for handlers
	// that prepend or strip headers.
	DATAPLANE_UT_RESET_GEOMETRY = 1 << 1,
};

struct dataplane_ut_batch;

struct dataplane_ut_batch *
dataplane_ut_batch_new(size_t count, int reset);

void
dataplane_ut_batch_free(struct dataplane_ut_batch *batch);

// Lend a complete list to an empty batch. A chained mbuf returns -EINVAL.
// The list's links remain intact on failure. Until the batch is freed,
// the caller must not change mbuf geometry or segment links, even between
// calls to dataplane_ut_batch_run.
int
dataplane_ut_batch_add_list(
	struct dataplane_ut_batch *batch, const struct packet_list *input
);

// With payload reset, snapshot the current bytes once per call, including
// callback edits, and restore them after each round. Discard the batch on
// a geometry error.
int
dataplane_ut_batch_run(
	struct dataplane_ut *ut,
	struct dataplane_ut_batch *batch,
	size_t worker,
	const uint16_t *device_ids,
	uint64_t rounds
);

// Run the worker repeatedly on the caller's packet list. Zero rounds are
// a no-op, even for chained input. Each round restores the original metadata
// and links after reclaiming any newly emitted packets.
//
// Mbuf geometry is validated after every round, after any requested
// restoration. The payload reset also snapshots and restores
// each packet's bytes, so modules that rewrite headers in place (for example
// route decrementing TTL) see fresh input each round. The geometry reset puts
// back the data offset and the lengths of the first segment, so modules that
// prepend or strip headers see it too. A handler that changes the segment
// chain or another segment is unsupported.
//
// Returns 0 on success, -ENOMEM when a snapshot cannot be allocated, and
// -EINVAL for a chained input or when a handler changes mbuf geometry that
// the run does not put back. Failures before dispatch leave input intact;
// every other return leaves it rebuilt from the fixed packet set.
//
// Handlers must not free or replicate the fixed packet set. Any newly emitted
// packet is reclaimed from the discarded per-round result before the next
// round, but a freed snapshot packet cannot be restored.
int
dataplane_ut_run_rounds(
	struct dataplane_ut *ut,
	size_t worker,
	const uint16_t *device_ids,
	struct packet_list *input,
	uint64_t rounds,
	int reset
);

// Install one named empty pipeline, forcing a generation switch.
//
// Returns 0 on success. The switch runs synchronously under the harness
// round lock, so on return every worker's context field holds the newly
// published generation's context; acknowledgements advance only as
// rounds run.
int
dataplane_ut_install_empty_pipeline(struct dataplane_ut *ut, const char *name);

// Hold the harness round lock.
//
// The lock a round holds across every context dereference; a caller
// holding it proves that a concurrent install waits for the in-flight
// round instead of retiring its contexts. Every acquire must pair
// with exactly one release.
void
dataplane_ut_round_lock_acquire(struct dataplane_ut *ut);

// Release the harness round lock taken by the acquire above.
void
dataplane_ut_round_lock_release(struct dataplane_ut *ut);

// Resolved value of the worker's assigned context field, 0 when the
// worker index is out of range or no context is assigned.
uintptr_t
dataplane_ut_worker_ectx(struct dataplane_ut *ut, size_t worker_idx);

// Resolved per-worker context of the currently published generation,
// with the same conventions as the worker field reader above.
uintptr_t
dataplane_ut_published_ectx(struct dataplane_ut *ut, size_t worker_idx);

// The generation number the worker last acknowledged, 0 when the worker
// index is out of range.
uint64_t
dataplane_ut_worker_gen(struct dataplane_ut *ut, size_t worker_idx);

// Generation number of the currently published generation, 0 when no
// generation is published.
uint64_t
dataplane_ut_published_gen(struct dataplane_ut *ut);
