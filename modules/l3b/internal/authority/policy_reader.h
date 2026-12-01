#pragma once
#include "objects/l3b/api/l3b_catalogue.h"
#include "objects/l3b/api/l3b_launch_roster.h"
#include "prepared_policy.h"

struct prepared_service_descriptor {
	struct l3b_handle_descriptor base;
	struct empty_policy_program program;
};
_Static_assert(
	sizeof(struct prepared_service_descriptor) == 80,
	"prepared Service descriptor layout"
);

struct prepared_vs_descriptor {
	struct l3b_handle_descriptor base;
	struct l3b_allocation_ref front, back, policy, counters;
	uint64_t candidate_token;
	uint32_t slots, ceiling;
	struct l3b_roster_ref counter_roster;
};
_Static_assert(
	sizeof(struct prepared_vs_descriptor) == 160,
	"prepared VS descriptor layout"
);

#define L3B_COUNTER_EXTENT_FORMAT UINT64_C(0x434f554e54455201)
struct prepared_counter_extent {
	struct l3b_allocation_header allocation;
	uint64_t format, accumulation_id;
	struct l3b_allocation_ref vs, policy;
	struct l3b_roster_ref roster;
	uint32_t binding_count, words_per_worker;
	struct l3b_counter_binding bindings[];
};
_Static_assert(
	sizeof(struct prepared_counter_extent) == 88,
	"prepared counter extent layout"
);

static inline const struct l3b_policy_tag *
l3b_native_policy_tags(const struct policy_record *policy) {
	const struct native_policy_arena *arena = (const void *)policy;
	return (const void *)((const uint8_t *)arena + arena->tags_offset);
}

static inline uint64_t *
l3b_prepared_counter_values(struct prepared_counter_extent *counter) {
	return (uint64_t *)(counter->bindings + counter->binding_count);
}

static inline bool
l3b_prepared_vs_counter_view(
	struct l3b_pool_view pool,
	struct prepared_vs_descriptor *descriptor,
	struct l3b_root_guard *counter_guard,
	uint64_t worker,
	struct l3b_counter_view *view,
	struct prepared_counter_extent **resolved
) {
	if (descriptor == NULL || view == NULL || counter_guard == NULL ||
	    resolved == NULL || !descriptor->counters.location ||
	    !descriptor->counters.identity ||
	    __atomic_load_n(&counter_guard->location, __ATOMIC_SEQ_CST)) {
		return false;
	}
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, descriptor->counters.location);
	if (block == NULL) {
		return false;
	}
	__atomic_store_n(
		&counter_guard->location,
		descriptor->counters.location,
		__ATOMIC_SEQ_CST
	);
	struct prepared_counter_extent *counter =
		(void *)l3b_allocation_resolve_guarded(
			pool.layout,
			counter_guard,
			descriptor->counters,
			block->storage,
			sizeof(*counter),
			_Alignof(struct prepared_counter_extent)
		);
	if (counter == NULL ||
	    counter->allocation.identity != descriptor->counters.identity ||
	    counter->format != L3B_COUNTER_EXTENT_FORMAT ||
	    !counter->accumulation_id ||
	    memcmp(&counter->vs,
		   &descriptor->base.handle,
		   sizeof(counter->vs)) ||
	    memcmp(&counter->policy,
		   &descriptor->policy,
		   sizeof(counter->policy)) ||
	    memcmp(&counter->roster,
		   &descriptor->counter_roster,
		   sizeof(counter->roster)) ||
	    !l3b_intent_claim_matches(
		    pool,
		    block - pool.blocks,
		    descriptor->counters,
		    descriptor->base.header.operation
	    ) ||
	    counter->binding_count > (UINT32_MAX - 1) / 2 ||
	    counter->words_per_worker != 1 + 2 * counter->binding_count) {
		l3b_root_guard_release(counter_guard);
		return false;
	}
	size_t binding_bytes =
		(size_t)counter->binding_count * sizeof(counter->bindings[0]);
	if (binding_bytes > block->storage.bytes - sizeof(*counter)) {
		l3b_root_guard_release(counter_guard);
		return false;
	}
	size_t header_bytes = sizeof(*counter) + binding_bytes;
	uint64_t words = counter->words_per_worker;
	if (counter->roster.count == 0 ||
	    words > (block->storage.bytes - header_bytes) / sizeof(uint64_t) ||
	    counter->roster.count > (block->storage.bytes - header_bytes) /
					    sizeof(uint64_t) / words) {
		l3b_root_guard_release(counter_guard);
		return false;
	}
	uint64_t first = counter->roster.identity + 2;
	if (worker < first || (worker - first) % 2 != 0) {
		l3b_root_guard_release(counter_guard);
		return false;
	}
	uint64_t worker_index = (worker - first) / 2;
	if (worker_index >= counter->roster.count) {
		l3b_root_guard_release(counter_guard);
		return false;
	}
	for (uint32_t index = 0; index < counter->binding_count; ++index) {
		const struct l3b_counter_binding *binding =
			counter->bindings + index;
		if (binding->counter_id != index ||
		    binding->generation != counter->accumulation_id ||
		    binding->offset != 1 + 2 * (uint64_t)index ||
		    binding->size != 2 || binding->tag[0] == '\0' ||
		    strnlen(binding->tag, COUNTER_NAME_LEN) >=
			    COUNTER_NAME_LEN) {
			l3b_root_guard_release(counter_guard);
			return false;
		}
	}
	*view = (struct l3b_counter_view){
		.values = l3b_prepared_counter_values(counter) +
			  worker_index * words,
		.value_count = words,
		.generation = counter->accumulation_id,
	};
	*resolved = counter;
	return true;
}

