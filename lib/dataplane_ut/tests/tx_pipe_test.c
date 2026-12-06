// Worker tx pipe ownership across staging, transmission and reclamation.
//
// The mock pool counts individual segments, including the ones still owned
// by the caller when a pipe refuses part of a batch.

#include "lib/dataplane/worker/tx_pipe.h"
#include "lib/dataplane_ut/tx_pipe.h"

#include <assert.h>
#include <string.h>

enum { RING_SLOTS = 1 << 10 };

// Allocate independent chains so their identities survive a bulk push.
static void
alloc_batch(
	struct dataplane_ut_tx_pipe *pipe,
	struct rte_mbuf **mbufs,
	size_t count,
	size_t segments
) {
	for (size_t idx = 0; idx < count; ++idx) {
		mbufs[idx] = dataplane_ut_tx_pipe_alloc_mbuf(pipe, segments);
		assert(mbufs[idx] != NULL);
	}
}

// A batch expected to fit must cross whole, with no mbufs returned.
static void
push_all(
	struct dataplane_ut_tx_pipe *pipe, struct rte_mbuf **mbufs, size_t count
) {
	struct rte_mbuf *rejected[count];
	size_t rejected_count = 0;
	assert(dataplane_ut_tx_pipe_push_bulk(
		       pipe, mbufs, count, rejected, &rejected_count
	       ) == count);
	assert(rejected_count == 0);
}

// Drain the accepted batch and return its NIC and deferred-free references.
static void
settle_batch(
	struct dataplane_ut_tx_pipe *pipe, struct rte_mbuf **mbufs, size_t count
) {
	dataplane_ut_tx_pipe_drain(pipe, count);
	for (size_t idx = 0; idx < count; ++idx) {
		dataplane_ut_tx_pipe_complete(mbufs[idx]);
	}
	dataplane_ut_tx_pipe_reclaim(pipe);
}

// Rejection must release every segment; acceptance must wait for completion.
static void
check_single_chain(
	struct dataplane_ut_tx_pipe *pipe, size_t segments, size_t accept
) {
	struct rte_mbuf *mbuf;
	alloc_batch(pipe, &mbuf, 1, segments);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == segments);
	assert(dataplane_ut_tx_pipe_push(pipe, mbuf) == 0);
	dataplane_ut_tx_pipe_drain(pipe, accept);
	if (accept != 0) {
		assert(dataplane_ut_tx_pipe_outstanding(pipe) == segments);
		dataplane_ut_tx_pipe_complete(mbuf);
	}
	dataplane_ut_tx_pipe_reclaim(pipe);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_rejected_mbuf_test(struct dataplane_ut_tx_pipe *pipe) {
	check_single_chain(pipe, 1, 0);
}

static void
run_accepted_mbuf_test(struct dataplane_ut_tx_pipe *pipe) {
	check_single_chain(pipe, 1, 1);
}

static void
run_rejected_chain_test(struct dataplane_ut_tx_pipe *pipe) {
	check_single_chain(pipe, 3, 0);
}

static void
run_accepted_chain_test(struct dataplane_ut_tx_pipe *pipe) {
	check_single_chain(pipe, 3, 1);
}

static void
run_partial_drain_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbufs[3];
	for (size_t idx = 0; idx < 3; ++idx) {
		alloc_batch(pipe, &mbufs[idx], 1, 1);
		assert(dataplane_ut_tx_pipe_push(pipe, mbufs[idx]) == 0);
	}
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 3);
	dataplane_ut_tx_pipe_drain(pipe, 1);
	// The rejected tail cannot return to the pool ahead of the FIFO head.
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 3);
	dataplane_ut_tx_pipe_complete(mbufs[0]);
	dataplane_ut_tx_pipe_reclaim(pipe);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_slot_reuse_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbufs[RING_SLOTS];
	size_t count = 0;
	for (;;) {
		struct rte_mbuf *mbuf;
		alloc_batch(pipe, &mbuf, 1, 1);
		if (dataplane_ut_tx_pipe_push(pipe, mbuf) != 0) {
			dataplane_ut_tx_pipe_complete(mbuf);
			break;
		}
		assert(count < RING_SLOTS);
		mbufs[count++] = mbuf;
	}
	assert(count != 0);
	settle_batch(pipe, mbufs, count);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);

	alloc_batch(pipe, mbufs, 1, 1);
	assert(dataplane_ut_tx_pipe_push(pipe, mbufs[0]) == 0);
	settle_batch(pipe, mbufs, 1);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_segment_release_order_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbuf;
	alloc_batch(pipe, &mbuf, 1, 3);
	assert(dataplane_ut_tx_pipe_push(pipe, mbuf) == 0);
	dataplane_ut_tx_pipe_drain(pipe, 1);

	struct rte_mbuf *segments[3];
	for (size_t idx = 0; idx < 3; ++idx) {
		segments[idx] = dataplane_ut_tx_pipe_segment(mbuf, idx);
		assert(segments[idx] != NULL);
	}
	for (size_t idx = 0; idx < 3; ++idx) {
		dataplane_ut_tx_pipe_complete_segment(segments[idx]);
		dataplane_ut_tx_pipe_reclaim(pipe);
		assert(dataplane_ut_tx_pipe_outstanding(pipe) ==
		       (idx < 2 ? 3 : 0));
	}
}

