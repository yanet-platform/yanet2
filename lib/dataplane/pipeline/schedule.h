#pragma once

#include <stdbool.h>

#include "common/rlist.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/pipeline/econtext.h"

// Count a packet dropped after exhausting its device recirculation budget.
//
// Counter slot 0 stores packets. Slot 1 stores the full packet length across
// all chained mbufs, unlike the first-segment byte tallies on packet fronts.
static inline void
device_entry_ectx_count_recirc_drop(
	struct device_entry_ectx *entry_ectx, const struct packet *packet
) {
	uint64_t *counter =
		counter_handle_get_value(entry_ectx->counter_packet_recirc_drop
		);
	counter[0] += 1;
	counter[1] += rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
}

// Build the generation's device-entry worklists once.
//
// Must run on the owning worker before any packet is scheduled. Every
// entry is linked onto the home list, each device's input entry
// before its output one, and armed with deadline zero so the whole
// generation fires once right after it applies. After the first build
// the lists are permanent state and preparation does nothing: entries
// move from the home list to the ready list when scheduled and return
// home when run.
static inline void
config_gen_ectx_schedules_prepare(struct config_gen_ectx *config_gen_ectx) {
	if (config_gen_ectx->schedules_ready) {
		return;
	}

	rlist_init(&config_gen_ectx->entry_list);
	rlist_init(&config_gen_ectx->ready_list);
	config_gen_ectx->nearest_deadline_ns = 0;

	for (uint64_t idx = 0; idx < config_gen_ectx->device_count; ++idx) {
		struct device_ectx *device_ectx =
			config_gen_ectx_get_device(config_gen_ectx, idx);
		if (device_ectx == NULL) {
			continue;
		}

		rlist_add(
			&config_gen_ectx->entry_list,
			&device_ectx->abs_input_pipelines->schedule_node
		);
		device_ectx->abs_input_pipelines->schedule_list =
			device_entry_schedule_home;
		device_ectx->abs_input_pipelines->deadline_ns = 0;

		rlist_add(
			&config_gen_ectx->entry_list,
			&device_ectx->abs_output_pipelines->schedule_node
		);
		device_ectx->abs_output_pipelines->schedule_list =
			device_entry_schedule_home;
		device_ectx->abs_output_pipelines->deadline_ns = 0;
	}

	config_gen_ectx->schedules_ready = 1;
}

// Move an entry that is not queued onto the tail of the ready list.
//
// The list-move half of scheduling, shared by the packet path and the
// due-entry sweep: an entry on the home list moves to the tail of ready;
// an entry already queued stays where it is.
static inline void
device_entry_ectx_move_ready(
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *device_entry_ectx
) {
	if (device_entry_ectx->schedule_list != device_entry_schedule_ready) {
		rlist_remove(&device_entry_ectx->schedule_node);
		rlist_add(
			&config_gen_ectx->ready_list,
			&device_entry_ectx->schedule_node
		);
		device_entry_ectx->schedule_list = device_entry_schedule_ready;
	}
}

// Schedule a packet onto a device entry's input list, moving the entry
// onto the round's ready list when needed.
//
// An entry on the home list moves to the tail of ready so the round
// runs it, reproducing the recirculation semantics; an entry already
// queued stays where it is. Packets are only scheduled from inside a
// worker round, whose preparation built the worklists before any of
// them, so no readiness check is needed here.
static inline void
device_entry_ectx_schedule(
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct packet *packet
) {
	device_entry_ectx_move_ready(config_gen_ectx, device_entry_ectx);

	packet_front_input(&device_entry_ectx->schedule, packet);
}

/*
 * Schedules a run of consecutive packets onto a device entry's input
 * list, moving the entry onto the round's ready list when needed.
 *
 * The entry moves as the single-packet scheduling moves it. The packets
 * sit in an array in list order, linked one to the next, and belong to
 * no list yet.
 */
static inline void
device_entry_ectx_schedule_run(
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct packet **packets,
	uint32_t count
) {
	if (count == 0) {
		return;
	}
	device_entry_ectx_move_ready(config_gen_ectx, device_entry_ectx);

	packet_front_input_run(&device_entry_ectx->schedule, packets, count);
}

// Arm an entry's time-driven invocation.
//
// The deadline only decreases — a later arm never postpones an earlier
// one — and the generation's cached earliest deadline follows the same
// rule, so both are plain stores on the owning worker. An arm at or
// below the current time leaves the entry due for the next sweep.
static inline void
device_entry_ectx_arm(
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *device_entry_ectx,
	uint64_t deadline_ns
) {
	if (deadline_ns < device_entry_ectx->deadline_ns) {
		device_entry_ectx->deadline_ns = deadline_ns;
	}
	if (deadline_ns < config_gen_ectx->nearest_deadline_ns) {
		config_gen_ectx->nearest_deadline_ns = deadline_ns;
	}
}

// The device entry whose handler invocation is currently executing.
//
// The device-handler counterpart of module_ectx_current_entry: valid
// only inside the device's own handler invocation, NULL between them.
static inline struct device_entry_ectx *
device_ectx_current_entry(struct device_ectx *device_ectx) {
	struct config_gen_ectx *config_gen_ectx =
		device_ectx->abs_config_gen_ectx;
	return config_gen_ectx == NULL ? NULL : config_gen_ectx->current_entry;
}

