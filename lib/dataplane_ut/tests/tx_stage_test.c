// Worker tx staging preserves flow affinity and accounts for every offer.
//
// A refusal must return the original packet to the failure list in order,
// whether the destination is unreachable or its pipe has filled. The table
// behind the staging counts the mbufs waiting in its pipe batches, the ones
// its pipes hold for their consumers and the pipes that hold none yet still
// owe a free, so the flush and the reclaim walks are each skipped while
// there is nothing to hand over and nothing to release or free. A reclaim
// that runs releases nothing early, and a consumer that completes before it
// publishes its read keeps the walk going until a reclaim frees the slots
// of it.

#include "lib/dataplane/worker/tx_pipe.h"
#include "lib/dataplane_ut/tx_stage.h"

#include <assert.h>
#include <string.h>

// Keep the packet identity so refusals can be matched against offer order.
static struct packet *
offer(struct dataplane_ut_tx_stage *stage, uint16_t device, uint32_t hash) {
	struct packet *packet = dataplane_ut_tx_stage_packet(stage, hash);
	assert(packet != NULL);
	dataplane_ut_tx_stage_offer(stage, packet, device);
	return packet;
}

static void
run_hold_until_flush_test(struct dataplane_ut_tx_stage *stage) {
	for (size_t idx = 0; idx < 5; ++idx) {
		offer(stage, 1, 0);
	}
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 5);
	assert(dataplane_ut_tx_stage_placed(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 0);

	dataplane_ut_tx_stage_flush(stage);
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_placed(stage, 1, 0) == 5);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 5);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 0);
}

static void
run_destination_device_test(struct dataplane_ut_tx_stage *stage) {
	offer(stage, 0, 0);
	offer(stage, 2, 0);
	offer(stage, 2, 0);
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == 1);
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_held(stage, 2, 0) == 2);
}

static void
run_flow_affinity_test(struct dataplane_ut_tx_stage *stage) {
	for (uint32_t hash = 0; hash < 4; ++hash) {
		offer(stage, 0, hash);
	}
	for (uint32_t pipe = 0; pipe < 4; ++pipe) {
		assert(dataplane_ut_tx_stage_held(stage, 0, pipe) == 1);
	}
	for (size_t idx = 0; idx < 3; ++idx) {
		offer(stage, 0, 2);
	}
	assert(dataplane_ut_tx_stage_held(stage, 0, 2) == 4);
}

static void
run_mid_round_flush_test(struct dataplane_ut_tx_stage *stage) {
	enum { batch = 32 };
	for (size_t idx = 0; idx < batch; ++idx) {
		offer(stage, 0, 0);
	}
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == batch);
	assert(dataplane_ut_tx_stage_placed(stage, 0, 0) == 0);

	offer(stage, 0, 0);
	assert(dataplane_ut_tx_stage_placed(stage, 0, 0) == batch);
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == 1);
	assert(dataplane_ut_tx_stage_tx_count(stage) == batch);
}

static void
run_unreachable_device_test(struct dataplane_ut_tx_stage *stage) {
	struct packet *first = offer(stage, 0, 0);
	struct packet *second = offer(stage, 1, 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 2);
	assert(dataplane_ut_tx_stage_failed_at(stage, 0) == first);
	assert(dataplane_ut_tx_stage_failed_at(stage, 1) == second);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 2);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 0);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	// A packet with nowhere to go joins no batch.
	assert(dataplane_ut_tx_stage_staged(stage) == 0);
}

static void
run_unknown_device_test(struct dataplane_ut_tx_stage *stage) {
	enum { devices = 2 };
	struct packet *just_past = offer(stage, devices, 0);
	struct packet *well_past = offer(stage, devices + 16, 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 2);
	assert(dataplane_ut_tx_stage_failed_at(stage, 0) == just_past);
	assert(dataplane_ut_tx_stage_failed_at(stage, 1) == well_past);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 0);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	// A packet with nowhere to go joins no batch.
	assert(dataplane_ut_tx_stage_staged(stage) == 0);
}

static void
run_full_pipe_refusal_test(struct dataplane_ut_tx_stage *stage) {
	enum { offered = (1 << 10) + 32 };
	struct packet *packets[offered];
	for (size_t idx = 0; idx < offered; ++idx) {
		packets[idx] = offer(stage, 0, 0);
	}
	dataplane_ut_tx_stage_flush(stage);

	// A refused packet leaves the batch with the rest, or the count sticks.
	assert(dataplane_ut_tx_stage_staged(stage) == 0);

	size_t failed = dataplane_ut_tx_stage_failed_count(stage);
	assert(failed > 0 && failed <= offered);
	assert(dataplane_ut_tx_stage_tx_count(stage) +
		       dataplane_ut_tx_stage_tx_drops(stage) ==
	       offered);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == failed);
	for (size_t idx = 0; idx < failed; ++idx) {
		assert(dataplane_ut_tx_stage_failed_at(stage, idx) ==
		       packets[offered - failed + idx]);
	}

	// Only what entered a pipe counts as held for a consumer.
	assert(dataplane_ut_tx_stage_outstanding(stage) == offered - failed);
}