// A rejected push must unwind every pin and leave the pipe usable.
static void
check_mismatched_tail(struct dataplane_ut_tx_pipe *pipe, size_t mismatch) {
	struct rte_mbuf *mbuf;
	alloc_batch(pipe, &mbuf, 1, 3);
	struct rte_mbuf *segments[3];
	uint16_t before[3];
	for (size_t idx = 0; idx < 3; ++idx) {
		segments[idx] = dataplane_ut_tx_pipe_segment(mbuf, idx);
		assert(segments[idx] != NULL);
	}
	dataplane_ut_tx_pipe_segment_refcnt_add(segments[mismatch], 1);
	for (size_t idx = 0; idx < 3; ++idx) {
		before[idx] =
			dataplane_ut_tx_pipe_segment_refcnt(segments[idx]);
	}
	assert(dataplane_ut_tx_pipe_push(pipe, mbuf) != 0);
	for (size_t idx = 0; idx < 3; ++idx) {
		assert(dataplane_ut_tx_pipe_segment_refcnt(segments[idx]) ==
		       before[idx]);
	}

	dataplane_ut_tx_pipe_segment_refcnt_add(segments[mismatch], -1);
	assert(dataplane_ut_tx_pipe_push(pipe, mbuf) == 0);
	settle_batch(pipe, &mbuf, 1);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_first_tail_mismatch_test(struct dataplane_ut_tx_pipe *pipe) {
	check_mismatched_tail(pipe, 1);
}

static void
run_later_tail_mismatch_test(struct dataplane_ut_tx_pipe *pipe) {
	check_mismatched_tail(pipe, 2);
}

static void
run_whole_batch_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbufs[8];
	alloc_batch(pipe, mbufs, 8, 1);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 8);
	push_all(pipe, mbufs, 8);
	dataplane_ut_tx_pipe_drain(pipe, 8);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 8);
	for (size_t idx = 0; idx < 8; ++idx) {
		dataplane_ut_tx_pipe_complete(mbufs[idx]);
	}
	dataplane_ut_tx_pipe_reclaim(pipe);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_chained_batch_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbufs[4];
	alloc_batch(pipe, mbufs, 4, 3);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 4 * 3);
	push_all(pipe, mbufs, 4);
	settle_batch(pipe, mbufs, 4);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_partial_batch_test(struct dataplane_ut_tx_pipe *pipe) {
	enum { batch = 6, accept = 2 };
	struct rte_mbuf *mbufs[batch];
	alloc_batch(pipe, mbufs, batch, 1);
	push_all(pipe, mbufs, batch);
	dataplane_ut_tx_pipe_drain(pipe, accept);
	for (size_t idx = 0; idx < accept; ++idx) {
		dataplane_ut_tx_pipe_complete(mbufs[idx]);
	}
	dataplane_ut_tx_pipe_reclaim(pipe);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_mismatched_batch_member_test(struct dataplane_ut_tx_pipe *pipe) {
	enum { count = 5, offender = 2 };
	struct rte_mbuf *mbufs[count], *rejected[count];
	size_t rejected_count = 0;
	alloc_batch(pipe, mbufs, count, 3);
	struct rte_mbuf *tail =
		dataplane_ut_tx_pipe_segment(mbufs[offender], 1);
	assert(tail != NULL);
	dataplane_ut_tx_pipe_segment_refcnt_add(tail, 1);
	uint16_t before = dataplane_ut_tx_pipe_segment_refcnt(tail);

	assert(dataplane_ut_tx_pipe_push_bulk(
		       pipe, mbufs, count, rejected, &rejected_count
	       ) == count - 1);
	assert(rejected_count == 1);
	assert(rejected[0] == mbufs[offender]);
	assert(dataplane_ut_tx_pipe_segment_refcnt(tail) == before);

	dataplane_ut_tx_pipe_drain(pipe, count - 1);
	for (size_t idx = 0; idx < count; ++idx) {
		if (idx != offender) {
			dataplane_ut_tx_pipe_complete(mbufs[idx]);
		}
	}
	dataplane_ut_tx_pipe_reclaim(pipe);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 3);
}

