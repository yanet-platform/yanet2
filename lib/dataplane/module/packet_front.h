#pragma once

#include "lib/dataplane/packet/packet.h"

/*
 * Packets processed by a pipeline stage. A module reads incoming packets
 * from the input list and writes results to the output or drop list.
 *
 * input is the stage entry list and output the emission list. The entry
 * push (packet_front_input) sets the input counters directly — the only
 * switch is the inter-module handoff turning module N's output into
 * module N+1's input.
 */
struct packet_front {
	struct packet_list input;
	struct packet_list output;
	struct packet_list drop;

	uint64_t pending_input_count;
	uint64_t pending_input_bytes;

	uint64_t pending_output_count;
	uint64_t pending_output_bytes;

	uint64_t input_count;
	uint64_t input_bytes;

	uint64_t output_count;
	uint64_t output_bytes;

	uint64_t drop_count;
	uint64_t drop_bytes;
};

// What a stage is entered by while it does not run: a list of packets and
// its packet and byte totals.
//
// A device entry a module routes to, and the pipeline or chain a hash demux
// selects, hold their arrivals here. The stage moves the list onto a packet
// front of its own when it runs, onto the side of it that its consumer
// reads, so a run never mixes its results with what arrives meanwhile, and
// nothing but the arrivals is ever stored.
struct packet_inbox {
	struct packet_list input;
	uint64_t input_count;
	uint64_t input_bytes;
};

static inline void
packet_front_init(struct packet_front *packet_front) {
	packet_list_init(&packet_front->input);
	packet_list_init(&packet_front->output);
	packet_list_init(&packet_front->drop);

	packet_front->pending_input_count = 0;
	packet_front->pending_input_bytes = 0;
	packet_front->pending_output_count = 0;
	packet_front->pending_output_bytes = 0;
	packet_front->input_count = 0;
	packet_front->input_bytes = 0;
	packet_front->output_count = 0;
	packet_front->output_bytes = 0;
	packet_front->drop_count = 0;
	packet_front->drop_bytes = 0;
}

// Resets a fully-drained front to a clean reusable state.
//
// Only valid on a front whose input and output lists have already been
// drained to empty by a completed worker round. Resets the spent drop
// list (its mbufs were already freed by the caller, so only the head needs
// resetting) and the stale pending/drop accumulator counters, so the front
// can be handed to the next round without a full packet_front_init.
static inline void
packet_front_recycle(struct packet_front *packet_front) {
	packet_list_init(&packet_front->drop);

	packet_front->drop_count = 0;
	packet_front->drop_bytes = 0;
	packet_front->pending_input_count = 0;
	packet_front->pending_input_bytes = 0;
	packet_front->pending_output_count = 0;
	packet_front->pending_output_bytes = 0;
}

// Move the whole output and drop lists from src into dst, transferring the
// counters.
//
// Pending packets are routed straight to their target device's schedule, so
// src never holds pending lists; only the pending tallies are folded into
// dst so per-level accounting still attributes them to the right entry.
//
// The move empties the lists of src and leaves its totals as they were:
// every caller merges a front of its own call and reads it no more.
static inline void
packet_front_merge(struct packet_front *dst, struct packet_front *src) {
	packet_list_concat(&dst->output, &src->output);
	packet_list_concat(&dst->drop, &src->drop);

	dst->pending_input_count += src->pending_input_count;
	dst->pending_input_bytes += src->pending_input_bytes;
	dst->pending_output_count += src->pending_output_count;
	dst->pending_output_bytes += src->pending_output_bytes;
	dst->output_count += src->output_count;
	dst->output_bytes += src->output_bytes;
	dst->drop_count += src->drop_count;
	dst->drop_bytes += src->drop_bytes;
}

static inline void
packet_front_input(struct packet_front *packet_front, struct packet *packet) {
	packet_list_add(&packet_front->input, packet);
	packet_front->input_count += 1;
	packet_front->input_bytes += packet->data_len;
}

static inline void
packet_front_output(struct packet_front *packet_front, struct packet *packet) {
	packet_list_add(&packet_front->output, packet);
	packet_front->output_count += 1;
	packet_front->output_bytes += packet->data_len;
}

