#pragma once

#include "common/spinlock.h"
#include "lib/controlplane/config/cp_counter.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/pipeline/econtext.h"

// All workers share one packet process. A stripe serializes overlapping
// generations, including a change of the first contributing position.
static struct {
	struct spinlock lock;
} __attribute__((aligned(64))) l3b_writer[256];

struct l3b_counts {
	struct cp_config_gen *generation;
	struct counter_storage *local;
	struct cp_object *object;
	struct cp_module *module;
};

struct l3b_event {
	uint64_t first, width;
	uint64_t id[3], bytes[3];
	unsigned count;
};

// A round protects its own generation and the one replacing it until
// this worker acknowledges the replacement. Resolve only shared cells.
struct l3b_contributors {
	struct cp_config_gen *generation;
	struct counter_registry *registry;
	struct cp_object *object;
	struct cp_counter_storage *positions;
	uint32_t head;
	uint64_t limit;
};

static inline bool
l3b_counter_chunks_valid(const struct counter_registry *registry) {
	return ADDR_OF(&registry->name_chunks) &&
	       registry->name_chunk_count <= registry->name_chunk_capacity &&
	       registry->count <=
		       registry->name_chunk_count * COUNTER_NAME_CHUNK_LEN;
}

static inline uint64_t *
l3b_cell(struct counter_storage *storage, uint64_t id) {
	struct counter_registry *registry = ADDR_OF(&storage->registry);
	if (!registry || id >= registry->count ||
	    !l3b_counter_chunks_valid(registry)) {
		return NULL;
	}
	struct counter *name = counter_registry_get(registry, id);
	if (name->size != 2 || !(name->flags & COUNTER_FLAG_MANAGED_PAIR)) {
		return NULL;
	}
	struct counter_value_handle **handles =
		ADDR_OF(&storage->counter_value_handles);
	return handles ? (uint64_t *)ADDR_OF(handles + id) : NULL;
}

static inline bool
l3b_contributors(
	struct l3b_contributors *set,
	struct l3b_counts owner,
	struct l3b_event *event,
	uint64_t hash
) {
	struct cp_config_gen *gen =
		cp_config_current_gen(ADDR_OF(&owner.generation->cp_config));
	if (!gen || !gen->config_gen_ectx_count) {
		return false;
	}
	set->generation = gen;
	struct counter_registry *original = ADDR_OF(&owner.local->registry);
	if (owner.object) {
		struct cp_object *object = owner.object;
		if (gen != owner.generation) {
			object = cp_config_gen_lookup_object(
				gen, object->type, object->name
			);
		}
		if (!object) {
			return false;
		}
		set->object = object;
		set->registry = &object->counter_registry;
	} else {
		struct cp_module *module = owner.module;
		if (gen != owner.generation) {
			module = cp_config_gen_lookup_module(
				gen, module->type, module->name
			);
		}
		if (!module) {
			return false;
		}
		set->registry = &module->counter_registry;
		struct config_gen_ectx *root =
			cp_config_gen_worker_ectx(gen, 0);
		if (!root) {
			return false;
		}
		struct cp_config_counter_storage_registry *all =
			ADDR_OF(&root->counter_storage_registry);
		if (!all || !all->count || all->count > all->capacity) {
			return false;
		}
		set->positions = ADDR_OF(&all->items);
		if (!set->positions) {
			return false;
		}
		set->limit = all->count;
		set->head = set->positions[hash % all->count].position_bucket;
	}
	if (!l3b_counter_chunks_valid(set->registry)) {
		return false;
	}
	if (original != set->registry) {
		if (!original || event->first >= original->count ||
		    !l3b_counter_chunks_valid(original)) {
			return false;
		}
		uint64_t first = counter_registry_lookup_index(
			set->registry,
			counter_registry_get(original, event->first)->name
		);
		if (first >= set->registry->count ||
		    event->width > set->registry->count - first ||
		    event->width > original->count - event->first) {
			return false;
		}
		for (uint64_t idx = 0; idx < event->width; idx++) {
			struct counter *next = counter_registry_get(
				set->registry, first + idx
			);
			struct counter *old = counter_registry_get(
				original, event->first + idx
			);
			if (next->age || strcmp(next->name, old->name)) {
				return false;
			}
		}
		for (unsigned idx = 0; idx < event->count; idx++) {
			event->id[idx] =
				first + (event->id[idx] - event->first);
		}
		event->first = first;
	}
	return event->first < set->registry->count &&
	       event->width <= set->registry->count - event->first;
}

