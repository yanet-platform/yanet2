#include "counters.h"

#include "common/numutils.h"
#include "common/strutils.h"

#include "lib/errors/errors.h"

int
counter_registry_init(
	struct counter_registry *registry, struct memory_context *memory_context
) {
	SET_OFFSET_OF(&registry->memory_context, memory_context);

	registry->count = 0;
	for (uint64_t idx = 0; idx < COUNTER_POOL_SIZE; ++idx) {
		registry->counts[idx] = 0;
		SET_OFFSET_OF(&registry->free_slots[idx], NULL);
		registry->free_counts[idx] = 0;
		registry->free_capacities[idx] = 0;
	}

	registry->name_chunk_count = 0;
	registry->name_chunk_capacity = 0;
	SET_OFFSET_OF(&registry->name_chunks, NULL);

	if (str_index_init(&registry->str_index, memory_context)) {
		return -1;
	}

	return 0;
}

void
counter_registry_fini(struct counter_registry *registry) {
	struct memory_context *memory_context =
		ADDR_OF(&registry->memory_context);
	struct counter **chunks = ADDR_OF(&registry->name_chunks);
	for (uint64_t idx = 0; idx < registry->name_chunk_count; ++idx) {
		memory_bfree(
			memory_context,
			ADDR_OF(chunks + idx),
			sizeof(struct counter) * COUNTER_NAME_CHUNK_LEN
		);
	}
	memory_bfree(
		memory_context,
		chunks,
		sizeof(*chunks) * registry->name_chunk_capacity
	);

	for (uint64_t pool_idx = 0; pool_idx < COUNTER_POOL_SIZE; ++pool_idx) {
		uint64_t *free_slots = ADDR_OF(&registry->free_slots[pool_idx]);
		if (free_slots != NULL) {
			memory_bfree(
				memory_context,
				free_slots,
				sizeof(uint64_t) *
					registry->free_capacities[pool_idx]
			);
		}
	}

	str_index_fini(&registry->str_index);

	// Reset to zero-init state so a second fini is a safe no-op.
	memset(registry, 0, sizeof(*registry));
}

static inline const char *
counter_registry_read_index(uint32_t index, const void *data) {
	const struct counter_registry *registry = data;
	return counter_registry_get(registry, index)->name;
}

uint64_t
counter_registry_lookup_index(
	struct counter_registry *registry, const char *name
) {
	uint32_t index = str_index_lookup(
		&registry->str_index,
		name,
		COUNTER_NAME_LEN,
		counter_registry_read_index,
		registry
	);

	if (index != STR_INDEX_INVALID) {
		return index;
	}

	return (uint64_t)-1;
}

static int
counter_registry_add_name_chunk(
	struct counter_registry *registry, yanet_error **err
) {
	struct memory_context *memory_context =
		ADDR_OF(&registry->memory_context);
	size_t chunk_size = sizeof(struct counter) * COUNTER_NAME_CHUNK_LEN;
	struct counter *chunk = memory_balloc(memory_context, chunk_size);
	if (chunk == NULL) {
		goto no_memory;
	}

	struct counter **chunks = ADDR_OF(&registry->name_chunks);
	uint64_t count = registry->name_chunk_count;
	uint64_t capacity = registry->name_chunk_capacity;
	if (count == capacity) {
		uint64_t new_capacity = capacity ? capacity * 2 : 1;
		struct counter **grown = memory_balloc(
			memory_context, sizeof(*grown) * new_capacity
		);
		if (grown == NULL) {
			memory_bfree(memory_context, chunk, chunk_size);
			goto no_memory;
		}

		for (uint64_t idx = 0; idx < count; ++idx) {
			EQUATE_OFFSET(grown + idx, chunks + idx);
		}
		SET_OFFSET_OF(&registry->name_chunks, grown);
		registry->name_chunk_capacity = new_capacity;
		memory_bfree(
			memory_context, chunks, sizeof(*chunks) * capacity
		);
		chunks = grown;
	}

	SET_OFFSET_OF(chunks + count, chunk);
	++registry->name_chunk_count;
	return 0;

no_memory:
	yanet_error_add_kind(
		err,
		YANET_ERROR_RESOURCE_EXHAUSTED,
		"failed to allocate counter names"
	);
	return -1;
}

