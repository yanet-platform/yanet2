#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

struct dataplane_ut_tx_stage;
struct packet;

// Construct a fixture owning a connection table and a mock mempool.
//
// Every device is given the same number of pipes; a device with none stands
// for one this worker cannot reach. Returns NULL on allocation failure.
struct dataplane_ut_tx_stage *
dataplane_ut_tx_stage_new(uint32_t device_count, uint32_t pipes_per_device);

// Tear down a fixture previously returned by dataplane_ut_tx_stage_new.
// NULL-safe.
void
dataplane_ut_tx_stage_free(struct dataplane_ut_tx_stage *fixture);

// Take a packet from the mock pool, carrying a flow hash. Returns NULL
// on exhaustion.
struct packet *
dataplane_ut_tx_stage_packet(
	struct dataplane_ut_tx_stage *fixture, uint32_t hash
);

// Offer one packet to the staging path, addressed to a device.
void
dataplane_ut_tx_stage_offer(
	struct dataplane_ut_tx_stage *fixture,
	struct packet *packet,
	uint16_t device_id
);

// Hand every pipe's held packets to their consumers.
void
dataplane_ut_tx_stage_flush(struct dataplane_ut_tx_stage *fixture);

// How many packets a given pipe is currently holding.
//
// The coordinates must be within the table the fixture was built with.
uint32_t
dataplane_ut_tx_stage_held(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
);

// How many packets a given pipe has placed with its consumer.
uint64_t
dataplane_ut_tx_stage_placed(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
);

// Reclaim what the pipes' consumers have finished with, as a worker round
// does.
void
dataplane_ut_tx_stage_reclaim(struct dataplane_ut_tx_stage *fixture);

// How many mbufs wait in the pipe batches, as the staging path counts them:
// a flush walks the pipes only while this is non-zero.
uint64_t
dataplane_ut_tx_stage_staged(struct dataplane_ut_tx_stage *fixture);

// How many mbufs the pipes hold for their consumers, as the staging path
// counts them.
uint64_t
dataplane_ut_tx_stage_outstanding(struct dataplane_ut_tx_stage *fixture);

// How many pipes hold no mbuf for their consumers yet still have a slot to
// free, as the staging path counts them: it walks the pipes to reclaim only
// while this or the outstanding count is non-zero.
uint32_t
dataplane_ut_tx_stage_unfreed(struct dataplane_ut_tx_stage *fixture);

// How many mbufs are still allocated from the mock pool, whichever side
// holds them: staged, in a pipe, pending release, or with a consumer whose
// transmit has not completed.
size_t
dataplane_ut_tx_stage_pool_outstanding(struct dataplane_ut_tx_stage *fixture);

// Act as the consumer of one pipe for one round: take what it holds up to
// the ring boundary.
//
// A batch that wraps the ring takes two receives. A completed transmit frees
// the mbufs at once, as a driver does once the NIC is done with them; an
// uncompleted one leaves them held until dataplane_ut_tx_stage_complete. The
// coordinates must be within the table the fixture was built with.
void
dataplane_ut_tx_stage_receive(
	struct dataplane_ut_tx_stage *fixture,
	uint32_t device,
	uint32_t pipe,
	bool completed
);

// Act as the consumer of one pipe for one round that completes its transmit
// at once and holds back the publication of what it read.
//
// The mbufs are free of their consumer while their slots still read as
// pushed to the producer: the state of a consumer preempted inside its
// round. The coordinates must be within the table the fixture was built
// with, and dataplane_ut_tx_stage_publish ends the round.
void
dataplane_ut_tx_stage_receive_holding(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
);

// End the round a holding receive of a pipe began: publish what it read,
// transmitting nothing.
void
dataplane_ut_tx_stage_publish(
	struct dataplane_ut_tx_stage *fixture, uint32_t device, uint32_t pipe
);

// Complete the transmit of every mbuf uncompleted receives took, freeing
// them in the order they were received.
void
dataplane_ut_tx_stage_complete(struct dataplane_ut_tx_stage *fixture);

// Counters the staging path maintains.
uint64_t
dataplane_ut_tx_stage_tx_count(struct dataplane_ut_tx_stage *fixture);
uint64_t
dataplane_ut_tx_stage_tx_drops(struct dataplane_ut_tx_stage *fixture);

// The failure list, in the order packets joined it.
size_t
dataplane_ut_tx_stage_failed_count(struct dataplane_ut_tx_stage *fixture);
struct packet *
dataplane_ut_tx_stage_failed_at(
	struct dataplane_ut_tx_stage *fixture, size_t idx
);
