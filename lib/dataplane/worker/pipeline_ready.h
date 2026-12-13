#pragma once

#include "common/container_of.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/pipeline.h"
#include "pipeline_round.h"

// Run one device entry on a front of its own.
//
// The batch leaves the entry's inbox for that front, so redirects land in
// the emptied inbox; input entry processing has no packet transmission
// allowed, so its whole output is dropped and the only chance for a
// packet to survive is being routed into a device entry by a module.
//
// The invocation consumes the entry's deadline — any invocation,
// including a packet-driven one before the deadline — and the entry
// becomes the generation's current entry for the duration of the run,
// so the handlers it dispatches can arm exactly the entry that
// invoked them. Returns true when the entry's terminal landed a packet
// in a transmit bucket; an input entry never does.
static inline bool
worker_run_entry(
	struct dp_worker *dp_worker,
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct packet_front *packet_front
) {
	struct device_ectx *device_ectx = device_entry_ectx->abs_device_ectx;

	device_entry_ectx->deadline_ns = DEVICE_ENTRY_DEADLINE_NEVER;
	struct device_entry_ectx *previous_entry =
		config_gen_ectx->current_entry;
	config_gen_ectx->current_entry = device_entry_ectx;

	// The entry keeps nothing of the batch: the front holds it for the
	// run and merges its results into the round below, so a context
	// field is written for a packet only when a handler routes it here.
	struct packet_front active;
	packet_front_init(&active);
	packet_front_take_inbox(&active, &device_entry_ectx->schedule);

	bool landed = false;

	if (device_entry_ectx->direction == device_entry_direction_input) {
		device_ectx_process_input(dp_worker, device_ectx, &active);
		packet_front_drop_output(&active);
	} else {
		device_ectx_process_output(dp_worker, device_ectx, &active);
		landed = worker_entry_terminal_egress(
			config_gen_ectx, device_entry_ectx, &active
		);
	}

	config_gen_ectx->current_entry = previous_entry;

	packet_front_merge(packet_front, &active);

	return landed;
}

// Drain the ready list, entry by entry.
//
// Returns true when any of them landed a packet in a transmit bucket.
static inline bool
worker_pipeline_round_process_ready(
	struct dp_worker *dp_worker,
	struct config_gen_ectx *config_gen_ectx,
	struct packet_front *packet_front
) {
	/*
	 * Run the ready entries until the packets are exhausted.
	 *
	 * Each entry moves back to the home list before running,
	 * so a packet routed into it while it runs moves it to
	 * the tail of ready and it runs again within the same
	 * round.
	 */
	bool landed = false;
	while (!rlist_empty(&config_gen_ectx->ready_list)) {
		struct rlist *node = rlist_first(&config_gen_ectx->ready_list);
		rlist_remove(node);

		struct device_entry_ectx *device_entry_ectx = container_of(
			node, struct device_entry_ectx, schedule_node
		);
		rlist_add(&config_gen_ectx->entry_list, node);
		device_entry_ectx->schedule_list = device_entry_schedule_home;

		landed |= worker_run_entry(
			dp_worker,
			config_gen_ectx,
			device_entry_ectx,
			packet_front
		);
	}

	return landed;
}
