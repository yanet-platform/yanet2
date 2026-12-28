#pragma once

#include "dataplane_ut.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/dataplane/config/plugin_loader.h"

struct dp_worker;
struct config_gen_ectx;

// On refusal, release the entire input and leave both result lists empty.
bool
dataplane_ut_admit_round(
	struct dataplane_ut *ut,
	struct packet_list *input,
	struct dataplane_ut_round_result *result
);

// Take the helper's packet list and split it once for all subsequent
// rounds. A zero burst size keeps the whole list in one worker call.
int
dataplane_ut_batch_take_bursts(
	struct dataplane_ut_batch *batch,
	struct packet_list *input,
	size_t burst_size,
	uint64_t burst_time_step_ns
);

// Only the current thread observes the script, until cleared with NULL.
struct dataplane_ut_clock {
	const uint64_t *samples;
	uint64_t reads;
	uint64_t checkpoints;
	uint64_t gate;
	void (*on_gate)(void);
};

void
dataplane_ut_set_clock(struct dataplane_ut_clock *script);

// The caller excludes delivery and gives each lane a distinct worker.
void
dataplane_ut_run_locked(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result
);

struct dataplane_ut_stage_round {
	uint64_t generation;
	uint64_t iteration;
};

struct dataplane_ut {
	void *arena;
	size_t arena_size;
	size_t arena_map_size;
	// Backing memfd owned by the harness when storage is self-allocated,
	// or -1 when the caller supplied storage.
	int storage_fd;
	// Whether the harness allocated the arena and frees it, rather than
	// its caller owning it.
	bool owns_arena;
	// Shared-memory handle over the arena, handed out to agents.
	//
	// Owned by the harness: it is never detached, because the arena is
	// memory that the harness or its caller frees.
	struct yanet_shm shm;
	struct dp_config *dp_config;
	struct cp_config *cp_config;
	struct agent *agent;
	struct rte_mempool *mempool;
	// The allocator of the packets of no pool, NULL for the heap.
	struct block_allocator *packet_allocator;
	uint64_t mock_time_ns;
	struct plugin_registry plugins;
	struct dataplane_ut_stage_round *stage_rounds;
};
