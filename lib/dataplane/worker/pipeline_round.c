#include "pipeline_round.h"
#include "pipeline_ready.h"

#include <stdbool.h>

#include "common/container_of.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/pipeline.h"
#include "lib/dataplane/pipeline/schedule.h"

static inline void
counter_add_packets_bytes(
	struct counter_value_handle *counter, int64_t packets, int64_t bytes
) {
	if (packets == 0) {
		return;
	}

	uint64_t *values = counter_handle_get_value(counter);
	values[0] += packets;
	values[1] += bytes;
}

bool
worker_entry_terminal_egress(
	struct config_gen_ectx *config_gen_ectx,
	struct device_entry_ectx *entry_ectx,
	struct packet_front *packet_front
) {
	// The whole entry shares one egress: its device resolves through the
	// backing table once, and every packet finishing here is bound for
	// that port or, with no port behind the device, for the drop list.
	// Either way the output list moves whole, in one step: nothing here
	// reads a packet, so the packets keep their order and no link is
	// rewritten on the way.
	if (packet_front->output.first == NULL) {
		return false;
	}

	uint16_t port = UINT16_MAX;
	if (entry_ectx->device_id < config_gen_ectx->device_count) {
		port = config_gen_ectx
			       ->abs_egress_backing[entry_ectx->device_id];
	}
	if (port != UINT16_MAX) {
		packet_list_concat(
			config_gen_ectx->abs_tx_buckets + port,
			&packet_front->output
		);
		packet_front->output_count = 0;
		packet_front->output_bytes = 0;
		return true;
	}

	// The front's byte total is the sum over the list: every producer
	// counts a packet as it appends it.
	uint64_t dropped_packets = packet_front->output_count;
	uint64_t dropped_bytes = packet_front->output_bytes;
	packet_front_drop_output(packet_front);

	counter_add_packets_bytes(
		device_entry_ectx_counter(
			entry_ectx, device_entry_counter_drop
		),
		dropped_packets,
		dropped_bytes
	);
	// The entry's accounting already counted these packets as handed to
	// the next stage; a terminal drop means they never reach transmit,
	// so the transmit side of the accounting gives them back.
	counter_add_packets_bytes(
		device_entry_ectx_counter(entry_ectx, device_entry_counter_tx),
		-(int64_t)dropped_packets,
		-(int64_t)dropped_bytes
	);

	return false;
}

// Runs only when the cached earliest deadline is due, so an idle round
// pays one comparison; see pipeline_round.h for the full contract.
void
worker_pipeline_round_arm_due(
	struct config_gen_ectx *config_gen_ectx, uint64_t current_time_ns
) {
	if (current_time_ns < config_gen_ectx->nearest_deadline_ns) {
		return;
	}

	struct rlist *home = &config_gen_ectx->entry_list;
	uint64_t nearest = DEVICE_ENTRY_DEADLINE_NEVER;
	struct rlist *node = rlist_first(home);
	while (node != home) {
		struct rlist *next = node->next;
		struct device_entry_ectx *device_entry_ectx = container_of(
			node, struct device_entry_ectx, schedule_node
		);

		if (device_entry_ectx->deadline_ns <= current_time_ns) {
			device_entry_ectx_move_ready(
				config_gen_ectx, device_entry_ectx
			);
		} else if (device_entry_ectx->deadline_ns < nearest) {
			nearest = device_entry_ectx->deadline_ns;
		}

		node = next;
	}

	config_gen_ectx->nearest_deadline_ns = nearest;
}

bool
worker_pipeline_round(
	struct dp_worker *dp_worker, struct config_gen_ectx *config_gen_ectx
) {
	// The round runs on the generation context's scratch front: it is
	// also the final drop list the chains splice their finished drop
	// lists into, so the caller must be the context's owner and drain
	// the front before the next round.
	struct packet_front *packet_front = &config_gen_ectx->packet_front;

	worker_pipeline_round_arm_due(config_gen_ectx, dp_worker->current_time);

	return worker_pipeline_round_process_ready(
		dp_worker, config_gen_ectx, packet_front
	);
}
