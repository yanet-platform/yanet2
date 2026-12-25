#pragma once

#include <stdint.h>

struct counter_registry;
struct dp_config;

enum {
	WORKER_RX_BURST_SIZE = 32,
};

// Slot order shared with the native worker counter reader.
enum worker_stage {
	WORKER_STAGE_PREPARE,
	WORKER_STAGE_INGRESS,
	WORKER_STAGE_PIPELINE,
	WORKER_STAGE_RX,
	WORKER_STAGE_TX,
	WORKER_STAGE_REMOTE,
	WORKER_STAGE_CLEANUP,
	WORKER_STAGE_DISPOSE,
	WORKER_STAGE_COUNT,
};

static inline uint64_t
worker_stage_finish(
	uint64_t *ticks, enum worker_stage stage, uint64_t start, uint64_t end
) {
	ticks[stage] += end - start;
	return end;
}

// Registry id of each standard worker counter.
struct worker_counter_ids {
	uint64_t iterations;
	uint64_t rx;
	uint64_t tx;
	uint64_t remote_rx;
	uint64_t remote_tx;
	uint64_t rx_bursts;
	uint64_t local_tx_drops;
	uint64_t remote_tx_drops;
	uint64_t rx_chained_drops;
	uint64_t disposed;
	uint64_t rx_mempool_capacity;
	uint64_t rx_mempool_available;
	uint64_t stage_ticks;
};

// Registers the standard worker counters in an already initialised registry
// and reports the id of each one.
//
// Returns 0 on success, -1 if any counter fails to register. The ids are
// meaningful only on success.
int
worker_counters_register(
	struct counter_registry *registry, struct worker_counter_ids *ids
);

// Points every worker of an instance at its own counter storage.
//
// Call after the workers are created and their storages are spawned. The
// instance must hold one storage per worker.
void
worker_counters_bind(
	struct dp_config *dp_config, const struct worker_counter_ids *ids
);

// Returns the first slot of one counter in one worker's storage, or NULL
// when the worker index or the counter id is out of range.
//
// The slot itself lives in the shared counter storage like every bound
// one; what stays dataplane-local is the pointer a caller keeps to it,
// so a writer such as the rx pool sampler can publish gauges without
// growing the plugin-visible worker layout.
uint64_t *
worker_counter_slot(
	struct dp_config *dp_config, uint64_t worker_idx, uint64_t counter_id
);