// The staged count follows the batches: it rises with every staged packet,
// drops by a whole batch flushed mid-round and reaches zero once everything
// has crossed.
static void
run_flush_tracks_the_waiting_batches_test(struct dataplane_ut_tx_stage *stage) {
	enum { batch = WORKER_TX_BATCH_SIZE };
	for (size_t idx = 0; idx < batch; ++idx) {
		offer(stage, 0, 0);
	}
	assert(dataplane_ut_tx_stage_staged(stage) == batch);

	// One more packet sends the full batch and lands in the emptied one.
	offer(stage, 0, 0);
	assert(dataplane_ut_tx_stage_staged(stage) == 1);
	assert(dataplane_ut_tx_stage_placed(stage, 0, 0) == batch);

	offer(stage, 1, 0);
	assert(dataplane_ut_tx_stage_staged(stage) == 2);

	dataplane_ut_tx_stage_flush(stage);

	assert(dataplane_ut_tx_stage_staged(stage) == 0);
	assert(dataplane_ut_tx_stage_held(stage, 0, 0) == 0);
	assert(dataplane_ut_tx_stage_held(stage, 1, 0) == 0);
	assert(dataplane_ut_tx_stage_tx_count(stage) == batch + 2);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 0);
}

// A flush on an idle table leaves the counters, the failure list and what a
// pipe holds for its consumer untouched, and a later flush still hands a
// staged batch over.
static void
run_flush_with_nothing_staged_changes_nothing_test(
	struct dataplane_ut_tx_stage *stage
) {
	enum { devices = 2 };
	// A packet with nowhere to go and one a pipe holds for its consumer
	// are what an idle flush has to leave alone.
	offer(stage, devices, 0);
	offer(stage, 0, 0);
	dataplane_ut_tx_stage_flush(stage);
	assert(dataplane_ut_tx_stage_staged(stage) == 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 1);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 1);

	// Idle rounds: nothing is staged and the walk is skipped.
	for (size_t idx = 0; idx < 3; ++idx) {
		dataplane_ut_tx_stage_flush(stage);
	}
	assert(dataplane_ut_tx_stage_tx_count(stage) == 1);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 1);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 1);

	// The refused packet waits in the failure list, the other with its
	// consumer.
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 2);

	offer(stage, 0, 0);
	dataplane_ut_tx_stage_flush(stage);
	assert(dataplane_ut_tx_stage_tx_count(stage) == 2);
	assert(dataplane_ut_tx_stage_staged(stage) == 0);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 2);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 1);
}

// An empty pipe does not hold up the ones after it: their batches cross in
// the same flush.
static void
run_flush_reaches_a_batch_past_an_empty_pipe_test(
	struct dataplane_ut_tx_stage *stage
) {
	offer(stage, 0, 1);
	dataplane_ut_tx_stage_flush(stage);

	assert(dataplane_ut_tx_stage_placed(stage, 0, 1) == 1);
	assert(dataplane_ut_tx_stage_staged(stage) == 0);
}

// Hands a count of packets to the first pipe of the first device, a batch at
// a time.
static void
push_first_pipe(struct dataplane_ut_tx_stage *stage, size_t count) {
	for (size_t idx = 0; idx < count; ++idx) {
		offer(stage, 0, 0);
	}
	dataplane_ut_tx_stage_flush(stage);
}

// Fills the first pipe of the first device with whole batches and flushes.
static void
fill_first_pipe_ring(struct dataplane_ut_tx_stage *stage) {
	// A packet crosses once its batch fills, so a whole number of batches
	// fills the ring exactly.
	push_first_pipe(stage, 1 << 10);
}

// Takes everything the first pipe of the first device holds, a completed
// transmit each: a run that wraps the ring takes two rounds.
static void
drain_first_pipe(struct dataplane_ut_tx_stage *stage) {
	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
}

static void
run_reclaim_counts_what_the_pipes_hold_test(struct dataplane_ut_tx_stage *stage
) {
	enum { held = 5 };
	for (size_t idx = 0; idx < held; ++idx) {
		offer(stage, 1, 0);
	}
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);

	dataplane_ut_tx_stage_flush(stage);

	assert(dataplane_ut_tx_stage_outstanding(stage) == held);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == held);

	dataplane_ut_tx_stage_receive(stage, 1, 0, true);
	dataplane_ut_tx_stage_reclaim(stage);

	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
}

