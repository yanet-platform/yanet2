#include "bootstrap.h"

#include "common/memory.h"
#include "common/memory_address.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/packet/packet.h"

bool
dp_storage_layout_valid(
	const void *storage, size_t dp_memory, size_t cp_memory
) {
	return (uintptr_t)storage % _Alignof(struct dp_config) == 0 &&
	       dp_memory >= sizeof(struct dp_config) &&
	       dp_memory % _Alignof(struct cp_config) == 0 &&
	       cp_memory >= sizeof(struct cp_config);
}

int
dp_storage_init(
	uint32_t numa_idx,
	uint32_t instance_idx,
	void *storage,
	size_t dp_memory,
	size_t cp_memory,
	struct dp_config **res_dp_config,
	struct cp_config **res_cp_config
) {
	if (!dp_storage_layout_valid(storage, dp_memory, cp_memory)) {
		return -1;
	}

	struct dp_config *dp_config = (struct dp_config *)storage;

	dp_config->numa_idx = numa_idx;
	dp_config->instance_idx = instance_idx;
	dp_config->packet_recirc_limit = PACKET_RECIRC_LIMIT_DEFAULT;
	dp_config->storage_size = dp_memory + cp_memory;

	block_allocator_init(&dp_config->block_allocator);
	block_allocator_put_arena(
		&dp_config->block_allocator,
		storage + sizeof(struct dp_config),
		dp_memory - sizeof(struct dp_config)
	);
	memory_context_init(
		&dp_config->memory_context, "dp", &dp_config->block_allocator
	);

	dp_config->config_lock = 0;

	// Nothing is committed into a fresh zone; the record starts at
	// none.
	dp_config->completed_gen = 0;
	dp_config->committed_gen_seq = 0;
	dp_config->committed_gen = NULL;

	dp_config->dp_modules = NULL;
	dp_config->module_count = 0;

	dp_config->dp_objects = NULL;
	dp_config->object_count = 0;

	dp_config->workers = NULL;
	dp_config->worker_count = 0;
	dp_config->vmap_page_size = 0;
	dp_config->abs_vmap_zone = NULL;

	struct cp_config *cp_config =
		(struct cp_config *)((uintptr_t)storage + dp_memory);

	// The lock is taken and released inside this routine: callers pair
	// their own control-plane mutations themselves. Nobody else can
	// reach the zone before readiness is published, so the pair is
	// uncontended discipline rather than exclusion.
	cp_config_lock(cp_config);

	block_allocator_init(&cp_config->block_allocator);
	block_allocator_put_arena(
		&cp_config->block_allocator,
		storage + dp_memory + sizeof(struct cp_config),
		cp_memory - sizeof(struct cp_config)
	);
	memory_context_init(
		&cp_config->memory_context, "cp", &cp_config->block_allocator
	);

	memory_context_init_from(
		&cp_config->ectx_memory_context,
		&cp_config->memory_context,
		"ectx"
	);

	memory_context_init_from(
		&cp_config->counter_storage_memory_context,
		&cp_config->memory_context,
		"counter_storage"
	);

	// FIXME: cp_config bootstrap routine
	struct cp_agent_registry *cp_agent_registry =
		(struct cp_agent_registry *)memory_balloc(
			&cp_config->memory_context,
			sizeof(struct cp_agent_registry)
		);
	cp_agent_registry->count = 0;
	SET_OFFSET_OF(&cp_config->agent_registry, cp_agent_registry);

	// The publication and agent locks start unlocked; freshly created
	// zones arrive zeroed, so this only keeps hand-built test zones
	// honest.
	spinlock_init(&cp_config->gen_lock);
	spinlock_init(&cp_config->agent_lock);
	cp_config->proposal = NULL;
	cp_config->last_attachment_id = 0;

	SET_OFFSET_OF(&dp_config->cp_config, cp_config);
	SET_OFFSET_OF(&cp_config->dp_config, dp_config);

	cp_config_unlock(cp_config);

	*res_dp_config = dp_config;
	*res_cp_config = cp_config;

	return 0;
}

void
dp_config_mark_ready(struct dp_config *dp_config) {
	__atomic_store_n(
		&dp_config->ready_magic, DP_CONFIG_READY_MAGIC, __ATOMIC_RELEASE
	);
}
