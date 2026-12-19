#pragma once

#include <stdint.h>

#include "common/memory.h"
#include "common/str_index.h"
#include "lib/errors/errors.h"

#define COUNTER_MAX_SIZE_EXP 6
#define COUNTER_POOL_SIZE (COUNTER_MAX_SIZE_EXP + 1)
#define COUNTER_STORAGE_PAGE_SIZE 4096

// The unit a pool of counter values is staggered by inside its pages.
//
// A property of what is stored rather than of the machine: the control
// plane builds storages in C and without cgo in Go, on either cache line
// size, and both must place a counter identically.
#define COUNTER_STORAGE_LINE_SIZE 64

// The bytes at the end of a page no pool starts its values in.
//
// A worker reaches the counters of an item in a row behind the handle of
// the first: the six of each entry of a device from the first of its
// pool, two rows of 96 bytes. Pages are separate blocks, so the line a
// pool starts at leaves a row room to end on the page it begins on.
#define COUNTER_STORAGE_PAGE_TAIL 192

#ifndef CP_MODULE_DATA_NAME_LEN
#define CP_MODULE_DATA_NAME_LEN 80
#define CP_PIPELINE_NAME_LEN 80
#endif

#define COUNTER_NAME_LEN 128
#define COUNTER_INVALID (uint64_t)-1

/*
 * A name stays in a registry for this many replacements after a
 * configuration stopped registering it. The carried name holds its value
 * slot reserved, because workers of the replaced configuration keep
 * counting into the slot until the replacement is installed; every update
 * installs and waits for all workers before the next one can start, so
 * once the name leaves the registry no worker of any published generation
 * writes its slot again.
 */
#define COUNTER_MAX_AGE 1

struct counter {
	char name[COUNTER_NAME_LEN];
	uint64_t size;
	uint64_t offset;
	// Replacements since a configuration last registered this name; zero
	// while the registry's own configuration counts into it.
	uint32_t age;
	uint32_t flags;
};

#define COUNTER_NAME_CHUNK_LEN (2048 / sizeof(struct counter))

// The slot was taken from a registry's free list at the last link and
// still holds the values of the name that left; a storage spawned for the
// registry zeroes it before any worker can count into it.
#define COUNTER_FLAG_CLEAR_SLOT 1
// Keep the public pair width while reserving private accounting words.
#define COUNTER_FLAG_MANAGED_PAIR 2
#define COUNTER_MANAGED_WORDS 8

struct counter_registry {
	struct memory_context *memory_context;
	uint64_t count;
	uint64_t counts[COUNTER_POOL_SIZE];

	// Free value slots per pool, as byte offsets, in reverse order of
	// their release. A name that needs a slot takes the latest released
	// one before the pool grows; the watermark never shrinks, so storage
	// stays at its historical peak.
	uint64_t *free_slots[COUNTER_POOL_SIZE];
	uint64_t free_counts[COUNTER_POOL_SIZE];
	uint64_t free_capacities[COUNTER_POOL_SIZE];

	uint64_t name_chunk_count;
	uint64_t name_chunk_capacity;
	struct counter **name_chunks;
	struct str_index str_index;
};

static inline struct counter *
counter_registry_get(const struct counter_registry *registry, uint64_t index) {
	struct counter **chunks = ADDR_OF(&registry->name_chunks);
	return ADDR_OF(chunks + index / COUNTER_NAME_CHUNK_LEN) +
	       index % COUNTER_NAME_CHUNK_LEN;
}

int
counter_registry_init(
	struct counter_registry *registry, struct memory_context *memory_context
);

uint64_t
counter_registry_register(
	struct counter_registry *registry,
	const char *name,
	uint64_t size,
	yanet_error **err
);

// Resolve a counter's registry index by name, or (uint64_t)-1 when the
// registry carries no counter of that name.
uint64_t
counter_registry_lookup_index(
	struct counter_registry *registry, const char *name
);

void
counter_registry_fini(struct counter_registry *registry);

int
counter_registry_link(
	struct counter_registry *dst,
	struct counter_registry *src,
	yanet_error **err
);

struct counter_storage_page {
	uint64_t values[COUNTER_STORAGE_PAGE_SIZE / sizeof(uint64_t)];
};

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
static inline uint64_t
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

struct counter_storage_block {
	uint64_t refcnt;
	struct counter_storage_page *pages;
};

struct counter_storage_pool {
	uint64_t block_count;
	struct counter_storage_block **blocks;
};

struct counter_value_handle;

struct counter_storage {
	struct memory_context *memory_context;
	struct counter_value_handle **counter_value_handles;
	struct counter_registry *registry;
	struct counter_storage_pool pools[COUNTER_POOL_SIZE];

	// Reference count for cross-generation sharing.
	//
	// When a config update does not change a module's counter layout, the
	// old generation's counter_storage is reused by bumping this count
	// instead of rebuilding the wrapper, handle array, and pool blocks.
	uint64_t refcnt;
};

struct counter_storage *
counter_storage_spawn(
	struct memory_context *memory_context,
	struct counter_storage *old_counter_storage,
	struct counter_registry *registry
);

void
counter_storage_free(struct counter_storage *storage);

static inline struct counter_value_handle *
counter_get_value_handle(
	uint64_t counter_id, struct counter_storage *counter_storage
) {
	struct counter_value_handle **handles =
		ADDR_OF_NONNULL(&counter_storage->counter_value_handles);
	return ADDR_OF_NONNULL(handles + counter_id);
}

static inline uint64_t *
counter_handle_get_value(struct counter_value_handle *value_handle) {
	return (uint64_t *)value_handle;
}

static inline uint64_t *
counter_get_address(uint64_t counter_id, struct counter_storage *storage) {
	struct counter_value_handle *value_handle =
		counter_get_value_handle(counter_id, storage);

#ifdef COUNTERS_CHECK
	if (value_handle == NULL) {
		return NULL;
	}
#endif

	return counter_handle_get_value(value_handle);
}