static uint64_t
counter_registry_insert(
	struct counter_registry *registry,
	const char *name,
	uint64_t size,
	uint32_t age,
	yanet_error **err
) {
	if (!size) {
		return -1;
	}

	uint64_t chunk_index = registry->count / COUNTER_NAME_CHUNK_LEN;
	if (chunk_index == registry->name_chunk_count &&
	    counter_registry_add_name_chunk(registry, err)) {
		return -1;
	}

	if (str_index_insert(
		    &registry->str_index,
		    name,
		    COUNTER_NAME_LEN,
		    registry->count,
		    counter_registry_read_index,
		    registry
	    )) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_RESOURCE_EXHAUSTED,
			"failed to insert counter registry index"
		);
		return -1;
	}

	struct counter *new_name =
		counter_registry_get(registry, registry->count);

	strtcpy(new_name->name, name, COUNTER_NAME_LEN);
	new_name->size = size;
	new_name->age = age;
	new_name->offset = (uint64_t)-1;
	new_name->flags = 0;

	return registry->count++;
}

uint64_t
counter_registry_register(
	struct counter_registry *registry,
	const char *name,
	uint64_t size,
	yanet_error **err
) {
	if (size == 0) {
		yanet_error_add(err, "zero size");
		return -1;
	}
	if (size > (1 << COUNTER_MAX_SIZE_EXP)) {
		yanet_error_add(
			err,
			"counter size %lu exceeds max %d",
			size,
			(1 << COUNTER_MAX_SIZE_EXP)
		);
		return -1;
	}
	if (strnlen(name, COUNTER_NAME_LEN) == COUNTER_NAME_LEN) {
		yanet_error_add(
			err, "name length exceeds max %d", COUNTER_NAME_LEN - 1
		);
		return -1;
	}

	uint64_t idx = counter_registry_lookup_index(registry, name);

	if (idx != (uint64_t)-1) {
		struct counter *name = counter_registry_get(registry, idx);
		// A configuration that registers a carried name again counts
		// into it, so its age restarts while its slot and values stay.
		name->age = 0;
		if (name->size != size) {
			yanet_error_add(
				err, "counter redeclared with different size"
			);
			return -1;
		}

		return idx;
	}

	return counter_registry_insert(registry, name, size, 0, err);
}

// Remember a released value slot for a later name of the same pool.
static int
counter_registry_free_slot_push(
	struct counter_registry *registry,
	uint64_t pool_idx,
	uint64_t offset,
	yanet_error **err
) {
	if (registry->free_counts[pool_idx] ==
	    registry->free_capacities[pool_idx]) {
		uint64_t new_capacity = registry->free_capacities[pool_idx] * 2;
		if (new_capacity == 0) {
			new_capacity = 8;
		}

		struct memory_context *memory_context =
			ADDR_OF(&registry->memory_context);
		uint64_t *new_slots = (uint64_t *)memory_balloc(
			memory_context, sizeof(uint64_t) * new_capacity
		);
		if (new_slots == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate free counter slots"
			);
			return -1;
		}

		uint64_t *free_slots = ADDR_OF(&registry->free_slots[pool_idx]);
		if (free_slots != NULL) {
			memcpy(new_slots,
			       free_slots,
			       sizeof(uint64_t) *
				       registry->free_counts[pool_idx]);
			memory_bfree(
				memory_context,
				free_slots,
				sizeof(uint64_t) *
					registry->free_capacities[pool_idx]
			);
		}

		SET_OFFSET_OF(&registry->free_slots[pool_idx], new_slots);
		registry->free_capacities[pool_idx] = new_capacity;
	}

	uint64_t *free_slots = ADDR_OF(&registry->free_slots[pool_idx]);
	free_slots[registry->free_counts[pool_idx]++] = offset;
	return 0;
}