static void
run_mismatched_batch_head_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbufs[3], *rejected[3];
	size_t rejected_count = 0;
	alloc_batch(pipe, mbufs, 3, 2);
	struct rte_mbuf *tail = dataplane_ut_tx_pipe_segment(mbufs[0], 1);
	assert(tail != NULL);
	dataplane_ut_tx_pipe_segment_refcnt_add(tail, 1);

	assert(dataplane_ut_tx_pipe_push_bulk(
		       pipe, mbufs, 3, rejected, &rejected_count
	       ) == 2);
	assert(rejected_count == 1);
	assert(rejected[0] == mbufs[0]);
}

static void
run_ring_wrap_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *mbufs[700];
	alloc_batch(pipe, mbufs, 700, 1);
	push_all(pipe, mbufs, 700);
	settle_batch(pipe, mbufs, 700);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);

	alloc_batch(pipe, mbufs, 600, 1);
	push_all(pipe, mbufs, 600);
	settle_batch(pipe, mbufs, 600);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_ring_full_test(struct dataplane_ut_tx_pipe *pipe) {
	enum { count = RING_SLOTS + 64 };
	struct rte_mbuf *mbufs[count], *rejected[count];
	size_t rejected_count = 0;
	alloc_batch(pipe, mbufs, count, 1);
	assert(dataplane_ut_tx_pipe_push_bulk(
		       pipe, mbufs, count, rejected, &rejected_count
	       ) == RING_SLOTS);
	assert(rejected_count == 64);
	settle_batch(pipe, mbufs, RING_SLOTS);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 64);
}

static void
run_deferred_ring_full_test(struct dataplane_ut_tx_pipe *pipe) {
	enum { pending_slots = RING_SLOTS << 2 };
	struct rte_mbuf *in_flight[pending_slots];
	for (size_t idx = 0; idx < pending_slots; idx += RING_SLOTS) {
		alloc_batch(pipe, &in_flight[idx], RING_SLOTS, 1);
		push_all(pipe, &in_flight[idx], RING_SLOTS);
		// Popping releases pipe slots; the NIC still owns these mbufs.
		dataplane_ut_tx_pipe_drain(pipe, RING_SLOTS);
		dataplane_ut_tx_pipe_reclaim(pipe);
	}

	struct rte_mbuf *overflow[16], *rejected[16];
	size_t rejected_count = 0;
	alloc_batch(pipe, overflow, 16, 1);
	assert(dataplane_ut_tx_pipe_push_bulk(
		       pipe, overflow, 16, rejected, &rejected_count
	       ) == 0);
	assert(rejected_count == 16);
	for (size_t idx = 0; idx < pending_slots; ++idx) {
		dataplane_ut_tx_pipe_complete(in_flight[idx]);
	}
	dataplane_ut_tx_pipe_reclaim(pipe);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 16);
}