// A consumer still holding what it received keeps the count, so nothing is
// released early; completing its transmit lets the next reclaim release it.
static void
run_reclaim_holds_until_the_consumer_completes_test(
	struct dataplane_ut_tx_stage *stage
) {
	offer(stage, 0, 0);
	offer(stage, 0, 0);
	dataplane_ut_tx_stage_flush(stage);

	dataplane_ut_tx_stage_receive(stage, 0, 0, false);
	dataplane_ut_tx_stage_reclaim(stage);

	assert(dataplane_ut_tx_stage_outstanding(stage) == 2);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 2);

	dataplane_ut_tx_stage_complete(stage);
	dataplane_ut_tx_stage_reclaim(stage);

	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
}

// The reclaim that releases the last outstanding mbuf also frees every slot
// its consumer read, so the reclaims skipped afterwards leave the pipe able
// to take a whole ring again.
static void
run_reclaim_leaves_no_slot_behind_when_it_goes_idle_test(
	struct dataplane_ut_tx_stage *stage
) {
	enum { ring_slots = 1 << 10 };

	fill_first_pipe_ring(stage);
	assert(dataplane_ut_tx_stage_tx_count(stage) == ring_slots);
	assert(dataplane_ut_tx_stage_outstanding(stage) == ring_slots);

	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 0);

	// Idle rounds: nothing is outstanding and the walk is skipped.
	for (size_t idx = 0; idx < 3; ++idx) {
		dataplane_ut_tx_stage_reclaim(stage);
	}

	fill_first_pipe_ring(stage);

	assert(dataplane_ut_tx_stage_tx_count(stage) == 2 * ring_slots);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 0);

	// A push after the skipped rounds makes the walk release again.
	drain_first_pipe(stage);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
}

// The reclaim that releases the last mbufs of a read run wrapping the ring
// also frees the tail of the run past the boundary: the reclaims skipped
// afterwards would never come back for it.
static void
run_reclaim_frees_a_wrapped_read_run_when_it_goes_idle_test(
	struct dataplane_ut_tx_stage *stage
) {
	enum { ring_slots = 1 << 10, batch = 32, short_of_boundary = 4 };

	// Park the ring a few slots short of its boundary.
	push_first_pipe(stage, ring_slots - short_of_boundary);
	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 0);

	// The next batch straddles the boundary, and its consumer takes it in
	// two rounds.
	push_first_pipe(stage, batch);
	assert(dataplane_ut_tx_stage_outstanding(stage) == batch);
	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == batch);

	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 0);

	// Idle rounds: nothing is outstanding and the walk is skipped.
	for (size_t idx = 0; idx < 3; ++idx) {
		dataplane_ut_tx_stage_reclaim(stage);
	}

	// Every slot of the ring is free again.
	fill_first_pipe_ring(stage);

	assert(dataplane_ut_tx_stage_tx_count(stage) ==
	       ring_slots - short_of_boundary + batch + ring_slots);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 0);

	// A push after the skipped rounds makes the walk release again.
	drain_first_pipe(stage);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
}

// The count spans every pipe: what the consumer of one pipe finished is
// released while the rest keeps the count, and the last of them brings it to
// zero.
static void
run_reclaim_counts_across_the_pipes_test(struct dataplane_ut_tx_stage *stage) {
	enum { first = 3, second = 2 };
	for (size_t idx = 0; idx < first; ++idx) {
		offer(stage, 0, 0);
	}
	for (size_t idx = 0; idx < second; ++idx) {
		offer(stage, 0, 1);
	}
	dataplane_ut_tx_stage_flush(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == first + second);

	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == second);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == second);

	// Cross the batch boundary with completions from both pipes.
	push_first_pipe(stage, WORKER_TX_BATCH_SIZE - 1);
	dataplane_ut_tx_stage_receive(stage, 0, 0, true);
	dataplane_ut_tx_stage_receive(stage, 0, 1, true);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 0);
}

// An idle pipe does not hold up the ones after it: even a lone packet of
// theirs is released, and its slot freed, with no traffic to follow.
static void
run_reclaim_reaches_a_lone_packet_past_an_idle_pipe_test(
	struct dataplane_ut_tx_stage *stage
) {
	offer(stage, 0, 1);
	dataplane_ut_tx_stage_flush(stage);
	assert(dataplane_ut_tx_stage_outstanding(stage) == 1);

	dataplane_ut_tx_stage_receive(stage, 0, 1, true);
	dataplane_ut_tx_stage_reclaim(stage);

	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
}