int
counter_registry_link(
	struct counter_registry *dst,
	struct counter_registry *src,
	yanet_error **err
) {
	if (src == dst) {
		// Re-upserting the identical configuration passes the same
		// registry as its own predecessor: nothing carries over, ages
		// or takes a slot, and aging it would release slots its own
		// configuration still counts into.
		return 0;
	}

	if (src != NULL) {
		for (uint64_t pool_idx = 0; pool_idx < COUNTER_POOL_SIZE;
		     ++pool_idx) {
			dst->counts[pool_idx] = src->counts[pool_idx];

			// A registry that was already linked once holds free
			// slots of its own; dropping them keeps a second link
			// from handing one slot to two names.
			dst->free_counts[pool_idx] = 0;

			// Slots the replaced registry never reused stay free.
			uint64_t *src_free_slots =
				ADDR_OF(&src->free_slots[pool_idx]);
			for (uint64_t free_idx = 0;
			     free_idx < src->free_counts[pool_idx];
			     ++free_idx) {
				if (counter_registry_free_slot_push(
					    dst,
					    pool_idx,
					    src_free_slots[free_idx],
					    err
				    )) {
					return -1;
				}
			}
		}

		for (uint64_t src_idx = 0; src_idx < src->count; ++src_idx) {
			struct counter *src_name =
				counter_registry_get(src, src_idx);

			uint64_t dst_idx = counter_registry_lookup_index(
				dst, src_name->name
			);
			if (dst_idx != (uint64_t)-1) {
				struct counter *dst_name =
					counter_registry_get(dst, dst_idx);
				if (dst_name->size != src_name->size) {
					yanet_error_add(
						err,
						"counter redeclared with "
						"different size"
					);
					return -1;
				}
				dst_name->offset = src_name->offset;
				continue;
			}

			// A name whose carrying age ran out leaves the
			// registry; the generation that last counted into it
			// has been installed and replaced, so its slot may
			// serve a new name that starts from zero.
			if (src_name->age >= COUNTER_MAX_AGE) {
				if (counter_registry_free_slot_push(
					    dst,
					    uint64_log_up(src_name->size),
					    src_name->offset,
					    err
				    )) {
					return -1;
				}
				continue;
			}

			dst_idx = counter_registry_insert(
				dst,
				src_name->name,
				src_name->size,
				src_name->age + 1,
				err
			);
			if (dst_idx == (uint64_t)-1) {
				return -1;
			}

			struct counter *dst_name =
				counter_registry_get(dst, dst_idx);
			dst_name->offset = src_name->offset;
		}
	}
	for (uint64_t dst_idx = 0; dst_idx < dst->count; ++dst_idx) {
		struct counter *dst_name = counter_registry_get(dst, dst_idx);

		if (dst_name->offset != (uint64_t)-1) {
			continue;
		}

		uint64_t pool_idx = uint64_log_up(dst_name->size);
		if (dst->free_counts[pool_idx] > 0) {
			uint64_t *free_slots =
				ADDR_OF(&dst->free_slots[pool_idx]);
			dst_name->offset =
				free_slots[--dst->free_counts[pool_idx]];
			dst_name->flags |= COUNTER_FLAG_CLEAR_SLOT;
		} else {
			dst_name->offset =
				dst->counts[pool_idx]++ * (8 << pool_idx);
		}
	}

	return 0;
}

// Allocate one zeroed counter storage page from the given memory context.
//
// Each block now backs a single instance's counters; the per-instance page
// striding was removed together with the counter storage allocator.
static struct counter_storage_page *
counter_storage_new_page(struct memory_context *memory_context) {
	struct counter_storage_page *page =
		(struct counter_storage_page *)memory_balloc(
			memory_context, sizeof(struct counter_storage_page)
		);
	if (page == NULL) {
		return NULL;
	}
	memset(page, 0, sizeof(struct counter_storage_page));
	return page;
}

static void
counter_storage_init(
	struct memory_context *memory_context,
	struct counter_storage *storage,
	struct counter_registry *registry
) {
	memset(storage, 0, sizeof(*storage));
	SET_OFFSET_OF(&storage->memory_context, memory_context);
	SET_OFFSET_OF(&storage->registry, registry);
}

