#pragma once

#include <stdbool.h>
#include <stdint.h>

struct dp_worker;
struct config_gen_ectx;
struct device_entry_ectx;
struct packet_front;

// Decide the egress of the packets that finished an output entry.
//
// The entry's device resolves through the backing table once, and every
// finisher lands in that port's transmit bucket. A device with no port
// has its finishers join the front's drop list, counted against the
// entry's drop counter, instead of travelling namelessly to the write
// stage. Either target takes the whole output list in one step, behind
// what it already holds. Returns true once it has landed a packet in a
// bucket: the write stage walks the buckets only for a round whose
// terminals did.
bool
worker_entry_terminal_egress(
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
);

// Move the entries whose deadline has arrived onto the ready list.
//
// Scans the home list when the cached earliest deadline is due at the
// round's time, moving entries due at or before that time onto the ready
// list and recomputing the cached earliest deadline from the survivors.
// Exposed separately so the test harness can drive the sweep without the
// rest of the round.
void
worker_pipeline_round_arm_due(
	struct config_gen_ectx *config_gen_ectx, uint64_t current_time_ns
);

// Drain the scheduled device entries through the pipeline.
//
// Expects a snapshotted live execution context, an updated worker clock
// and iteration counter, and receive packets already scheduled onto their
// target entries. Only entries with queued packets or a due deadline run;
// idle entries stay on the home list untouched. On return the context's
// scratch front holds the round's output and rejected packets, every entry
// schedule is empty, and the caller drains the front before the next round.
// Returns true when a terminal landed a packet in a transmit bucket, so
// the caller can leave the buckets alone for a round that did not.
bool
worker_pipeline_round(
	struct dp_worker *dp_worker, struct config_gen_ectx *config_gen_ectx
);
