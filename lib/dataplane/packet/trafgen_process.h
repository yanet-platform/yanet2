#pragma once
#include "common/container_of.h"
#include "common/memory_address.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/packet/trafgen_replay.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/dataplane/pipeline/schedule.h"
#include "lib/dataplane/worker/worker.h"
#include <rte_mbuf.h>
#include <rte_memcpy.h>
#include <stdint.h>
#define TRAFGEN_NS_PER_SEC 1000000000ULL

#define TRAFGEN_MAX_BURST 1024

// Emit one frame, consuming no credit on pool exhaustion.
//
// Returns 0 on success, -1 when the mbuf pool is exhausted (caller should stop
// the current burst) and 1 when the frame is malformed (caller should skip it).
static int
trafgen_emit_frame(
	struct dp_worker *dp_worker,
	struct trafgen_replay *config,
	struct packet_front *packet_front,
	uint32_t frame_idx
) {
	const uint8_t *frames = ADDR_OF(&config->frames);
	const uint32_t *offsets = ADDR_OF(&config->frame_offsets);
	const uint32_t *lengths = ADDR_OF(&config->frame_lengths);

	uint32_t len = lengths[frame_idx];

	// DPDK reserves tailroom using a 16-bit length. Reject longer
	// frames before a truncated reservation could underallocate.
	if (len > UINT16_MAX) {
		return 1;
	}

	struct packet *packet = worker_packet_alloc(dp_worker);
	if (packet == NULL) {
		return -1;
	}

	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	char *data = rte_pktmbuf_append(mbuf, len);
	if (data == NULL) {
		worker_packet_free(packet);
		return 1;
	}
	rte_memcpy(data, frames + offsets[frame_idx], len);

	if (parse_packet(packet)) {
		worker_packet_free(packet);
		return 1;
	}

	packet_front_output(packet_front, packet);
	return 0;
}

// Each worker advances its own bucket and re-arms the entry even on idle
// rounds.
static inline void
trafgen_run(
	struct dp_worker *dp_worker,
	struct trafgen_replay *config,
	struct packet_front *packet_front,
	struct config_gen_ectx *generation,
	struct device_entry_ectx *entry
) {
	packet_front_pass(packet_front);

	if (config->frame_count == 0 || config->rate_pps == 0 ||
	    dp_worker->idx >= config->worker_count) {
		return;
	}

	struct trafgen_worker_state *state =
		ADDR_OF(&config->worker_states) + dp_worker->idx;

	// Charging for all workers gives each an equal share of the rate.
	uint64_t threshold = TRAFGEN_NS_PER_SEC * config->worker_count;
	uint64_t rate = config->rate_pps;

	uint64_t now = dp_worker->current_time;

	uint64_t credit = state->credit;
	uint64_t cursor = state->cursor;
	if (state->last_time == 0) {
		// First tick after (re)load: anchor the clock, emit nothing.
		state->last_time = now;
	} else {
		uint64_t elapsed =
			now > state->last_time ? now - state->last_time : 0;
		state->last_time = now;

		uint64_t max_burst = TRAFGEN_MAX_BURST;
		uint64_t credit_cap = threshold * max_burst;

		// Saturate before multiplying to avoid wrapping after a long
		// idle period.
		credit = elapsed > (credit_cap - credit) / rate
				 ? credit_cap
				 : credit + elapsed * rate;

		uint64_t emitted = 0;
		while (credit >= threshold && emitted < max_burst) {
			uint32_t frame_idx = cursor % config->frame_count;
			cursor += 1;

			int rc = trafgen_emit_frame(
				dp_worker, config, packet_front, frame_idx
			);
			if (rc < 0) {
				// Mbuf pool exhausted; keep the unspent credit.
				break;
			}
			credit -= threshold;
			emitted += 1;
		}
	}

	state->cursor = cursor;
	state->credit = credit;

	// Wake when the bucket can afford its next packet.
	//
	// A full bucket after an allocation failure retries on the next round.
	// Direct invocations outside a worker round have no entry to arm.

	if (entry != NULL) {
		uint64_t remaining =
			credit < threshold ? threshold - credit : 0;
		uint64_t delay = remaining / rate + (remaining % rate != 0);
		device_entry_ectx_arm(generation, entry, now + delay);
	}
}
