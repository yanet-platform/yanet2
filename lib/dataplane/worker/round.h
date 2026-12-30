#pragma once

#include "common/memory_address.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/pipeline/schedule.h"

// State shared by the preparation and processing parts of one worker round.
struct worker_round {
	// The context the round snapshotted, and the generation it
	// acknowledges: the number of the generation the context belongs to.
	struct config_gen_ectx *config_gen_ectx;
	uint64_t gen;
};

// Prepare the worker state that precedes packet processing.
//
// The caller evaluates current_time_ns before entering this helper. The
// release acknowledgement and iteration increment retain production
// ordering.
static inline struct worker_round
worker_round_prepare(struct dp_worker *dp_worker, uint64_t current_time_ns) {
	__atomic_store_n(
		&dp_worker->current_time, current_time_ns, __ATOMIC_RELAXED
	);

	// The round acknowledges the generation of the context it actually
	// snapshotted.
	//
	// The release store orders the previous round's uses of a retired
	// context before the acknowledgement that permits its reclamation;
	// a NULL context acknowledges zero, the pre-configuration state.
	// The number is the context's own, so the round does not reach into
	// the control-plane generation for it.
	struct config_gen_ectx *config_gen_ectx =
		ATOMIC_ADDR_OF(&dp_worker->config_gen_ectx);
	uint64_t acknowledged_gen = 0;
	if (config_gen_ectx != NULL) {
		acknowledged_gen = config_gen_ectx->gen;
		if (!config_gen_ectx->schedules_ready) {
			stage_counters_switch(ADDR_OF(
				&config_gen_ectx->counter_storage_registry
			));
		}
	}
	struct worker_round round = {
		.gen = acknowledged_gen,
		.config_gen_ectx = config_gen_ectx,
	};
	__atomic_store_n(&dp_worker->gen, acknowledged_gen, __ATOMIC_RELEASE);
	*dp_worker->iterations += 1;

	// First-build the worklists before any packet is scheduled onto
	// them; later preparations do nothing, the round drains the
	// worklists itself.
	if (round.config_gen_ectx != NULL) {
		config_gen_ectx_schedules_prepare(round.config_gen_ectx);
	}

	return round;
}