// The byte offset a pool's values start at inside its first page.
//
// Every page is page-aligned, so pools that all started at offset zero
// would keep the first counters of every storage on one L1D set, and
// those are the counters a round writes. The offset follows the page's
// own number, so the pages a worker spawns one after another start on
// different lines, and a storage that continues another generation's
// pages meets the same first page and places a carried counter where it
// was. The number repeats every 64 pages, so every process that builds
// over the same pages has to map them at the same offset within 256 KiB;
// a zone on huge pages is mapped at a multiple of 2 MiB. The offset is a
// multiple of the pool's counter size, never smaller than a cache line,
// and never in the tail of the page: pages are separate blocks, so a
// counter that began in the last bytes of one would run into whatever
// follows it, and so would a row of counters read behind one handle. The
// page's last slots fold back onto the ones before the tail, which keeps
// the offset a function of the page's number alone.
static uint64_t
counter_storage_line_offset(
	const struct counter_storage_page *first_page, uint64_t pool_idx
) {
	uint64_t size = 8 << pool_idx;
	uint64_t unit = size > COUNTER_STORAGE_LINE_SIZE
				? size
				: COUNTER_STORAGE_LINE_SIZE;
	uint64_t number = (uintptr_t)first_page / COUNTER_STORAGE_PAGE_SIZE;
	uint64_t slots = COUNTER_STORAGE_PAGE_SIZE / unit;
	uint64_t slot = number % slots;
	uint64_t folded = COUNTER_STORAGE_PAGE_TAIL / unit;
	if (slot >= slots - folded) {
		slot -= folded;
	}
	return slot * unit;
}

// Appends a fresh page to a pool's table, at the given block index.
static int
counter_storage_block_new(
	struct memory_context *memory_context,
	struct counter_storage_block **blocks,
	uint64_t idx
) {
	struct counter_storage_block *block =
		(struct counter_storage_block *)memory_balloc(
			memory_context, sizeof(struct counter_storage_block)
		);
	if (block == NULL) {
		return -1;
	}
	memset(block, 0, sizeof(*block));
	block->refcnt = 1;
	SET_OFFSET_OF(blocks + idx, block);

	struct counter_storage_page *pages =
		counter_storage_new_page(memory_context);
	if (pages == NULL) {
		return -1;
	}
	SET_OFFSET_OF(&block->pages, pages);

	return 0;
}

// Gives a fresh pool the pages of the old one, shared, then new pages
// for the counters beyond them and for the line its values start at.
//
// The pool holds each page as it takes it, so freeing the storage frees
// a pool filled part-way. The line offset is returned for the caller to
// place the counters by; a pool without pages starts at zero.
static int
counter_storage_pool_fill(
	struct memory_context *memory_context,
	const struct counter_storage_pool *old_pool,
	struct counter_storage_pool *pool,
	const struct counter_registry *counter_registry,
	uint64_t pool_idx,
	uint64_t *line_offset
) {
	uint64_t registry_size =
		counter_registry->counts[pool_idx] * (8 << pool_idx);
	uint64_t block_count = (registry_size + COUNTER_STORAGE_PAGE_SIZE - 1) /
			       COUNTER_STORAGE_PAGE_SIZE;

	uint64_t shared_count = 0;
	if (old_pool != NULL) {
		shared_count = old_pool->block_count;
		if (shared_count > block_count) {
			block_count = shared_count;
		}
	}

	struct counter_storage_block **blocks = memory_balloc(
		memory_context,
		block_count * sizeof(struct counter_storage_block *)
	);
	if (blocks == NULL && block_count > 0) {
		return -1;
	}

	if (block_count > 0) {
		memset(blocks,
		       0,
		       block_count * sizeof(struct counter_storage_block *));
	}

	SET_OFFSET_OF(&pool->blocks, blocks);
	pool->block_count = block_count;

	for (uint64_t idx = 0; idx < shared_count; ++idx) {
		struct counter_storage_block *block =
			ADDR_OF(ADDR_OF(&old_pool->blocks) + idx);
		__atomic_fetch_add(&block->refcnt, 1, __ATOMIC_RELAXED);
		SET_OFFSET_OF(blocks + idx, block);
	}

	for (uint64_t idx = shared_count; idx < block_count; ++idx) {
		if (counter_storage_block_new(memory_context, blocks, idx)) {
			return -1;
		}
	}

	*line_offset = 0;
	if (block_count == 0) {
		return 0;
	}

	const struct counter_storage_page *first_page =
		ADDR_OF(&ADDR_OF(blocks)->pages);
	*line_offset = counter_storage_line_offset(first_page, pool_idx);

	// The line pushes the last counter of the pool past the end the
	// unshifted values needed.
	uint64_t spanned =
		(*line_offset + registry_size + COUNTER_STORAGE_PAGE_SIZE - 1) /
		COUNTER_STORAGE_PAGE_SIZE;
	if (spanned <= block_count) {
		return 0;
	}

	struct counter_storage_block **grown = memory_balloc(
		memory_context, spanned * sizeof(struct counter_storage_block *)
	);
	if (grown == NULL) {
		return -1;
	}

	// A slot holds its offset from its own address, so a page the table
	// carries moves over by name while both tables exist: the new slot
	// is written from its own address and keeps naming the page.
	for (uint64_t idx = 0; idx < block_count; ++idx) {
		SET_OFFSET_OF(grown + idx, ADDR_OF(blocks + idx));
	}
	memset(grown + block_count,
	       0,
	       (spanned - block_count) * sizeof(struct counter_storage_block *)
	);

	memory_bfree(
		memory_context,
		blocks,
		block_count * sizeof(struct counter_storage_block *)
	);
	blocks = grown;
	SET_OFFSET_OF(&pool->blocks, blocks);
	pool->block_count = spanned;

	for (uint64_t idx = block_count; idx < spanned; ++idx) {
		if (counter_storage_block_new(memory_context, blocks, idx)) {
			return -1;
		}
	}

	return 0;
}