static void
run_stage_capacity_test(struct dataplane_ut_tx_pipe *pipe) {
	enum { batch = 32 };
	struct rte_mbuf *mbufs[batch + 1], *rejected[WORKER_TX_BATCH_SIZE];
	size_t rejected_count = 0;
	alloc_batch(pipe, mbufs, batch + 1, 1);
	for (size_t idx = 0; idx < batch; ++idx) {
		assert(dataplane_ut_tx_pipe_stage(pipe, mbufs[idx]) == 0);
	}
	assert(dataplane_ut_tx_pipe_stage(pipe, mbufs[batch]) != 0);
	assert(dataplane_ut_tx_pipe_flush(pipe, rejected, &rejected_count) ==
	       batch);
	assert(rejected_count == 0);
	assert(dataplane_ut_tx_pipe_stage(pipe, mbufs[batch]) == 0);
	assert(dataplane_ut_tx_pipe_flush(pipe, rejected, &rejected_count) == 1
	);
	assert(rejected_count == 0);
	settle_batch(pipe, mbufs, batch + 1);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 0);
}

static void
run_flush_refusal_order_test(struct dataplane_ut_tx_pipe *pipe) {
	struct rte_mbuf *filler[RING_SLOTS];
	alloc_batch(pipe, filler, RING_SLOTS, 1);
	push_all(pipe, filler, RING_SLOTS);

	struct rte_mbuf *mbufs[4], *rejected[WORKER_TX_BATCH_SIZE];
	size_t rejected_count = 0;
	alloc_batch(pipe, mbufs, 4, 1);
	for (size_t idx = 0; idx < 4; ++idx) {
		assert(dataplane_ut_tx_pipe_stage(pipe, mbufs[idx]) == 0);
	}
	assert(dataplane_ut_tx_pipe_flush(pipe, rejected, &rejected_count) == 0
	);
	assert(rejected_count == 4);
	for (size_t idx = 0; idx < 4; ++idx) {
		assert(rejected[idx] == mbufs[idx]);
	}
	settle_batch(pipe, filler, RING_SLOTS);
	assert(dataplane_ut_tx_pipe_outstanding(pipe) == 4);
}

int
main(int argc, char **argv) {
	static const struct {
		const char *name;
		void (*run)(struct dataplane_ut_tx_pipe *);
	} cases[] = {
		{"TestPushRejectedReclaimReturnsMbufToPool",
		 run_rejected_mbuf_test},
		{"TestPushAcceptedCompleteReclaimReturnsMbufToPool",
		 run_accepted_mbuf_test},
		{"TestDrainPartialAcceptWithinBurst", run_partial_drain_test},
		{"TestReclaimFreesPipeSlotsForReuse", run_slot_reuse_test},
		{"TestPushRejectedMultiSegmentReclaimReturnsMbufToPool",
		 run_rejected_chain_test},
		{"TestPushAcceptedMultiSegmentCompleteReclaimReturnsMbufToPool",
		 run_accepted_chain_test},
		{"TestReclaimIsOrderIndependentAcrossSegmentReleaseOrder",
		 run_segment_release_order_test},
		{"TestPushRejectsMismatchOnFirstTailSegment",
		 run_first_tail_mismatch_test},
		{"TestPushRejectsMismatchOnLaterTailSegment",
		 run_later_tail_mismatch_test},
		{"TestPushBulkWholeBatchReclaimReturnsEveryMbufToPool",
		 run_whole_batch_test},
		{"TestPushBulkMultiSegmentChainsReclaimReturnsEverySegment",
		 run_chained_batch_test},
		{"TestPushBulkPartialDrainAcceptBalancesBothOutcomes",
		 run_partial_batch_test},
		{"TestPushBulkRefusesMismatchedChainAloneAndPlacesTheRest",
		 run_mismatched_batch_member_test},
		{"TestPushBulkMismatchedHeadDoesNotBlockTheBatch",
		 run_mismatched_batch_head_test},
		{"TestPushBulkSpansRingWrap", run_ring_wrap_test},
		{"TestPushBulkStopsWhenRingIsFull", run_ring_full_test},
		{"TestPushBulkStopsWhenDeferredFreeRingIsFull",
		 run_deferred_ring_full_test},
		{"TestStageFillsBatchThenRefuses", run_stage_capacity_test},
		{"TestFlushReturnsRejectedRemainderInOrder",
		 run_flush_refusal_order_test},
	};
	assert(argc == 2);
	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		if (strcmp(argv[1], cases[idx].name) == 0) {
			struct dataplane_ut_tx_pipe *pipe =
				dataplane_ut_tx_pipe_new();
			assert(pipe != NULL);
			cases[idx].run(pipe);
			dataplane_ut_tx_pipe_free(pipe);
			return 0;
		}
	}
	return 1;
}
