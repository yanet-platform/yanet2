#pragma once

#include <stddef.h>
#include <stdint.h>

#include "lib/dataplane/packet/packet.h"

struct block_allocator;
struct cp_module;
struct rte_mbuf;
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

// Take count mbufs from the harness mempool, all or none.
//
// Returns 0, or -ENOMEM when the mempool has fewer. The caller frees them
// with rte_pktmbuf_free.
int
dataplane_ut_alloc_mbufs(
	struct dataplane_ut *ut, struct rte_mbuf **mbufs, unsigned count
);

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

// Copy the bytes of every segment of a packet into dst and return how many
// its segments hold.
//
// Nothing is copied to a NULL dst or when they hold more than size bytes,
// so a NULL dst asks for the length.
size_t
dataplane_ut_packet_copy(
	const struct packet *packet, uint8_t *dst, size_t size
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

// Parse every packet of the list, as a worker receiving it does, and set
// one verdict byte per packet: 1 when it parses, 0 when it does not.
//
// Returns how many parse. Each packet holds nothing but its mbuf.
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

// Probe the per-context prepare pass of a loaded module type.
//
// Overrides the prepared buffer size and the execution-context commit hook
// the type's constructor declared: the hook becomes a recording one, or
// none when record is zero. The generations published from then on give
// each context of the type a buffer of the size, and every call of the
// recording hook is logged for the reader below. Returns 0, or -1 when the
// dataplane loaded no module type of the name.
int
dataplane_ut_module_prepare_probe(
	struct dataplane_ut *ut,
	const char *module,
	uint64_t prepared_size,
	int record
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

// Run one pipeline round on worker_idx with the given input.
//
// input is drained to empty on return; result->output and result->drop
// hold the post-pipeline packets, whose mbuf ownership transfers to the caller.
//
// The harness is single-threaded with one pairing: an install
// running concurrently with a round serializes with it on the harness
// round lock. Every other concurrent pairing on the same handle races
// on dp_worker state and the shared mempool.
void
dataplane_ut_run(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result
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

// Register one packet in seed order, replacing any previous next link.
// Each descriptor must be unique and exclusively lent until batch disposal.
int
dataplane_ut_batch_add(struct dataplane_ut_batch *batch, struct packet *packet);

// Lend a complete list to an empty batch. Its links remain intact on failure.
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

// Run the worker repeatedly on the caller's packet list. Each round restores
// the original metadata and links after reclaiming any newly emitted packets.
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
// -EINVAL when a handler changes mbuf geometry that the run does not put
// back. Allocation failures leave input intact; every other return leaves it
// rebuilt from the fixed packet set.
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

// Bytes of headers a handler can still prepend to the packet.
uint16_t
dataplane_ut_headroom(const struct packet *packet);

// Leave the first count packets of the list less room for prepended headers.
//
// A packet enters a real pipeline with the default headroom and loses it to
// every header prepended on the way. Each frame is moved towards the start of
// its buffer until headroom[i] bytes can still be prepended to the i-th
// packet, so a test can show what a module does when its header no longer
// fits.
//
// Returns 0 on success and -EINVAL, changing nothing, when the list holds
// fewer packets than count or a packet has less headroom than asked.
int
dataplane_ut_limit_headroom(
	struct packet_list *list, const uint16_t *headroom, size_t count
);

// Bytes a handler can still append to the first segment of the packet.
uint16_t
dataplane_ut_tailroom(const struct packet *packet);

// Bytes of the allocation that hold nothing behind the first segment's buffer
// of a packet just built from segments: zero when the buffer ends where the
// allocation does.
//
// Only such a packet may be read: its mbuf starts an allocation, which no mbuf
// of the pool does, and the allocator is asked for the size of the block.
// Exact under AddressSanitizer, which sizes an allocation as asked; the libc
// allocator rounds the size up, and so many bytes more are reported here.
uint16_t
dataplane_ut_buffer_slack(const struct packet *packet);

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