// A consumer may complete the transmit of what it read before it publishes
// the read. The reclaim in between releases those mbufs and frees none of
// their slots, so the pipe still owes a free: the walk goes on until a reclaim
// runs after the publication, or the slots would stay taken with the walk
// skipped for good.
static void
run_reclaim_waits_for_a_consumer_to_publish_its_read_test(
	struct dataplane_ut_tx_stage *stage
) {
	enum { ring_slots = 1 << 10, held = 4 };

	push_first_pipe(stage, held);
	assert(dataplane_ut_tx_stage_outstanding(stage) == held);

	dataplane_ut_tx_stage_receive_holding(stage, 0, 0);
	dataplane_ut_tx_stage_reclaim(stage);

	// The mbufs are free of their consumer while their slots read as
	// pushed, and the table counts the pipe among the ones owing a free.
	assert(dataplane_ut_tx_stage_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_pool_outstanding(stage) == 0);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 1);

	// Rounds in between: nothing is outstanding, and the walk still runs.
	for (size_t idx = 0; idx < 3; ++idx) {
		dataplane_ut_tx_stage_reclaim(stage);
		assert(dataplane_ut_tx_stage_unfreed(stage) == 1);
	}

	dataplane_ut_tx_stage_publish(stage, 0, 0);
	dataplane_ut_tx_stage_reclaim(stage);
	assert(dataplane_ut_tx_stage_unfreed(stage) == 0);

	// Every slot of the ring is free again.
	fill_first_pipe_ring(stage);

	assert(dataplane_ut_tx_stage_tx_count(stage) == held + ring_slots);
	assert(dataplane_ut_tx_stage_tx_drops(stage) == 0);
	assert(dataplane_ut_tx_stage_failed_count(stage) == 0);
}

int
main(int argc, char **argv) {
	static const struct {
		const char *name;
		uint32_t devices;
		uint32_t pipes_per_device;
		void (*run)(struct dataplane_ut_tx_stage *);
	} cases[] = {
		{"TestStageHoldsPacketsUntilFlush",
		 2,
		 1,
		 run_hold_until_flush_test},
		{"TestStageRoutesByDestinationDevice",
		 3,
		 1,
		 run_destination_device_test},
		{"TestStageSpreadsFlowsAcrossPipes",
		 1,
		 4,
		 run_flow_affinity_test},
		{"TestStageFlushesAFullPipeMidRound",
		 1,
		 1,
		 run_mid_round_flush_test},
		{"TestStageRequeuesPacketsForAnUnreachableDevice",
		 2,
		 0,
		 run_unreachable_device_test},
		{"TestStageRequeuesAnOutOfRangeDeviceUncounted",
		 2,
		 1,
		 run_unknown_device_test},
		{"TestStageRequeuesWhatAPipeRefuses",
		 1,
		 1,
		 run_full_pipe_refusal_test},
		{"TestStageFlushTracksTheWaitingBatches",
		 2,
		 1,
		 run_flush_tracks_the_waiting_batches_test},
		{"TestStageFlushWithNothingStagedChangesNothing",
		 2,
		 1,
		 run_flush_with_nothing_staged_changes_nothing_test},
		{"TestStageFlushReachesABatchPastAnEmptyPipe",
		 1,
		 2,
		 run_flush_reaches_a_batch_past_an_empty_pipe_test},
		{"TestStageReclaimCountsWhatThePipesHold",
		 2,
		 2,
		 run_reclaim_counts_what_the_pipes_hold_test},
		{"TestStageReclaimHoldsUntilTheConsumerCompletes",
		 1,
		 1,
		 run_reclaim_holds_until_the_consumer_completes_test},
		{"TestStageReclaimLeavesNoSlotBehindWhenItGoesIdle",
		 1,
		 1,
		 run_reclaim_leaves_no_slot_behind_when_it_goes_idle_test},
		{"TestStageReclaimFreesAWrappedReadRunWhenItGoesIdle",
		 1,
		 1,
		 run_reclaim_frees_a_wrapped_read_run_when_it_goes_idle_test},
		{"TestStageReclaimCountsAcrossThePipes",
		 1,
		 2,
		 run_reclaim_counts_across_the_pipes_test},
		{"TestStageReclaimReachesALonePacketPastAnIdlePipe",
		 1,
		 2,
		 run_reclaim_reaches_a_lone_packet_past_an_idle_pipe_test},
		{"TestStageReclaimWaitsForAConsumerToPublishItsRead",
		 1,
		 1,
		 run_reclaim_waits_for_a_consumer_to_publish_its_read_test},
	};
	assert(argc == 2);
	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		if (strcmp(argv[1], cases[idx].name) == 0) {
			struct dataplane_ut_tx_stage *stage =
				dataplane_ut_tx_stage_new(
					cases[idx].devices,
					cases[idx].pipes_per_device
				);
			assert(stage != NULL);
			cases[idx].run(stage);
			dataplane_ut_tx_stage_free(stage);
			return 0;
		}
	}
	return 1;
}