static inline void
packet_front_drop(struct packet_front *packet_front, struct packet *packet) {
	packet_list_add(&packet_front->drop, packet);
	packet_front->drop_count += 1;
	packet_front->drop_bytes += packet->data_len;
}

/*
 * Appends a run of consecutive packets to one of the lists and counts
 * it as the per-packet entry does: the run moves in one step, and the
 * byte total sums the cached lengths.
 *
 * The packets sit in an array in list order, linked one to the next,
 * and belong to no list yet.
 */
static inline void
packet_front_input_run(
	struct packet_front *packet_front,
	struct packet **packets,
	uint32_t count
) {
	packet_list_add_run(&packet_front->input, packets, count);
	packet_front->input_count += count;
	packet_front->input_bytes += packet_run_bytes(packets, count);
}

static inline void
packet_front_output_run(
	struct packet_front *packet_front,
	struct packet **packets,
	uint32_t count
) {
	packet_list_add_run(&packet_front->output, packets, count);
	packet_front->output_count += count;
	packet_front->output_bytes += packet_run_bytes(packets, count);
}

static inline void
packet_front_drop_run(
	struct packet_front *packet_front,
	struct packet **packets,
	uint32_t count
) {
	packet_list_add_run(&packet_front->drop, packets, count);
	packet_front->drop_count += count;
	packet_front->drop_bytes += packet_run_bytes(packets, count);
}

static inline void
packet_inbox_init(struct packet_inbox *inbox) {
	packet_list_init(&inbox->input);

	inbox->input_count = 0;
	inbox->input_bytes = 0;
}

static inline void
packet_inbox_input(struct packet_inbox *inbox, struct packet *packet) {
	packet_list_add(&inbox->input, packet);
	inbox->input_count += 1;
	inbox->input_bytes += packet->data_len;
}

// Schedules a run of consecutive packets onto an inbox, counting it as the
// single-packet entry does.
//
// The packets sit in an array in list order, linked one to the next, and
// belong to no list yet.
static inline void
packet_inbox_input_run(
	struct packet_inbox *inbox, struct packet **packets, uint32_t count
) {
	packet_list_add_run(&inbox->input, packets, count);
	inbox->input_count += count;
	inbox->input_bytes += packet_run_bytes(packets, count);
}

// Move what an inbox holds onto the input side of an initialized front, and
// leave the inbox empty.
//
// The stage then runs on the front: what it routes back to itself lands in
// the emptied inbox and waits for the next run.
static inline void
packet_front_take_inbox(
	struct packet_front *packet_front, struct packet_inbox *inbox
) {
	packet_list_concat(&packet_front->input, &inbox->input);

	packet_front->input_count = inbox->input_count;
	packet_front->input_bytes = inbox->input_bytes;
	packet_inbox_init(inbox);
}

// Move what an inbox holds onto the output side of an initialized front,
// and leave the inbox empty.
//
// A stage that runs stages of its own starts from the output side: each
// of them takes for input what the stage before it left in the output
// list, so a parent listing packets for it hands them over as output.
static inline void
packet_front_take_inbox_output(
	struct packet_front *packet_front, struct packet_inbox *inbox
) {
	packet_list_concat(&packet_front->output, &inbox->input);

	packet_front->output_count = inbox->input_count;
	packet_front->output_bytes = inbox->input_bytes;
	packet_inbox_init(inbox);
}

// Collects up to the given number of packets from the front's input
// list without consuming them.
//
// A handler working through an unbounded front in fixed batches
// collects a batch, classifies it, and then consumes exactly that many
// packets from the head; the remainder stays listed for the next batch.
static inline uint32_t
packet_front_collect_input(
	struct packet_front *packet_front,
	struct packet **packets,
	uint32_t capacity
) {
	uint32_t count = 0;
	for (struct packet *packet = packet_list_first(&packet_front->input);
	     packet != NULL && count < capacity;
	     packet = packet->next) {
		packets[count++] = packet;
	}
	return count;
}

/*
 * Takes up to the given number of packets off the head of the input
 * list into the array, in list order.
 *
 * A handler working through an unbounded front in fixed batches takes
 * one batch after another: the packets of a batch leave the input list
 * as they are taken and stay linked one to the next, so the handler
 * places each of them exactly once, a stretch of them in one step, and
 * the remainder stays listed for the next batch. The input counters do
 * not move with them: they count what the front received, which its
 * caller reads before the handler runs.
 */
