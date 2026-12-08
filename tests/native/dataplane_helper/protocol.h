#pragma once

// The protocol between the native control plane's tests and the dataplane
// test helper: the one definition of its shared records.
//
// The Go client reads these records through views shmgen generates from
// this header, so both ends agree on every byte. A change of any record,
// value or command's bodies bumps the protocol version. Every pointer is
// relative to its own field, as every pointer YANET keeps in shared memory.

#include <stdbool.h>
#include <stdint.h>

// The protocol version both ends check at startup.
enum dataplane_helper_version {
	dataplane_helper_protocol_version = 7,
};

// The descriptors the helper inherits from the client.
//
// The storage holds the dataplane zone, then the control-plane zone. The
// mailbox carries requests and replies, the frames file the rooms of a
// rewriting benchmark. The helper holds the only write end of its lifetime
// pipe and the client the only write end of its own, so each end sees the
// other's exit as the end of a pipe.
enum dataplane_helper_fd {
	dataplane_helper_storage_FD = 3,
	dataplane_helper_mailbox_FD = 4,
	dataplane_helper_frames_FD = 5,
	dataplane_helper_helper_lifetime_FD = 6,
	dataplane_helper_client_lifetime_FD = 7,
};

// The bits of a doorbell word: a sequence number, a flag set when its peer
// exits and a flag a waiter sets before it sleeps on the word.
enum dataplane_helper_bits {
	dataplane_helper_doorbell_sequence = (1u << 30) - 1,
	dataplane_helper_doorbell_closed = 1u << 30,
	dataplane_helper_doorbell_sleeper = 1u << 31,
};

// The requests the helper answers, one byte on the wire.
enum __attribute__((packed)) dataplane_helper_op {
	dataplane_helper_op_start,
	dataplane_helper_op_deliver,
	dataplane_helper_op_round,
	dataplane_helper_op_time,
	dataplane_helper_op_quit,
	dataplane_helper_op_probe_prepare,
	dataplane_helper_op_prepare_calls,
	dataplane_helper_op_reassign,
	dataplane_helper_op_stage,
	dataplane_helper_op_segmented_round,
	dataplane_helper_op_packet_round,
	dataplane_helper_op_begin_round,
	dataplane_helper_op_open_stage,
	dataplane_helper_op_allocation_budget,
	dataplane_helper_op_pool_count,
	dataplane_helper_op_bench,
	dataplane_helper_op_bench_reserve,
	dataplane_helper_op_bench_prepare,
	dataplane_helper_op_bench_release,
	dataplane_helper_op_inspect_mark,
	// A round on the prepared benchmark batch, which has no message; only
	// its refusal is one.
	dataplane_helper_op_rewritten_round,
	dataplane_helper_op_parse_frames,
};

// What the helper's last reply left: a message, or the elapsed time of an
// inline round in the mailbox itself.
enum __attribute__((packed)) dataplane_helper_reply_kind {
	dataplane_helper_reply_record = 1,
	dataplane_helper_reply_elapsed = 2,
};

// One word one end publishes and the other waits on.
//
// The mailbox puts the request and the reply doorbells on separate lines;
// each shares its line with the fields its writer sets beside it.
struct dataplane_helper_doorbell {
	uint32_t word;
};

// The first page of the mailbox, which never moves; the message after it
// may grow between handoffs.
//
// The client rings the request doorbell and the helper answers on the
// reply doorbell with the same sequence. The writer of a message sets its
// size; the helper writes its version on the reply's line, the client its
// own beside the size. An inline round has no message: the client sets
// its flag, and the helper answers with the elapsed time.
struct dataplane_helper_mailbox {
	struct dataplane_helper_doorbell request;
	bool inline_round;
	_Alignas(64) struct dataplane_helper_doorbell reply;
	enum dataplane_helper_reply_kind reply_kind;
	int64_t elapsed;
	int64_t helper_version;
	_Alignas(64) uint64_t size;
	int64_t client_version;
};