struct l3b_iterator {
	uint64_t worker, remaining;
	uint64_t seen, expected;
	uint32_t link;
};

static inline struct l3b_iterator
l3b_start(const struct l3b_contributors *set) {
	return (struct l3b_iterator){.link = set->head, .remaining = set->limit
	};
}

static inline struct counter_storage *
l3b_next(const struct l3b_contributors *set, struct l3b_iterator *it) {
	while (it->worker < set->generation->config_gen_ectx_count) {
		struct config_gen_ectx *root =
			cp_config_gen_worker_ectx(set->generation, it->worker);
		if (!root || ADDR_OF(&root->cp_config_gen) != set->generation) {
			return NULL;
		}
		struct cp_config_counter_storage_registry *all =
			ADDR_OF(&root->counter_storage_registry);
		if (!all || !ADDR_OF(&all->items) ||
		    all->count > all->capacity) {
			return NULL;
		}
		if (set->object) {
			struct counter_storage *storage =
				cp_config_counter_storage_registry_lookup_object(
					all,
					set->object->type,
					set->object->name
				);
			if (!storage ||
			    ADDR_OF(&storage->registry) != set->registry) {
				return NULL;
			}
			++it->worker;
			return storage;
		}
		while (it->link) {
			if (it->link > all->count || it->link > set->limit ||
			    !it->remaining--) {
				return NULL;
			}
			uint32_t idx = it->link - 1;
			it->link = set->positions[idx].position_next;
			struct cp_counter_storage *item =
				ADDR_OF(&all->items) + idx;
			struct counter_storage *storage =
				ADDR_OF(&item->storage);
			if (storage &&
			    ADDR_OF(&storage->registry) == set->registry) {
				if (!it->expected) {
					it->expected = item->position_count;
				}
				if (item->position_count != it->expected ||
				    ++it->seen > it->expected) {
					return NULL;
				}
				return storage;
			}
		}
		if (!it->expected || it->seen != it->expected) {
			return NULL;
		}
		it->seen = 0;
		++it->worker;
		it->link = set->head;
		it->remaining = set->limit;
	}
	return NULL;
}

static inline uint64_t
l3b_word(uint64_t *word) {
	return __atomic_load_n(word, __ATOMIC_RELAXED);
}

static inline void
l3b_store(uint64_t *word, uint64_t value) {
	__atomic_store_n(word, value, __ATOMIC_RELAXED);
}

// Losing the head handle must not hide a missed event on reconnection.
// Resolve the original managed slot from the pinned pool, not the handle.
static inline void
l3b_missed(struct counter_storage *storage, uint64_t first) {
	struct counter_registry *registry = ADDR_OF(&storage->registry);
	if (!registry || first >= registry->count ||
	    !l3b_counter_chunks_valid(registry)) {
		return;
	}
	struct counter *name = counter_registry_get(registry, first);
	if (name->size != 2 || !(name->flags & COUNTER_FLAG_MANAGED_PAIR)) {
		return;
	}
	const uint64_t power = __builtin_ctz(COUNTER_MANAGED_WORDS);
	struct counter_storage_pool *pool = &storage->pools[power];
	struct counter_storage_block **blocks = ADDR_OF(&pool->blocks);
	if (!blocks || !pool->block_count || !ADDR_OF(blocks) ||
	    name->offset % (COUNTER_MANAGED_WORDS * sizeof(uint64_t))) {
		return;
	}
	struct counter_storage_page *first_page =
		ADDR_OF(&ADDR_OF(blocks)->pages);
	if (!first_page) {
		return;
	}
	uint64_t offset =
		counter_storage_line_offset(first_page, power) + name->offset;
	uint64_t index = offset / COUNTER_STORAGE_PAGE_SIZE;
	if (offset < name->offset || index >= pool->block_count) {
		return;
	}
	struct counter_storage_block *block = ADDR_OF(blocks + index);
	struct counter_storage_page *page =
		block ? ADDR_OF(&block->pages) : NULL;
	if (page) {
		uint64_t *head =
			&page->values
				 [(offset % COUNTER_STORAGE_PAGE_SIZE) /
				  sizeof(uint64_t)];
		__atomic_store_n(head + 2, UINT64_MAX, __ATOMIC_RELEASE);
	}
}