enum l3b_policy_presence {
	L3B_POLICY_UNKNOWN,
	L3B_POLICY_ABSENT,
	L3B_POLICY_PRESENT
};
struct l3b_policy_read {
	enum l3b_policy_presence state;
	const struct policy_record *record;
	size_t extent;
	struct l3b_root_guard *pin;
};

// Enrolled reader keeps the exact VS descriptor generation guarded until after
// release. policy_guard is an independent, exclusively owned roster cell. No
// pointers escape release.
static inline struct l3b_policy_read
l3b_policy_acquire(
	struct l3b_pool_view pool,
	const struct l3b_root_guard *descriptor_guard,
	struct l3b_allocation_ref descriptor,
	struct l3b_allocation_ref expected,
	struct l3b_root_guard *policy_guard
) {
	struct l3b_policy_read unknown = {.state = L3B_POLICY_UNKNOWN};
	if (!pool.blocks || pool.count <= 1 ||
	    !l3b_layout_has_guard(pool.layout, descriptor_guard) ||
	    !l3b_layout_has_guard(pool.layout, policy_guard) ||
	    descriptor_guard == policy_guard ||
	    __atomic_load_n(&policy_guard->location, __ATOMIC_SEQ_CST)) {
		return unknown;
	}
	const struct l3b_pool_block *block =
		l3b_pool_find_block(pool, descriptor.location);
	if (!block) {
		return unknown;
	}
	const struct prepared_vs_descriptor *vs =
		l3b_allocation_resolve_guarded(
			pool.layout,
			descriptor_guard,
			descriptor,
			block->storage,
			sizeof(*vs),
			_Alignof(struct prepared_vs_descriptor)
		);
	if (!vs || vs->base.kind != L3B_CATALOGUE_VIRTUAL_SERVICE ||
	    vs->base.tag != L3B_HANDLE_DESCRIPTOR_TAG ||
	    vs->candidate_token != descriptor.identity ||
	    !vs->base.header.operation ||
	    !l3b_intent_claim_matches(
		    pool,
		    block - pool.blocks,
		    descriptor,
		    vs->base.header.operation
	    ) ||
	    vs->policy.location != expected.location ||
	    vs->policy.identity != expected.identity) {
		return unknown;
	}
	if (!expected.location && !expected.identity) {
		return (struct l3b_policy_read){.state = L3B_POLICY_ABSENT};
	}
	if (!expected.identity || !expected.location ||
	    expected.location != pool.blocks[1].storage.offset) {
		return unknown;
	}
	__atomic_store_n(
		&policy_guard->location, expected.location, __ATOMIC_SEQ_CST
	);
	const struct l3b_layout_extent storage = pool.blocks[1].storage;
	const struct policy_record *p = l3b_allocation_resolve_guarded(
		pool.layout,
		policy_guard,
		expected,
		storage,
		sizeof(*p),
		_Alignof(struct native_policy_arena)
	);
	struct empty_policy_program program;
	if (!p || !l3b_intent_claim_matches(pool, 1, expected, 0) ||
	    !compile_empty_policy(p, storage.bytes, expected, &program)) {
		l3b_root_guard_release(policy_guard);
		return unknown;
	}
	return (struct l3b_policy_read){
		L3B_POLICY_PRESENT, p, storage.bytes, policy_guard
	};
}