// The slices of a message: a relative pointer to the first element and the
// number of elements.
struct dataplane_helper_bytes {
	uint8_t *data;
	uint64_t count;
};

struct dataplane_helper_frames {
	struct dataplane_helper_bytes *data;
	uint64_t count;
};

struct dataplane_helper_segments {
	struct dataplane_helper_frames *data;
	uint64_t count;
};

struct dataplane_helper_u16s {
	uint16_t *data;
	uint64_t count;
};

struct dataplane_helper_u32s {
	uint32_t *data;
	uint64_t count;
};

struct dataplane_helper_u64s {
	uint64_t *data;
	uint64_t count;
};

// A run of storage bytes from an offset of the storage.
struct dataplane_helper_range {
	uint64_t offset;
	uint64_t size;
};

struct dataplane_helper_ranges {
	struct dataplane_helper_range *data;
	uint64_t count;
};

// The device queue a worker polls.
struct dataplane_helper_assignment {
	uint16_t device_id;
	uint16_t queue_id;
};

struct dataplane_helper_assignments {
	struct dataplane_helper_assignment *data;
	uint64_t count;
};

// The head mbuf of a packet before its disposal.
struct dataplane_helper_packet_descriptor {
	uint16_t network_offset;
	uint16_t transport_offset;
	uint16_t recirc_remaining;
	uint16_t headroom;
	uint16_t tailroom;
};

struct dataplane_helper_packet_descriptors {
	struct dataplane_helper_packet_descriptor *data;
	uint64_t count;
};

// One call of the prepare probe's recording hook: the module context, its
// configuration and the prepared buffer, as storage offsets.
struct dataplane_helper_prepare_call {
	uint64_t module_ectx;
	uint64_t module;
	uint64_t buffer;
};

struct dataplane_helper_prepare_calls {
	struct dataplane_helper_prepare_call *data;
	uint64_t count;
};

// The header of every message, followed by its command's fixed body and
// then the elements its slices reference.
//
// A refusal carries its text and, when known, its errno; a request carries
// neither. The marks are the runs of the control-plane zone the client's
// sanitizer holds unaddressable.
struct dataplane_helper_message {
	enum dataplane_helper_op op;
	bool reply;
	bool refused;
	struct dataplane_helper_bytes error_text;
	uint64_t error_number;
	struct dataplane_helper_ranges marks;
};

// The storage and topology the start request asks for.
struct dataplane_helper_startup {
	int64_t workers;
	uint64_t cp_memory;
	uint64_t dp_memory;
	uint16_t packet_recirc_limit;
	bool reclaim_lost_packets;
	struct dataplane_helper_frames devices;
	struct dataplane_helper_frames modules;
	struct dataplane_helper_frames device_types;
	struct dataplane_helper_frames object_types;
	struct dataplane_helper_bytes plugin_dir;
	struct dataplane_helper_bytes fault;
	struct dataplane_helper_assignments assignments;
};

// A worker invocation on contiguous or segmented frames.
struct dataplane_helper_packets {
	int64_t worker;
	uint16_t device;
	uint16_t packet_flags;
	bool egress;
	bool exact_tailroom;
	struct dataplane_helper_frames input;
	struct dataplane_helper_segments segments;
	struct dataplane_helper_u32s hashes;
	struct dataplane_helper_u16s tailroom;
	struct dataplane_helper_u16s headroom;
};

// The inputs and restoration settings of a benchmark.
struct dataplane_helper_benchmark {
	uint64_t rounds;
	uint64_t mark_capacity;
	bool reset_payload;
	bool reset_geometry;
	struct dataplane_helper_u16s device_ids;
	struct dataplane_helper_u16s lengths;
	struct dataplane_helper_frames input;
};

// The seeds' offsets in the frames file and the end of its packet slots.
struct dataplane_helper_frame_locations {
	struct dataplane_helper_u64s offsets;
	uint64_t mark_offset;
};