// The device entry whose pipeline the module currently executes in.
//
// Valid only inside the module's own handler invocation; NULL between
// invocations, so a caller outside a round has no entry to arm and
// must handle the NULL itself.
static inline struct device_entry_ectx *
module_ectx_current_entry(struct module_ectx *module_ectx) {
	struct config_gen_ectx *config_gen_ectx =
		module_ectx->abs_config_gen_ectx;
	return config_gen_ectx == NULL ? NULL : config_gen_ectx->current_entry;
}

// Route a packet to a target device's input entry, counting it as
// pending_input on the originating schedule.
//
// The entry comes from the module's device target table, so it is never
// NULL here; the packet lands on its schedule input so the next round
// picks it up. Input and output routes share the packet lineage budget;
// an exhausted budget drops on the originating schedule and increments
// the target entry's input_recirc_drop counter. The pending counters
// count every route attempt, including dropped packets.
static inline void
module_ectx_route_input(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct device_entry_ectx *entry_ectx,
	struct packet *packet
) {
	packet_front->pending_input_count += 1;
	packet_front->pending_input_bytes += packet->data_len;

	if (!packet_recirc_try_redirect(
		    packet, module_ectx->packet_recirc_limit
	    )) {
		device_entry_ectx_count_recirc_drop(entry_ectx, packet);
		packet_front_drop(packet_front, packet);
		return;
	}
	device_entry_ectx_schedule(
		module_ectx->abs_config_gen_ectx, entry_ectx, packet
	);
}

// Route a packet to a target device's output entry, counting it as
// pending_output on the originating schedule.
//
// Symmetric to module_ectx_route_input: the packet is placed on the
// target device's output-pipelines schedule.
static inline void
module_ectx_route_output(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct device_entry_ectx *entry_ectx,
	struct packet *packet
) {
	packet_front->pending_output_count += 1;
	packet_front->pending_output_bytes += packet->data_len;

	if (!packet_recirc_try_redirect(
		    packet, module_ectx->packet_recirc_limit
	    )) {
		device_entry_ectx_count_recirc_drop(entry_ectx, packet);
		packet_front_drop(packet_front, packet);
		return;
	}
	device_entry_ectx_schedule(
		module_ectx->abs_config_gen_ectx, entry_ectx, packet
	);
}

/*
 * Routes a run of consecutive packets to the target device entry, and
 * counts them as pending on the originating schedule.
 *
 * Every packet keeps the budget of the single-packet routing: one whose
 * budget is exhausted is dropped on the originating schedule and counted
 * in the target entry's recirculation drop counter, and the packets
 * still routable reach the entry in the stretches between the dropped
 * ones. The pending counters count every packet of the run. The flag
 * selects which pending counter counts it, the output one for a run
 * bound for an output entry, as the single-packet routing counts. The
 * entry scheduled is the one given, with the pipelines it holds.
 */
static inline void
module_ectx_route_run(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct device_entry_ectx *entry_ectx,
	struct packet **packets,
	uint32_t count,
	bool output
) {
	// An empty run may come as a null array, and no offset may be taken
	// from a null pointer.
	if (count == 0) {
		return;
	}

	uint64_t *pending_count = output ? &packet_front->pending_output_count
					 : &packet_front->pending_input_count;
	uint64_t *pending_bytes = output ? &packet_front->pending_output_bytes
					 : &packet_front->pending_input_bytes;
	*pending_count += count;
	*pending_bytes += packet_run_bytes(packets, count);

	uint32_t stretch = 0;
	for (uint32_t idx = 0; idx < count; ++idx) {
		struct packet *packet = packets[idx];
		if (packet_recirc_try_redirect(
			    packet, module_ectx->packet_recirc_limit
		    )) {
			++stretch;
			continue;
		}

		device_entry_ectx_schedule_run(
			module_ectx->abs_config_gen_ectx,
			entry_ectx,
			packets + idx - stretch,
			stretch
		);
		stretch = 0;
		device_entry_ectx_count_recirc_drop(entry_ectx, packet);
		packet_front_drop(packet_front, packet);
	}
	device_entry_ectx_schedule_run(
		module_ectx->abs_config_gen_ectx,
		entry_ectx,
		packets + count - stretch,
		stretch
	);
}

// Route a run of consecutive packets to a target device's input entry,
// as module_ectx_route_input routes one.
static inline void
module_ectx_route_input_run(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct device_entry_ectx *entry_ectx,
	struct packet **packets,
	uint32_t count
) {
	module_ectx_route_run(
		module_ectx, packet_front, entry_ectx, packets, count, false
	);
}

// Route a run of consecutive packets to a target device's output entry,
// as module_ectx_route_output routes one.
static inline void
module_ectx_route_output_run(
	struct module_ectx *module_ectx,
	struct packet_front *packet_front,
	struct device_entry_ectx *entry_ectx,
	struct packet **packets,
	uint32_t count
) {
	module_ectx_route_run(
		module_ectx, packet_front, entry_ectx, packets, count, true
	);
}
