#pragma once

#include <stdint.h>

#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/worker/tx_pipe.h"

struct dp_worker;

// One worker's pipes toward a single destination device.
//
// A packet is spread across them by its flow hash, so every packet of a flow
// reaches the same consumer and cannot be reordered against its own.
struct worker_tx_connection {
	uint32_t count;
	struct worker_tx_pipe *pipes;
};

// One worker's transmit pipes, toward the devices every other worker owns.
//
// The connections are indexed by destination device. Alongside them the
// table counts the mbufs waiting in its pipe batches, the ones its pipes
// hold for their consumers and the pipes that hold none yet still owe a
// free. The end-of-round flush is skipped while no batch waits, and the
// reclaim walk over every pipe while no pipe holds an mbuf and none owes
// a free.
struct worker_tx_table {
	struct worker_tx_connection *connections;
	uint32_t device_count;
	struct dp_worker *dp_worker;

	// Mbufs accumulated in the pipe batches since their last flush.
	uint64_t staged;

	// Mbufs that entered a pipe and whose consumer-side transmit has not
	// yet completed on every segment.
	uint64_t outstanding;

	// Pipes that hold no mbuf for their consumers yet still have a slot
	// to free.
	uint32_t unfreed;
};

// Hold a packet bound for another worker until the round ends.
//
// Packets accumulate on the pipe their flow hashes to, so a whole burst
// crosses to its consumer together rather than one packet at a time. A packet
// addressed to a device this worker cannot reach, and any the pipe later
// refuses, joins the caller's failure list, which the round discards.
// Recovering a refused packet reads it back from the buffer it carries, so it
// must live at the head of that buffer — where the pipeline puts it.
void
worker_tx_stage(
	struct worker_tx_table *table,
	struct packet *packet,
	uint16_t device_id,
	struct packet_list *failed
);

// Hand every pipe's held packets to their consumers.
//
// Must run before the round ends, or packets staged during it would wait for
// traffic that may never come. While the table counts nothing staged no pipe
// holds a batch, so the walk over every pipe is skipped and an idle round
// pays one comparison.
void
worker_tx_flush_all(struct worker_tx_table *table, struct packet_list *failed);

// Reclaim what the consumers of the pipes have finished with.
//
// Frees the ring slots the consumers have read and releases the mbufs whose
// transmit has completed on every segment. A consumer may complete the
// transmit of a packet before it publishes that it read the packet, so a
// reclaim can release the last mbufs of a pipe and still leave slots of it
// to free: the table then counts the pipe among the ones owing a free, and
// the walk runs on until a reclaim frees them. While no pipe holds an mbuf
// and none owes a free the walk over every pipe is skipped, and an idle
// round pays one check.
void
worker_tx_reclaim(struct worker_tx_table *table);
