#pragma once

// The protocol between the native control plane's tests and the dataplane
// test helper: the one definition of its records.
//
// The client and the helper share one storage file and talk through a
// channel at its end: the client writes a request and bumps the request
// sequence, the helper answers with a report and bumps the reply sequence,
// each waking the other on a futex. Every address a request or a report
// carries is the helper's, so the helper hands it to the harness as it is
// and the client translates it with the base the helper published.
//
// The Go client reads these records through views shmgen generates from
// this header, so both ends agree on every byte. The protocol's version is
// a hash of that generated views file, every size, offset and value in it,
// which the build writes for both ends: it changes only when the generated
// layout does.

#include <stdint.h>

#include "lib/dataplane_ut/parallel.h"
#include "lib/dataplane_ut/profile.h"

// The descriptor of the storage the helper inherits from the client.
//
// The storage holds the dataplane zone, the control-plane zone, the packet
// zone, a block allocator followed by its arena, from which the client
// builds packets and the harness's pool takes its mbufs, then the scratch
// arena the client stages each request's arrays in, the helper's sparse
// benchmark arena and the channel at the storage's end.
enum dataplane_helper_fd {
	dataplane_helper_storage_FD = 3,
};

// The bit of the reply sequence the client sets when the helper exits.
enum dataplane_helper_bits {
	dataplane_helper_closed = 1u << 31,
};

// Sparse byte budget, including DPDK headers and padding. A 64K batch
// of standard RX slots already exceeds one GiB at the default size.
#define DATAPLANE_HELPER_BATCH_MEMORY (1u << 31)

// The requests the helper answers and the words of the request each one
// reads.
enum dataplane_helper_request_op {
	// Free the harness and end the helper.
	dataplane_helper_op_quit,
	// Create the harness of the configuration at the address.
	dataplane_helper_op_start,
	// Prepare the generation at the address and, once accepted, hand it
	// to the workers. A refusal is the negative errno status.
	dataplane_helper_op_deliver,
	// Run the published generation's assignment pass again.
	dataplane_helper_op_reassign,
	// Set the time of the next rounds to the value, in nanoseconds.
	dataplane_helper_op_time,
	// Probe the prepare pass of the module type named at the address: a
	// buffer as long as the value, recorded when the flags are nonzero,
	// refused with the count as a positive errno, unless zero, in the
	// contexts of the worker.
	dataplane_helper_op_probe_prepare,
	// Copy at most the count of recorded prepare calls to the address.
	dataplane_helper_op_prepare_calls,
	// Limit the pool's additional mbufs to the value, minus one for none.
	dataplane_helper_op_allocation_budget,
	// Nothing: the report carries the pool's outstanding mbufs.
	dataplane_helper_op_pool_count,
	// Write one parse verdict byte per packet at the address. A chained
	// mbuf skips parsing the whole list and leaves all verdicts zero.
	dataplane_helper_op_parse,
	// Run a round of the worker on the count of packets received on the
	// devices at the address, and hold its result.
	//
	// The packets are the frames of the table at the frames address, each
	// built in an mbuf of the pool, or else the list from the first to the
	// last packet, parsed here unless the flags are nonzero. A frame or a
	// packet that cannot enter the round refuses it, its packets freed.
	// An optional value points to CLOCK_BOOTTIME samples in milliseconds,
	// prefixed by their count. The report returns the number of reads.
	dataplane_helper_op_round,
	// Open a round of the worker without polling its entries.
	dataplane_helper_op_begin_round,
	// Run the device's entry on the worker, the output one when the value
	// is nonzero, on the list from the first to the last packet, parsed
	// here, the packets marked with the flags, and hold its result.
	dataplane_helper_op_stage,
	// Free the held result.
	dataplane_helper_op_release,
	// Free the packets of the list from the first to the last packet.
	dataplane_helper_op_free,
	// Scratch starts with the frame table followed by the device IDs.
	// Reserve by length and return writable addresses in the table.
	dataplane_helper_op_bench_reserve,
	// Parse the seeds and split the batch into worker calls.
	//
	// The requested count caps each burst. Zero keeps each stream in
	// one call per pass. The time step precedes every worker call.
	// The flags select the reset policy. A parse failure reports the
	// first refused packet's one-based position.
	dataplane_helper_op_bench_prepare,
	// Time the requested number of complete passes on worker zero.
	dataplane_helper_op_bench_run,
	// Free the reserved inputs and any snapshots the batch holds.
	dataplane_helper_op_bench_release,
	// Reserve 19 and 20: older helpers freed unstarted inputs without
	// distinguishing them from dispatched inputs.
	//
	// Address holds two single-packet requests for parsing here. Each
	// flags word selects a clock read and value points to the script.
	// The outer value points to two reports held until one release.
	// Nonzero outer flags request a pause after worker 1 completes.
	// A reply value of one requires a resume request for the final report.
	dataplane_helper_op_round_pair = 21,
	dataplane_helper_op_resume_pair,
	// Time the passes as for a benchmark run, writing a profile followed
	// by count module records at the start of scratch.
	dataplane_helper_op_bench_profile,
	// Split the batch across count streams in scratch.
	//
	// Value gives passes per worker. Nonzero flags enable burst
	// timing. Each stream receives its own timing results in scratch.
	dataplane_helper_op_bench_parallel,
};

// A request: its operation, then the arguments the operation reads.
struct dataplane_helper_request {
	uint64_t op;
	uint64_t worker;
	uint64_t device;
	uint64_t flags;
	uint64_t value;
	uint64_t address;
	uint64_t count;
	uint64_t first;
	uint64_t last;
	uint64_t frames;
	uint64_t burst_time_step_ns;
};

// A frame of a round's frame table: the address and length of its bytes.
struct dataplane_helper_frame {
	uint64_t data;
	uint64_t length;
};

// The helper's answer to a request.
struct dataplane_helper_report {
	// Zero, or the negative errno the request failed with.
	// A lane reports -ECANCELED if the helper freed its unstarted input.
	int64_t status;
	// The parse verdicts accepted, prepare calls copied or nanoseconds
	// the serial benchmark rounds took.
	uint64_t value;
	// The pool's mbufs outstanding after the request.
	uint64_t outstanding;
	// The first packets of the held result's output and drop lists.
	uint64_t output;
	uint64_t drop;
};

// The channel at the end of the storage, 64-byte aligned.
//
// The helper publishes its version, the address it maps the storage at and
// whether its dataplane is built for timing, then sets the reply sequence
// to 1. The client then publishes each request with the next sequence from
// 2 on, and the helper answers it with the same sequence.
struct dataplane_helper_channel {
	uint64_t version;
	uint64_t base;
	uint64_t optimized;
	// Fit the report in the startup cache line so a larger request
	// does not move the handshake words before the version check.
	struct dataplane_helper_report report;
	_Alignas(64) uint32_t request_sequence;
	_Alignas(64) uint32_t reply_sequence;
	struct dataplane_helper_request request;
};