// The output and drop lists of a round and what was seen of their packets.
struct dataplane_helper_round_output {
	uint64_t outstanding_mbufs;
	uint64_t held_mbufs;
	struct dataplane_helper_frames output;
	struct dataplane_helper_frames drop;
	struct dataplane_helper_u16s output_flags;
	struct dataplane_helper_u16s input_slack;
	struct dataplane_helper_packet_descriptors output_descriptors;
	struct dataplane_helper_packet_descriptors drop_descriptors;
};

// The prepare hook to probe and its optional recording buffer.
struct dataplane_helper_probe {
	struct dataplane_helper_bytes module;
	uint64_t prepared_size;
	bool record;
};

// The size of each command's fixed request and reply bodies.
enum dataplane_helper_body_size {
	dataplane_helper_start_input_size =
		sizeof(struct dataplane_helper_startup),
	dataplane_helper_start_output_size = sizeof(bool),
	dataplane_helper_deliver_input_size = sizeof(uint64_t),
	dataplane_helper_deliver_output_size = 0,
	dataplane_helper_round_input_size =
		sizeof(struct dataplane_helper_packets),
	dataplane_helper_round_output_size =
		sizeof(struct dataplane_helper_round_output),
	dataplane_helper_time_input_size = sizeof(int64_t),
	dataplane_helper_time_output_size = 0,
	dataplane_helper_quit_input_size = 0,
	dataplane_helper_quit_output_size = 0,
	dataplane_helper_probe_prepare_input_size =
		sizeof(struct dataplane_helper_probe),
	dataplane_helper_probe_prepare_output_size = 0,
	dataplane_helper_prepare_calls_input_size = 0,
	dataplane_helper_prepare_calls_output_size =
		sizeof(struct dataplane_helper_prepare_calls),
	dataplane_helper_reassign_input_size = 0,
	dataplane_helper_reassign_output_size = 0,
	dataplane_helper_stage_input_size =
		sizeof(struct dataplane_helper_packets),
	dataplane_helper_stage_output_size =
		sizeof(struct dataplane_helper_round_output),
	dataplane_helper_segmented_round_input_size =
		sizeof(struct dataplane_helper_packets),
	dataplane_helper_segmented_round_output_size =
		sizeof(struct dataplane_helper_round_output),
	dataplane_helper_packet_round_input_size =
		sizeof(struct dataplane_helper_packets),
	dataplane_helper_packet_round_output_size =
		sizeof(struct dataplane_helper_round_output),
	dataplane_helper_begin_round_input_size = sizeof(int64_t),
	dataplane_helper_begin_round_output_size = 0,
	dataplane_helper_open_stage_input_size =
		sizeof(struct dataplane_helper_packets),
	dataplane_helper_open_stage_output_size =
		sizeof(struct dataplane_helper_round_output),
	dataplane_helper_allocation_budget_input_size = sizeof(int64_t),
	dataplane_helper_allocation_budget_output_size = 0,
	dataplane_helper_pool_count_input_size = 0,
	dataplane_helper_pool_count_output_size = sizeof(uint64_t),
	dataplane_helper_bench_input_size =
		sizeof(struct dataplane_helper_benchmark),
	dataplane_helper_bench_output_size = sizeof(int64_t),
	dataplane_helper_bench_reserve_input_size =
		sizeof(struct dataplane_helper_benchmark),
	dataplane_helper_bench_reserve_output_size =
		sizeof(struct dataplane_helper_frame_locations),
	dataplane_helper_bench_prepare_input_size = 0,
	dataplane_helper_bench_prepare_output_size = 0,
	dataplane_helper_bench_release_input_size = 0,
	dataplane_helper_bench_release_output_size = 0,
	dataplane_helper_inspect_mark_input_size = sizeof(uint64_t),
	dataplane_helper_inspect_mark_output_size = sizeof(bool),
	dataplane_helper_parse_frames_input_size =
		sizeof(struct dataplane_helper_frames),
	dataplane_helper_parse_frames_output_size =
		sizeof(struct dataplane_helper_bytes),
};
