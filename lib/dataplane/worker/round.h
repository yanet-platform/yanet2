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

static inline void
worker_object_request(struct worker_round round) {
	struct config_gen_ectx *root = round.config_gen_ectx;
	if (!__atomic_load_n(&root->pending_object, __ATOMIC_RELAXED)) {
		return;
	}
	uint64_t request =
		__atomic_exchange_n(&root->pending_object, 0, __ATOMIC_ACQUIRE);
	struct object_ectx *context =
		config_gen_ectx_get_object(root, request - 1);
	if (!context || !context->abs_cp_object) {
		return;
	}
	struct cp_config_gen *generation = ADDR_OF(&root->cp_config_gen);
	struct dp_config *config = ADDR_OF(&generation->dp_config);
	uint64_t idx = context->abs_cp_object->dp_object_idx;
	if (idx < config->object_count) {
		struct dp_object *objects = ADDR_OF(&config->dp_objects);
		if (objects[idx].request_handler) {
			objects[idx].request_handler(context, round.gen);
		}
	}
}

// Prepare the worker state that precedes packet processing.
//
// The caller evaluates current_time_ns before entering this helper. The
// release acknowledgement and iteration increment retain production
// ordering.
static inline struct worker_round
worker_round_prepare(struct dp_worker *dp_worker, uint64_t current_time_ns) {
	// Only the request issued after the head store can be acknowledged.
	uint32_t requested = 1;
	if (__atomic_load_n(&dp_worker->growth_fence, __ATOMIC_RELAXED) ==
	    requested) {
		__atomic_compare_exchange_n(
			&dp_worker->growth_fence,
			&requested,
			0,
			false,
			__ATOMIC_SEQ_CST,
			__ATOMIC_RELAXED
		);
	}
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
		worker_object_request(round);
	}

	return round;
}