static inline void
l3b_policy_release(struct l3b_policy_read *read) {
	if (read->pin) {
		l3b_root_guard_release(read->pin);
	}
	*read = (struct l3b_policy_read){.state = L3B_POLICY_UNKNOWN};
}

struct l3b_current_policy_read {
	struct l3b_policy_read policy;
	struct empty_policy_program program;
	struct prepared_vs_descriptor *vs;
	size_t vs_extent;
	struct prepared_counter_extent *counter;
	struct l3b_root_guard *counter_pin;
	struct l3b_root_guard *vs_descriptor_pin;
	struct l3b_root_guard *service_pin;
	struct l3b_root_guard *service_descriptor_pin;
};

static inline void
l3b_current_policy_release(struct l3b_current_policy_read *read) {
	if (read->counter_pin) {
		l3b_root_guard_release(read->counter_pin);
	}
	l3b_policy_release(&read->policy);
	if (read->service_descriptor_pin) {
		l3b_root_guard_release(read->service_descriptor_pin);
	}
	if (read->service_pin) {
		l3b_root_guard_release(read->service_pin);
	}
	if (read->vs_descriptor_pin) {
		l3b_root_guard_release(read->vs_descriptor_pin);
	}
	*read = (struct l3b_current_policy_read){0};
}

// The enrolled caller retains the VS handle and owns five vacant guards.
// Both descriptors and the parent survive policy evaluation and counter use.
static inline struct l3b_current_policy_read
l3b_current_policy_acquire(
	struct l3b_pool_view pool,
	const struct l3b_root_guard *vs_guard,
	struct l3b_allocation_ref vs_ref,
	struct l3b_root_guard *const guards[static 5]
) {
	struct l3b_current_policy_read read = {0};
	if (!pool.blocks || !l3b_layout_has_guard(pool.layout, vs_guard)) {
		return read;
	}
	for (size_t i = 0; i < 5; ++i) {
		if (!l3b_layout_has_guard(pool.layout, guards[i]) ||
		    guards[i] == vs_guard ||
		    __atomic_load_n(&guards[i]->location, __ATOMIC_SEQ_CST)) {
			return read;
		}
		for (size_t j = 0; j < i; ++j) {
			if (guards[i] == guards[j]) {
				return read;
			}
		}
	}
	const struct l3b_pool_block *vs_block =
		l3b_pool_find_block(pool, vs_ref.location);
	const struct l3b_handle *vs =
		vs_block ? l3b_allocation_resolve_guarded(
				   pool.layout,
				   vs_guard,
				   vs_ref,
				   vs_block->storage,
				   sizeof(*vs),
				   _Alignof(struct l3b_handle)
			   )
			 : NULL;
	if (!vs || vs->tag != L3B_HANDLE_TAG ||
	    vs->kind != L3B_CATALOGUE_VIRTUAL_SERVICE ||
	    !l3b_intent_claim_matches(
		    pool, vs_block - pool.blocks, vs_ref, 0
	    )) {
		return read;
	}
	const struct l3b_descriptor_read vs_descriptor =
		l3b_handle_acquire_descriptor(
			pool, vs_guard, vs_ref, guards[0]
		);
	if (vs_descriptor.result != L3B_ROOT_ACQUIRED) {
		goto unavailable;
	}
	read.vs_descriptor_pin = guards[0];
	if (vs_descriptor.block->storage.bytes <
	    sizeof(struct prepared_vs_descriptor)) {
		goto unavailable;
	}
	read.vs = (void *)vs_descriptor.header;
	read.vs_extent = vs_descriptor.block->storage.bytes;
	if (read.vs->candidate_token != vs_descriptor.ref.identity ||
	    read.vs->base.header.operation == 0 ||
	    !l3b_intent_claim_matches(
		    pool,
		    vs_descriptor.block - pool.blocks,
		    vs_descriptor.ref,
		    read.vs->base.header.operation
	    )) {
		goto unavailable;
	}
	const struct l3b_pool_block *parent_block =
		l3b_pool_find_block(pool, vs->parent.location);
	if (!parent_block || !l3b_handle_acquire_parent(
				     pool,
				     vs_guard,
				     vs_ref,
				     vs_block - pool.blocks,
				     guards[1],
				     parent_block - pool.blocks
			     )) {
		goto unavailable;
	}
	read.service_pin = guards[1];
	const struct l3b_descriptor_read descriptor =
		l3b_handle_acquire_descriptor(
			pool, guards[1], vs->parent, guards[2]
		);
	if (descriptor.result != L3B_ROOT_ACQUIRED) {
		goto unavailable;
	}
	read.service_descriptor_pin = guards[2];
	if (descriptor.block->storage.bytes <
	    sizeof(struct prepared_service_descriptor)) {
		goto unavailable;
	}
	const struct prepared_service_descriptor *service =
		(const void *)descriptor.header;
	if (service->base.header.operation == 0 ||
	    !l3b_intent_claim_matches(
		    pool,
		    descriptor.block - pool.blocks,
		    descriptor.ref,
		    service->base.header.operation
	    )) {
		goto unavailable;
	}
	const struct l3b_allocation_ref binding = service->program.binding;
	if (binding.location != read.vs->policy.location ||
	    binding.identity != read.vs->policy.identity) {
		goto unavailable;
	}
	if (!binding.location && !binding.identity) {
		if (service->program.no_match_action ||
		    service->program.counter_words_per_worker) {
			goto unavailable;
		}
		read.policy.state = L3B_POLICY_ABSENT;
		return read;
	}
	const struct l3b_pool_block *policy_block =
		l3b_pool_find_block(pool, binding.location);
	if (!binding.identity || !policy_block) {
		goto unavailable;
	}
	__atomic_store_n(
		&guards[3]->location, binding.location, __ATOMIC_SEQ_CST
	);
	read.policy.pin = guards[3];
	const struct policy_record *policy = l3b_allocation_resolve_guarded(
		pool.layout,
		guards[3],
		binding,
		policy_block->storage,
		sizeof(*policy),
		_Alignof(struct native_policy_arena)
	);
	if (!policy ||
	    !l3b_intent_claim_matches(
		    pool, policy_block - pool.blocks, binding, 0
	    ) ||
	    !compile_empty_policy(
		    policy, policy_block->storage.bytes, binding, &read.program
	    ) ||
	    read.program.no_match_action != service->program.no_match_action ||
	    read.program.counter_words_per_worker !=
		    service->program.counter_words_per_worker) {
		goto unavailable;
	}
	read.policy.state = L3B_POLICY_PRESENT;
	read.policy.record = policy;
	read.policy.extent = policy_block->storage.bytes;
	return read;

unavailable:
	l3b_current_policy_release(&read);
	return read;
}