static inline uint32_t
packet_front_dequeue_input(
	struct packet_front *packet_front,
	struct packet **packets,
	uint32_t capacity
) {
	struct packet *packet = packet_list_first(&packet_front->input);
	uint32_t count = 0;
	for (; packet != NULL && count < capacity; packet = packet->next) {
		packets[count++] = packet;
	}
	if (count == 0) {
		return 0;
	}

	packet_front->input.first = packets[count - 1]->next;
	if (packet_front->input.first == NULL) {
		packet_front->input.last = NULL;
	}
	return count;
}

// Inter-module handoff: move output into input for the next module. Stage
// entry is by packet_front_input, not a switch.
static inline void
packet_front_switch(struct packet_front *packet_front) {
	packet_list_concat(&packet_front->input, &packet_front->output);

	packet_front->input_count = packet_front->output_count;
	packet_front->input_bytes = packet_front->output_bytes;
	packet_front->output_count = 0;
	packet_front->output_bytes = 0;
}

static inline void
packet_front_pass(struct packet_front *packet_front) {
	packet_list_concat(&packet_front->output, &packet_front->input);

	packet_front->output_count += packet_front->input_count;
	packet_front->output_bytes += packet_front->input_bytes;
	packet_front->input_count = 0;
	packet_front->input_bytes = 0;
}

// Move the whole output list of src into dst, transferring the output
// counters.
//
// Used by the single-pipeline fast path that schedules a front on a fresh
// packet_front for a stage that reads output.
static inline void
packet_front_take_output(struct packet_front *dst, struct packet_front *src) {
	packet_list_concat(&dst->output, &src->output);

	dst->output_count = src->output_count;
	dst->output_bytes = src->output_bytes;
	src->output_count = 0;
	src->output_bytes = 0;
}

// Move src's output list into dst's input, copying src's output counters to
// dst's input counters.
//
// Used by the single-chain fast path that schedules a front on a fresh
// packet_front so module 0 reads input directly without a prior switch.
static inline void
packet_front_take_input(struct packet_front *dst, struct packet_front *src) {
	packet_list_concat(&dst->input, &src->output);

	dst->input_count = src->output_count;
	dst->input_bytes = src->output_bytes;
	src->output_count = 0;
	src->output_bytes = 0;
}

// Move the whole output list into the drop list, transferring the counters.
//
// Used by drain paths that discard unroutable output.
static inline void
packet_front_drop_output(struct packet_front *packet_front) {
	packet_list_concat(&packet_front->drop, &packet_front->output);

	packet_front->drop_count += packet_front->output_count;
	packet_front->drop_bytes += packet_front->output_bytes;
	packet_front->output_count = 0;
	packet_front->output_bytes = 0;
}

static inline uint64_t
packet_front_input_count(struct packet_front *packet_front) {
	return packet_front->input_count;
}

static inline uint64_t
packet_front_input_bytes(struct packet_front *packet_front) {
	return packet_front->input_bytes;
}

static inline uint64_t
packet_front_output_count(struct packet_front *packet_front) {
	return packet_front->output_count;
}

static inline uint64_t
packet_front_output_bytes(struct packet_front *packet_front) {
	return packet_front->output_bytes;
}

static inline uint64_t
packet_front_drop_count(struct packet_front *packet_front) {
	return packet_front->drop_count;
}

static inline uint64_t
packet_front_drop_bytes(struct packet_front *packet_front) {
	return packet_front->drop_bytes;
}

static inline uint64_t
packet_front_pending_input_count(struct packet_front *packet_front) {
	return packet_front->pending_input_count;
}

static inline uint64_t
packet_front_pending_input_bytes(struct packet_front *packet_front) {
	return packet_front->pending_input_bytes;
}

static inline uint64_t
packet_front_pending_output_count(struct packet_front *packet_front) {
	return packet_front->pending_output_count;
}

static inline uint64_t
packet_front_pending_output_bytes(struct packet_front *packet_front) {
	return packet_front->pending_output_bytes;
}