struct counter_storage *
counter_storage_spawn(
	struct memory_context *memory_context,
	struct counter_storage *old_counter_storage,
	struct counter_registry *counter_registry
) {
	// Fast path: if the old generation's storage was built for the same
	// counter_registry (same pointer — the registry item was shared by
	// refcounting across generations), the counter layout is identical.
	// Bump the refcount and return the old storage directly, skipping the
	// wrapper rebuild, pool copy, and handle resolution.
	if (old_counter_storage != NULL &&
	    ADDR_OF(&old_counter_storage->registry) == counter_registry) {
		// Gains only ever happen while building under the
		// configuration lock, but drops run from a retired
		// generation's unlocked teardown, so the shared count moves
		// with atomics.
		__atomic_add_fetch(
			&old_counter_storage->refcnt, 1, __ATOMIC_RELAXED
		);
		return old_counter_storage;
	}

	struct counter_storage *new_counter_storage = (struct counter_storage *)
		memory_balloc(memory_context, sizeof(struct counter_storage));
	if (new_counter_storage == NULL) {
		return NULL;
	}

	counter_storage_init(
		memory_context, new_counter_storage, counter_registry
	);

	new_counter_storage->refcnt = 1;

	// A registry of no counters gives the storage no value handles, so no
	// worker reaches a page through it: the storage takes no pages, and
	// the old storage's pages stay with the generations holding it.
	uint64_t pool_count =
		counter_registry->count > 0 ? COUNTER_POOL_SIZE : 0;
	uint64_t line_offsets[COUNTER_POOL_SIZE] = {0};
	for (uint64_t pool_idx = 0; pool_idx < pool_count; ++pool_idx) {
		const struct counter_storage_pool *old_pool = NULL;
		if (old_counter_storage != NULL) {
			old_pool = old_counter_storage->pools + pool_idx;
		}

		if (counter_storage_pool_fill(
			    memory_context,
			    old_pool,
			    new_counter_storage->pools + pool_idx,
			    counter_registry,
			    pool_idx,
			    line_offsets + pool_idx
		    )) {
			goto error;
		}
	}

	struct counter_value_handle **counter_value_handles =
		(struct counter_value_handle **)memory_balloc(
			memory_context,
			sizeof(struct counter_value_handle *) *
				counter_registry->count
		);
	if (counter_value_handles == NULL && counter_registry->count > 0) {
		goto error;
	}

	for (uint64_t idx = 0; idx < counter_registry->count; ++idx) {
		struct counter *name =
			counter_registry_get(counter_registry, idx);

		uint64_t pool_idx = uint64_log_up(name->size);

		struct counter_storage_pool *pool =
			new_counter_storage->pools + pool_idx;

		// Behind the line its pool starts at, so a counter keeps its
		// address when another generation continues the pages.
		uint64_t offset = line_offsets[pool_idx] + name->offset;
		uint64_t block_idx = offset / COUNTER_STORAGE_PAGE_SIZE;
		uint64_t page_offset = offset % COUNTER_STORAGE_PAGE_SIZE;

		struct counter_storage_block *block =
			ADDR_OF(ADDR_OF(&pool->blocks) + block_idx);

		uint8_t *values =
			(uint8_t *)ADDR_OF(&block->pages) + page_offset;

		if (name->flags & COUNTER_FLAG_CLEAR_SLOT) {
			// The slot last served a name that left the registry a
			// replacement ago, so no worker of a published
			// generation writes it; the new name starts from zero.
			// Readers can still hold a retired generation.
			uint64_t *words = (uint64_t *)values;
			for (uint64_t word = 0; word < (1ULL << pool_idx);
			     ++word) {
				__atomic_store_n(
					words + word, 0, __ATOMIC_RELAXED
				);
			}
		}

		SET_OFFSET_OF(
			counter_value_handles + idx,
			(struct counter_value_handle *)values
		);
	}

	SET_OFFSET_OF(
		&new_counter_storage->counter_value_handles,
		counter_value_handles
	);

	return new_counter_storage;

error:
	counter_storage_free(new_counter_storage);
	return NULL;
}