// A reset must not erase a pre-existing overflow in an untouched metric.
static inline bool
l3b_can_reset(
	const struct l3b_contributors *set, const struct l3b_event *event
) {
	for (uint64_t idx = 0; idx < event->width; idx++) {
		uint64_t packets = 0, bytes = 0;
		struct l3b_iterator it = l3b_start(set);
		struct counter_storage *storage;
		while ((storage = l3b_next(set, &it))) {
			uint64_t *pair = l3b_cell(storage, event->first + idx);
			if (!pair ||
			    __builtin_add_overflow(
				    packets, l3b_word(pair), &packets
			    ) ||
			    __builtin_add_overflow(
				    bytes, l3b_word(pair + 1), &bytes
			    )) {
				return false;
			}
		}
		if (it.worker != set->generation->config_gen_ectx_count) {
			return false;
		}
	}
	return true;
}

// Only the first pair of each group carries its sequence and period.
// Only an unwritten head may have all three period words zero.
static inline void
l3b_record(struct l3b_counts owner, struct l3b_event event) {
	if (!owner.generation || !owner.local || !event.count ||
	    event.count > 3) {
		return;
	}
	uint64_t hash = owner.object ? registry_hash_name_pair(
					       owner.object->name,
					       CP_OBJECT_NAME_LEN,
					       owner.object->type,
					       CP_OBJECT_TYPE_LEN
				       )
				     : registry_hash_name_pair(
					       owner.module->name,
					       CP_MODULE_NAME_LEN,
					       owner.module->type,
					       CP_MODULE_TYPE_LEN
				       );
	struct spinlock *lock = &l3b_writer[hash % 256].lock;
	spinlock_lock(lock);
	uint64_t original = event.first;
	struct counter_registry *registry = ADDR_OF(&owner.local->registry);
	if (!registry || original >= registry->count ||
	    event.width > registry->count - original) {
		goto missed;
	}
	uint64_t *targets[3];
	for (unsigned idx = 0; idx < event.count; idx++) {
		if (event.id[idx] - original >= event.width) {
			goto missed;
		}
		targets[idx] = l3b_cell(owner.local, event.id[idx]);
		if (!targets[idx]) {
			goto missed;
		}
	}
	struct l3b_contributors set = {0};
	uint64_t *local = l3b_cell(owner.local, event.first);
retry:
	if (!local || !l3b_contributors(&set, owner, &event, hash)) {
		goto missed;
	}
	uint64_t packets[3] = {0}, bytes[3] = {0};
	bool found = false, invalid = false, reset = false;
	struct counter_storage *storage;
	struct l3b_iterator it = l3b_start(&set);
	while ((storage = l3b_next(&set, &it))) {
		uint64_t *head = l3b_cell(storage, event.first);
		if (!head) {
			goto missed;
		}
		found |= head == local;
		uint64_t period = l3b_word(head + 3);
		uint64_t stamp = l3b_word(head + 2);
		invalid |= (stamp & 1) || stamp >= UINT64_MAX - 1 ||
			   (!stamp && period) ||
			   l3b_word(head + 4) != (stamp ? ~period : 0) ||
			   l3b_word(head + 5) != period;
		for (unsigned idx = 0; idx < event.count; idx++) {
			uint64_t *pair = l3b_cell(storage, event.id[idx]);
			if (!pair || (head == local && pair != targets[idx])) {
				goto missed;
			}
			invalid |= __builtin_add_overflow(
				packets[idx], l3b_word(pair), &packets[idx]
			);
			invalid |= __builtin_add_overflow(
				bytes[idx], l3b_word(pair + 1), &bytes[idx]
			);
		}
	}
	if (it.worker != set.generation->config_gen_ectx_count) {
		goto missed;
	}
	if (!found && owner.generation != set.generation) {
		// A retired position does not contribute to its replacement.
		goto out;
	}
	if (!found) {
		goto missed;
	}
	for (unsigned idx = 0; idx < event.count; idx++) {
		reset |= packets[idx] == UINT64_MAX ||
			 bytes[idx] > UINT64_MAX - event.bytes[idx];
	}
	if (reset || invalid) {
		invalid = invalid || !l3b_can_reset(&set, &event);
		it = l3b_start(&set);
		while ((storage = l3b_next(&set, &it))) {
			uint64_t *head = l3b_cell(storage, event.first);
			invalid |= l3b_word(head + 3) == UINT64_MAX;
			l3b_store(head + 2, l3b_word(head + 2) | 1);
		}
		// A new reader must see either the odd stamps or a reset
		// decided with its own contributors. No values changed yet.
		__atomic_thread_fence(__ATOMIC_SEQ_CST);
		if (!invalid && set.generation == owner.generation &&
		    cp_config_current_gen(ADDR_OF(&owner.generation->cp_config)
		    ) != set.generation) {
			it = l3b_start(&set);
			while ((storage = l3b_next(&set, &it))) {
				uint64_t *head = l3b_cell(storage, event.first);
				l3b_store(head + 2, l3b_word(head + 2) - 1);
			}
			// Only the original generation can be displaced in a
			// round.
			goto retry;
		}
		it = l3b_start(&set);
		while ((storage = l3b_next(&set, &it))) {
			uint64_t *head = l3b_cell(storage, event.first);
			if (invalid) {
				l3b_store(head + 2, UINT64_MAX);
				continue;
			}
			for (uint64_t idx = 0; idx < event.width; idx++) {
				uint64_t *pair =
					l3b_cell(storage, event.first + idx);
				l3b_store(pair, 0);
				l3b_store(pair + 1, 0);
			}
			uint64_t period = l3b_word(head + 3) + 1;
			l3b_store(head + 3, period);
			l3b_store(head + 4, ~period);
			l3b_store(head + 5, period);
		}
		if (invalid) {
			goto out;
		}
	} else {
		uint64_t stamp = l3b_word(local + 2);
		l3b_store(local + 2, stamp + 1);
		__atomic_thread_fence(__ATOMIC_RELEASE);
		if (!stamp) {
			l3b_store(local + 4, UINT64_MAX);
		}
	}
	for (unsigned idx = 0; idx < event.count; idx++) {
		uint64_t *pair = targets[idx];
		l3b_store(pair, l3b_word(pair) + 1);
		l3b_store(pair + 1, l3b_word(pair + 1) + event.bytes[idx]);
	}
	if (reset) {
		it = l3b_start(&set);
		while ((storage = l3b_next(&set, &it))) {
			uint64_t *head = l3b_cell(storage, event.first);
			if (l3b_word(head + 2) != UINT64_MAX) {
				__atomic_store_n(
					head + 2,
					l3b_word(head + 2) + 1,
					__ATOMIC_RELEASE
				);
			}
		}
	} else {
		__atomic_store_n(
			local + 2, l3b_word(local + 2) + 1, __ATOMIC_RELEASE
		);
	}
	goto out;
missed:
	l3b_missed(owner.local, original);
out:
	spinlock_unlock(lock);
}

static inline void
l3b_totals(
	struct l3b_counts owner, uint64_t input, uint64_t output, bool drop
) {
	struct cp_module *module = owner.module;
	l3b_record(
		owner,
		(struct l3b_event){
			.first = module->rx_counter_id,
			.width = 3,
			.count = 2,
			.id = {module->rx_counter_id,
			       drop ? module->drop_counter_id
				    : module->tx_counter_id},
			.bytes = {input, drop ? input : output},
		}
	);
}

static inline void
l3b_single(struct l3b_counts owner, uint64_t id, uint64_t bytes) {
	if (id != COUNTER_INVALID) {
		l3b_record(
			owner,
			(struct l3b_event){.first = id,
					   .width = 1,
					   .id = {id},
					   .bytes = {bytes},
					   .count = 1}
		);
	}
}