static void
counter_storage_pool_fini(
	struct counter_storage *storage, struct counter_storage_pool *pool
) {
	if (ADDR_OF(&pool->blocks) == NULL) {
		return;
	}

	struct memory_context *memory_context =
		ADDR_OF(&storage->memory_context);
	for (uint64_t idx = 0; idx < pool->block_count; ++idx) {
		struct counter_storage_block *block =
			ADDR_OF(ADDR_OF(&pool->blocks) + idx);
		if (block == NULL) {
			continue;
		}

		// The release that reaches zero is the sole owner of the
		// pages: every earlier sharer's reads order before its own
		// drop by the acquire-release exchange, and new shares only
		// appear under the configuration lock.
		if (__atomic_sub_fetch(&block->refcnt, 1, __ATOMIC_ACQ_REL) ==
		    0) {
			memory_bfree(
				memory_context,
				ADDR_OF(&block->pages),
				sizeof(struct counter_storage_page)
			);
			memory_bfree(
				memory_context,
				block,
				sizeof(struct counter_storage_block)
			);
		}
	}

	memory_bfree(
		memory_context,
		ADDR_OF(&pool->blocks),
		sizeof(struct counter_storage_block *) * pool->block_count
	);
}

void
counter_storage_free(struct counter_storage *storage) {
	if (storage == NULL) {
		return;
	}

	// The sole zero-transition owns the teardown, ordered against all
	// earlier sharers by the acquire-release exchange; racing builds
	// only add references under the configuration lock.
	if (__atomic_sub_fetch(&storage->refcnt, 1, __ATOMIC_ACQ_REL) > 0) {
		return;
	}

	struct memory_context *memory_context =
		ADDR_OF(&storage->memory_context);

	if (ADDR_OF(&storage->counter_value_handles) != NULL) {
		struct counter_registry *counter_registry =
			ADDR_OF(&storage->registry);
		memory_bfree(
			memory_context,
			ADDR_OF(&storage->counter_value_handles),
			sizeof(struct counter_structure_handle *) *
				counter_registry->count
		);
	}

	for (uint64_t pool_idx = 0; pool_idx < COUNTER_POOL_SIZE; ++pool_idx) {
		struct counter_storage_pool *pool = storage->pools + pool_idx;
		counter_storage_pool_fini(storage, pool);
	}

	memory_bfree(memory_context, storage, sizeof(struct counter_storage));
}
