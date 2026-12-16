// verifies that counter values sit behind the line of their pool's page,
// that exhausted arenas fail without corrupting cleanup, and that a storage
// of a registry whose counters all left takes no value pages.
//
// The line scenarios pin where a storage places a pool's counters, that
// storages spawned in a row start apart and that a storage continuing
// another one's pages keeps a carried counter where it was. Poisoned
// single-block and zeroed multi-block sweeps reach both unsafe paths.

#include "common/asan.h"
#include "common/memory.h"
#include "common/memory_block.h"
#include "common/numutils.h"
#include "common/test_assert.h"
#include "lib/counters/counters.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"

#include <inttypes.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

#define ARENA_BUFFER_SIZE MEMORY_BLOCK_ALLOCATOR_MAX_ALIGN
#define MIN_SWEPT_ARENA_SIZE 256U
#define MAX_SWEPT_ARENA_SIZE (32U * 1024U)
#define SWEPT_ARENA_SIZE_STEP 8U

#define SINGLE_BLOCK_COUNTER_COUNT 1U
#define MULTI_BLOCK_COUNTER_COUNT 9U
#define UNSHIFTED_SINGLE_BLOCK_COUNT 1U
#define UNSHIFTED_MULTI_BLOCK_COUNT 2U
// Counters of the test size that fill one page exactly, unshifted.
#define PAGE_FILLING_COUNTER_COUNT 8U
// Storages one scenario spawns in a row.
#define LINED_STORAGE_COUNT 16U
// The two-value size of the counters a forwarding round writes.
#define ROUND_COUNTER_SIZE 2U
// The counters of the two entries of a device: two rows of six.
#define DEVICE_COUNTER_COUNT 12U
// The first of the two pages among sixty-four where the second row of a
// device would run into the next page did its pool start at the page's
// own line.
#define LATE_PAGE_NUMBER 62U
// The pages the scenario of the late page takes at most before the late
// one, one per number among sixty-four and the splits in between.
#define LATE_PAGE_SEARCH 256U
// The size of the blocks a request smaller than a page splits in place
// of a parked page.
#define GUARD_SIZE 2048U
#define GUARD_COUNT 2U
#define POISONED_ARENA_FILL 0xa5U
#define ZEROED_ARENA_FILL 0U
#define TEST_COUNTER_SIZE 64U

#define BLOCK_ARRAY_OOM_POINT (UINT64_C(1) << 1)
#define FIRST_BLOCK_OOM_POINT (UINT64_C(1) << 2)
#define SECOND_BLOCK_OOM_POINT (UINT64_C(1) << 4)

struct registry_fixture {
	struct block_allocator allocator;
	struct memory_context memory_context;
	struct counter_registry registry;
	void *arena;
};

// Builds a linked registry in an arena outside the allocation sweep.
static int
registry_fixture_init(
	struct registry_fixture *fixture,
	size_t counter_count,
	size_t counter_size
) {
	memset(fixture, 0, sizeof(*fixture));
	fixture->arena = aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(
		fixture->arena, "failed to allocate registry arena"
	);

	block_allocator_init(&fixture->allocator);
	block_allocator_put_arena(
		&fixture->allocator, fixture->arena, ARENA_BUFFER_SIZE
	);
	memory_context_init(
		&fixture->memory_context,
		"counter-registry",
		&fixture->allocator
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_init(
			&fixture->registry, &fixture->memory_context
		),
		"failed to initialize counter registry"
	);

	yanet_error *err = NULL;
	for (size_t idx = 0; idx < counter_count; ++idx) {
		char name[COUNTER_NAME_LEN];
		snprintf(name, sizeof(name), "counter-%zu", idx);
		TEST_ASSERT(
			counter_registry_register(
				&fixture->registry, name, counter_size, &err
			) != COUNTER_INVALID,
			"failed to register counter"
		);
	}
	TEST_ASSERT_SUCCESS(
		counter_registry_link(&fixture->registry, NULL, &err),
		"failed to link counter registry"
	);
	yanet_error_free(err);
	return TEST_SUCCESS;
}

// Releases the registry fixture and its dedicated arena.
static void
registry_fixture_fini(struct registry_fixture *fixture) {
	counter_registry_fini(&fixture->registry);
	memory_context_fini(&fixture->memory_context);
	block_allocator_fini(&fixture->allocator);
	free(fixture->arena);
}

// A page-aligned arena for counter storages, as the shared memory is.
struct storage_arena {
	void *arena;
	struct block_allocator allocator;
	struct memory_context memory_context;
};

// Builds an empty storage arena of whole pages.
static int
storage_arena_init(struct storage_arena *arena) {
	memset(arena, 0, sizeof(*arena));
	arena->arena = aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(arena->arena, "failed to allocate storage arena");
	block_allocator_init(&arena->allocator);
	block_allocator_put_arena(
		&arena->allocator, arena->arena, ARENA_BUFFER_SIZE
	);
	memory_context_init(
		&arena->memory_context, "counter-storage", &arena->allocator
	);
	return TEST_SUCCESS;
}

static void
storage_arena_fini(struct storage_arena *arena) {
	memory_context_fini(&arena->memory_context);
	block_allocator_fini(&arena->allocator);
	free(arena->arena);
}

// The byte offset a page starts the values of its pool at, by the page's
// own number among the units of a page.
//
// The unit is the pool's counter size when that is larger than a cache
// line, so no counter straddles two pages, and the slots in the tail of
// the page fold back, so no row of counters does either.
static uint64_t
page_line(const struct counter_storage_page *page, size_t counter_size) {
	uint64_t unit = counter_size * sizeof(uint64_t);
	if (unit < COUNTER_STORAGE_LINE_SIZE) {
		unit = COUNTER_STORAGE_LINE_SIZE;
	}
	uint64_t slots = COUNTER_STORAGE_PAGE_SIZE / unit;
	uint64_t slot = (uintptr_t)page / COUNTER_STORAGE_PAGE_SIZE % slots;
	uint64_t folded = COUNTER_STORAGE_PAGE_TAIL / unit;
	if (slot >= slots - folded) {
		slot -= folded;
	}
	return slot * unit;
}

// The first page of the pool counters of a size take.
static const struct counter_storage_page *
first_page(const struct counter_storage *storage, uint64_t pool_idx) {
	const struct counter_storage_pool *pool = storage->pools + pool_idx;
	// The table and its slots hold relative pointers, so each one
	// resolves only through its own address.
	struct counter_storage_block **blocks = ADDR_OF(&pool->blocks);
	const struct counter_storage_block *first = ADDR_OF(blocks);
	return ADDR_OF(&first->pages);
}

// The offset of a counter's values from the first page of its pool.
static uint64_t
page_distance(const uint64_t *values, const struct counter_storage_page *page) {
	return (uint64_t)((const uint8_t *)values - (const uint8_t *)page);
}

// Blocks the counters of a sweep take behind the line of their pool's
// page.
static uint64_t
blocks_behind_the_line(
	const struct counter_storage *storage, size_t counter_count
) {
	uint64_t size = counter_count * TEST_COUNTER_SIZE * sizeof(uint64_t);
	return (page_line(
			first_page(storage, COUNTER_MAX_SIZE_EXP),
			TEST_COUNTER_SIZE
		) +
		size + COUNTER_STORAGE_PAGE_SIZE - 1) /
	       COUNTER_STORAGE_PAGE_SIZE;
}

// Places every counter of the storage behind the line its pool's first
// page selects, in the page it falls in.
static int
counters_behind_their_lines(
	struct counter_storage *storage, uint64_t line, size_t counter_size
) {
	uint64_t pool_idx = uint64_log_up(counter_size);
	const struct counter_registry *registry = ADDR_OF(&storage->registry);
	struct counter_storage_block **blocks =
		ADDR_OF(&storage->pools[pool_idx].blocks);
	for (uint64_t idx = 0; idx < registry->count; ++idx) {
		const struct counter *counter =
			counter_registry_get(registry, idx);
		uint64_t offset = line + counter->offset;
		const struct counter_storage_block *block =
			ADDR_OF(blocks + offset / COUNTER_STORAGE_PAGE_SIZE);
		TEST_ASSERT_EQUAL(
			page_distance(
				counter_get_address(idx, storage),
				ADDR_OF(&block->pages)
			),
			offset % COUNTER_STORAGE_PAGE_SIZE,
			"counter %" PRIu64
			" is not behind the line of its pool",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Builds the registry of the configuration after the fixture's: the
// fixture's counters and ones up to the count, linked as its successor.
//
// Returns the registry, for the caller to finish and free, or NULL.
static struct counter_registry *
registry_fixture_grow(struct registry_fixture *fixture, size_t counter_count) {
	struct counter_registry *grown = calloc(1, sizeof(*grown));
	if (grown == NULL) {
		LOG(ERROR, "failed to allocate the grown registry");
		return NULL;
	}
	if (counter_registry_init(grown, &fixture->memory_context)) {
		LOG(ERROR, "failed to init the grown registry");
		free(grown);
		return NULL;
	}

	yanet_error *err = NULL;
	for (size_t idx = 0; idx < counter_count; ++idx) {
		char name[COUNTER_NAME_LEN];
		snprintf(name, sizeof(name), "counter-%zu", idx);
		if (counter_registry_register(
			    grown, name, TEST_COUNTER_SIZE, &err
		    ) == COUNTER_INVALID) {
			LOG(ERROR, "failed to register counter %zu", idx);
			goto error;
		}
	}
	if (counter_registry_link(grown, &fixture->registry, &err)) {
		LOG(ERROR, "failed to link the grown registry");
		goto error;
	}
	yanet_error_free(err);
	return grown;

error:
	yanet_error_free(err);
	counter_registry_fini(grown);
	free(grown);
	return NULL;
}

// Checks a storage continuing another one's: every counter sits behind
// the line its pool starts at, and a carried counter keeps its address
// and its value.
static int
continued_storage_keeps_carried_counters(
	struct counter_storage *first,
	struct counter_storage *next,
	const struct counter_registry *grown
) {
	uint64_t carried = ADDR_OF(&first->registry)->count;
	uint64_t line = page_line(
		first_page(next, COUNTER_MAX_SIZE_EXP), TEST_COUNTER_SIZE
	);
	TEST_ASSERT_SUCCESS(
		counters_behind_their_lines(next, line, TEST_COUNTER_SIZE),
		"a counter of the continuing storage is not behind the line"
	);
	TEST_ASSERT(
		grown->count > carried, "the grown registry adds no counter"
	);
	for (uint64_t idx = 0; idx < carried; ++idx) {
		const uint64_t *values = counter_get_address(idx, next);
		TEST_ASSERT_EQUAL(
			(uintptr_t)values,
			(uintptr_t)counter_get_address(idx, first),
			"carried counter %" PRIu64 " moved",
			idx
		);
		TEST_ASSERT_EQUAL(
			values[0],
			100 + idx,
			"carried counter %" PRIu64 " lost its value",
			idx
		);
	}
	return TEST_SUCCESS;
}

// Checks allocation accounting and proves the restored arena accepts work.
static bool
allocator_restored_and_reusable(
	struct memory_context *memory_context,
	struct block_allocator *allocator,
	size_t initial_free_size
) {
	bool accounting_balanced =
		block_allocator_free_size(allocator) == initial_free_size &&
		memory_context->balloc_count == memory_context->bfree_count &&
		memory_context->balloc_size == memory_context->bfree_size;

	void *reuse_probe = memory_balloc(memory_context, 1);
	if (reuse_probe == NULL) {
		return false;
	}
	memory_bfree(memory_context, reuse_probe, 1);

	return accounting_balanced &&
	       block_allocator_free_size(allocator) == initial_free_size &&
	       memory_context->balloc_count == memory_context->bfree_count &&
	       memory_context->balloc_size == memory_context->bfree_size;
}

// Sweeps arena sizes and requires failed construction to leave reusable memory.
static int
run_oom_sweep(
	size_t counter_count,
	unsigned char arena_fill,
	uint64_t unshifted_block_count
) {
	struct registry_fixture fixture;
	TEST_ASSERT_SUCCESS(
		registry_fixture_init(
			&fixture, counter_count, TEST_COUNTER_SIZE
		),
		"failed to initialize registry fixture"
	);

	void *arena = aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(arena, "failed to allocate storage arena");

	bool saw_oom = false;
	bool saw_success = false;
	uint64_t observed_oom_points = 0;
	for (size_t arena_size = MIN_SWEPT_ARENA_SIZE;
	     arena_size <= MAX_SWEPT_ARENA_SIZE;
	     arena_size += SWEPT_ARENA_SIZE_STEP) {
		asan_unpoison_memory_region(arena, arena_size);
		memset(arena, arena_fill, arena_size);

		struct block_allocator allocator;
		block_allocator_init(&allocator);
		block_allocator_put_arena(&allocator, arena, arena_size);

		struct memory_context memory_context;
		memory_context_init(
			&memory_context, "counter-storage", &allocator
		);
		size_t initial_free_size =
			block_allocator_free_size(&allocator);

		struct counter_storage *storage = counter_storage_spawn(
			&memory_context, NULL, &fixture.registry
		);
		if (storage == NULL) {
			saw_oom = true;
			observed_oom_points |= UINT64_C(1)
					       << memory_context.balloc_count;
		} else {
			saw_success = true;
			// Behind its line the pool may take a page more than
			// the counters fill on their own, never fewer.
			uint64_t block_count =
				storage->pools[COUNTER_MAX_SIZE_EXP]
					.block_count;
			TEST_ASSERT_EQUAL(
				block_count,
				blocks_behind_the_line(storage, counter_count),
				"unexpected block count"
			);
			TEST_ASSERT(
				block_count >= unshifted_block_count,
				"the line saved a page"
			);
			TEST_ASSERT(
				block_count <= unshifted_block_count + 1,
				"the line cost more than one page"
			);
			counter_storage_free(storage);
		}

		TEST_ASSERT(
			allocator_restored_and_reusable(
				&memory_context, &allocator, initial_free_size
			),
			"allocator corrupted at arena size %zu",
			arena_size
		);
		memory_context_fini(&memory_context);
		block_allocator_fini(&allocator);
	}

	free(arena);
	registry_fixture_fini(&fixture);

	TEST_ASSERT(saw_oom, "OOM sweep did not reach an allocation failure");
	TEST_ASSERT(saw_success, "OOM sweep did not reach a success");
	TEST_ASSERT(
		observed_oom_points & BLOCK_ARRAY_OOM_POINT,
		"blocks array OOM missed"
	);
	TEST_ASSERT(
		observed_oom_points & FIRST_BLOCK_OOM_POINT,
		"first block OOM missed"
	);
	TEST_ASSERT(
		unshifted_block_count < UNSHIFTED_MULTI_BLOCK_COUNT ||
			(observed_oom_points & SECOND_BLOCK_OOM_POINT),
		"second block OOM missed"
	);
	return TEST_SUCCESS;
}

// A storage of a registry whose counters all left takes no value pages,
// neither its predecessor's nor new ones, and the predecessor keeps its own.
static int
run_emptied_registry_takes_no_pages(void) {
	struct registry_fixture fixture;
	TEST_ASSERT_SUCCESS(
		registry_fixture_init(
			&fixture, SINGLE_BLOCK_COUNTER_COUNT, TEST_COUNTER_SIZE
		),
		"failed to initialize registry fixture"
	);
	size_t initial_free_size =
		block_allocator_free_size(&fixture.allocator);
	struct counter_storage *counted = counter_storage_spawn(
		&fixture.memory_context, NULL, &fixture.registry
	);
	TEST_ASSERT_NOT_NULL(counted, "failed to spawn the counted storage");

	// A linked registry carries a name it does not register for one link,
	// so the second link leaves no counters.
	yanet_error *err = NULL;
	struct counter_registry aged;
	struct counter_registry emptied;
	TEST_ASSERT_SUCCESS(
		counter_registry_init(&aged, &fixture.memory_context),
		"failed to initialize the aged registry"
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_link(&aged, &fixture.registry, &err),
		"failed to link the aged registry"
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_init(&emptied, &fixture.memory_context),
		"failed to initialize the emptied registry"
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_link(&emptied, &aged, &err),
		"failed to link the emptied registry"
	);
	TEST_ASSERT_EQUAL(emptied.count, 0, "the counters must have left");
	TEST_ASSERT(
		emptied.counts[COUNTER_MAX_SIZE_EXP] > 0,
		"the emptied registry must keep its slot watermark"
	);

	struct counter_storage *storage = counter_storage_spawn(
		&fixture.memory_context, counted, &emptied
	);
	TEST_ASSERT_NOT_NULL(storage, "failed to spawn the emptied storage");

	for (uint64_t pool_idx = 0; pool_idx < COUNTER_POOL_SIZE; ++pool_idx) {
		TEST_ASSERT_EQUAL(
			storage->pools[pool_idx].block_count,
			0,
			"the emptied storage must take no pages of pool %lu",
			(unsigned long)pool_idx
		);
	}
	// Behind its line the pool may take a page more.
	TEST_ASSERT(
		counted->pools[COUNTER_MAX_SIZE_EXP].block_count >=
			UNSHIFTED_SINGLE_BLOCK_COUNT,
		"the counted storage must keep its pages"
	);

	counter_storage_free(storage);
	counter_storage_free(counted);
	counter_registry_fini(&emptied);
	counter_registry_fini(&aged);
	TEST_ASSERT_EQUAL(
		block_allocator_free_size(&fixture.allocator),
		initial_free_size,
		"the storages and registries must return their memory"
	);
	yanet_error_free(err);
	registry_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that the two rows of a device stay on the first page of their
// pool on the two pages where a row would run into the next page did the
// pool start at the page's own line.
//
// The twelve counters of two values stand two values apart from the
// first. The page that would follow the first is given back far from it,
// as the pages of a zone are, so that a row which left its page is seen.
static int
run_rows_stay_on_their_first_page_test(void) {
	for (uint64_t number = LATE_PAGE_NUMBER; number < 64; ++number) {
		struct registry_fixture fixture;
		TEST_ASSERT_SUCCESS(
			registry_fixture_init(
				&fixture,
				DEVICE_COUNTER_COUNT,
				ROUND_COUNTER_SIZE
			),
			"failed to initialize registry fixture"
		);
		struct storage_arena arena;
		TEST_ASSERT_SUCCESS(
			storage_arena_init(&arena), "storage arena init failed"
		);
		size_t initial_free_size =
			block_allocator_free_size(&arena.allocator);
		struct memory_context *context = &arena.memory_context;
		size_t page_size = COUNTER_STORAGE_PAGE_SIZE;

		// The first page stands far from the late one.
		void *far = memory_balloc(context, page_size);
		TEST_ASSERT_NOT_NULL(far, "the arena ran out of pages");
		void *taken[LATE_PAGE_SEARCH];
		size_t taken_count = 0;
		void *late = NULL;
		for (size_t idx = 0; idx < LATE_PAGE_SEARCH; ++idx) {
			void *page = memory_balloc(context, page_size);
			TEST_ASSERT_NOT_NULL(
				page, "the arena ran out of pages"
			);
			taken[taken_count++] = page;
			if ((uintptr_t)page / COUNTER_STORAGE_PAGE_SIZE % 64 ==
			    number) {
				late = page;
				break;
			}
		}
		TEST_ASSERT_NOT_NULL(late, "no page of that number came");
		void *guards[GUARD_COUNT];
		for (size_t idx = 0; idx < GUARD_COUNT; ++idx) {
			guards[idx] = memory_balloc(context, GUARD_SIZE);
			TEST_ASSERT_NOT_NULL(
				guards[idx], "the arena ran out of memory"
			);
		}
		// The late page goes back in front of the far one, and the
		// smaller blocks in front of both.
		memory_bfree(context, far, page_size);
		memory_bfree(context, late, page_size);
		for (size_t idx = 0; idx < GUARD_COUNT; ++idx) {
			memory_bfree(context, guards[idx], GUARD_SIZE);
		}

		struct counter_storage *storage =
			counter_storage_spawn(context, NULL, &fixture.registry);
		TEST_ASSERT_NOT_NULL(storage, "failed to spawn storage");
		TEST_ASSERT(
			first_page(
				storage, uint64_log_up(ROUND_COUNTER_SIZE)
			) == late,
			"the storage did not start on the late page"
		);
		const uint64_t *first = counter_get_address(0, storage);
		for (size_t idx = 1; idx < DEVICE_COUNTER_COUNT; ++idx) {
			TEST_ASSERT_EQUAL(
				(uintptr_t)counter_get_address(idx, storage),
				(uintptr_t)first + idx * ROUND_COUNTER_SIZE *
							   sizeof(uint64_t),
				"counter %zu does not stand behind the first "
				"on the page",
				idx
			);
		}

		counter_storage_free(storage);
		// The late page, the last taken, went back before the spawn.
		for (size_t idx = 0; idx + 1 < taken_count; ++idx) {
			memory_bfree(context, taken[idx], page_size);
		}
		TEST_ASSERT_EQUAL(
			block_allocator_free_size(&arena.allocator),
			initial_free_size,
			"the storage must return its memory"
		);
		storage_arena_fini(&arena);
		registry_fixture_fini(&fixture);
	}
	return TEST_SUCCESS;
}

// Isolates one sweep so a crash is reported as a test failure.
static int
run_oom_scenario(
	size_t counter_count,
	unsigned char arena_fill,
	uint64_t unshifted_block_count
) {
	pid_t pid = fork();
	TEST_ASSERT(pid >= 0, "fork failed");
	if (pid == 0) {
		int sweep_result = run_oom_sweep(
			counter_count, arena_fill, unshifted_block_count
		);
		_exit(sweep_result == TEST_SUCCESS ? EXIT_SUCCESS : EXIT_FAILURE
		);
	}

	int child_status = 0;
	TEST_ASSERT(waitpid(pid, &child_status, 0) == pid, "waitpid failed");
	TEST_ASSERT(
		WIFEXITED(child_status) && WEXITSTATUS(child_status) == 0,
		"OOM sweep failed with status %d",
		child_status
	);
	return TEST_SUCCESS;
}

// verifies that a storage starts its counters behind the line of the
// pool's first page and that storages spawned in a row start apart
static int
run_values_start_on_their_page_line_test(void) {
	struct registry_fixture fixture;
	TEST_ASSERT_SUCCESS(
		registry_fixture_init(&fixture, 2, ROUND_COUNTER_SIZE),
		"failed to initialize registry fixture"
	);

	struct storage_arena arena;
	TEST_ASSERT_SUCCESS(
		storage_arena_init(&arena), "storage arena init failed"
	);

	uint64_t pool_idx = uint64_log_up(ROUND_COUNTER_SIZE);
	uint64_t lines[LINED_STORAGE_COUNT];
	struct counter_storage *storages[LINED_STORAGE_COUNT];
	for (uint64_t idx = 0; idx < LINED_STORAGE_COUNT; ++idx) {
		struct counter_storage *storage = counter_storage_spawn(
			&arena.memory_context, NULL, &fixture.registry
		);
		TEST_ASSERT_NOT_NULL(
			storage, "failed to spawn storage %" PRIu64, idx
		);
		storages[idx] = storage;

		const struct counter_storage_page *page =
			first_page(storage, pool_idx);
		lines[idx] = page_line(page, ROUND_COUNTER_SIZE);
		TEST_ASSERT_EQUAL(
			lines[idx] % COUNTER_STORAGE_LINE_SIZE,
			0,
			"the line holds a whole number of cache lines"
		);

		for (uint64_t counter_idx = 0;
		     counter_idx < fixture.registry.count;
		     ++counter_idx) {
			const struct counter *counter = counter_registry_get(
				&fixture.registry, counter_idx
			);
			const uint64_t *values =
				counter_get_address(counter_idx, storage);
			TEST_ASSERT_EQUAL(
				page_distance(values, page),
				lines[idx] + counter->offset,
				"counter %" PRIu64 " of storage %" PRIu64
				" is not behind its pool's line",
				counter_idx,
				idx
			);
		}
		for (uint64_t other = 0; other < idx; ++other) {
			TEST_ASSERT(
				lines[idx] != lines[other],
				"storages %" PRIu64 " and %" PRIu64
				" start on the same cache line",
				other,
				idx
			);
		}
	}

	for (uint64_t idx = 0; idx < LINED_STORAGE_COUNT; ++idx) {
		counter_storage_free(storages[idx]);
	}

	storage_arena_fini(&arena);
	registry_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// verifies that a pool whose line pushes its last counter past the page
// the counters fill alone takes the page that counter moves into
static int
run_line_spills_pool_into_next_page_test(void) {
	struct registry_fixture fixture;
	TEST_ASSERT_SUCCESS(
		registry_fixture_init(
			&fixture, PAGE_FILLING_COUNTER_COUNT, TEST_COUNTER_SIZE
		),
		"failed to initialize registry fixture"
	);

	struct storage_arena arena;
	TEST_ASSERT_SUCCESS(
		storage_arena_init(&arena), "storage arena init failed"
	);

	struct counter_storage *storage = counter_storage_spawn(
		&arena.memory_context, NULL, &fixture.registry
	);
	TEST_ASSERT_NOT_NULL(storage, "failed to spawn storage");

	uint64_t pool_idx = uint64_log_up(TEST_COUNTER_SIZE);
	uint64_t counter_bytes = TEST_COUNTER_SIZE * sizeof(uint64_t);
	uint64_t line =
		page_line(first_page(storage, pool_idx), TEST_COUNTER_SIZE);
	TEST_ASSERT(line != 0, "the scenario needs a page off the first line");
	TEST_ASSERT_EQUAL(
		storage->pools[pool_idx].block_count,
		2,
		"the pool takes the page its last counter moves into"
	);

	// Pages are separate blocks, and a counter takes its place at its
	// offset behind the line of the pool's first page, in whichever
	// page that lands.
	TEST_ASSERT_SUCCESS(
		counters_behind_their_lines(storage, line, TEST_COUNTER_SIZE),
		"a counter is not behind the line of its pool"
	);
	struct counter_storage_block **blocks =
		ADDR_OF(&storage->pools[pool_idx].blocks);

	// Alone the counters end at the last byte of one page, so behind
	// any line the last one lies in the next one: a write through it
	// reaches that page behind the line.
	uint64_t *last =
		counter_get_address(PAGE_FILLING_COUNTER_COUNT - 1, storage);
	const struct counter_storage_block *second_block = ADDR_OF(blocks + 1);
	uint64_t *second = (uint64_t *)ADDR_OF(&second_block->pages);
	TEST_ASSERT(
		(const struct counter_storage_page *)second !=
			first_page(storage, pool_idx),
		"the page the last counter moved into is the first page"
	);
	uint64_t last_offset =
		(line + (PAGE_FILLING_COUNTER_COUNT - 1) * counter_bytes) %
		COUNTER_STORAGE_PAGE_SIZE;
	TEST_ASSERT_EQUAL(
		page_distance(
			last, (const struct counter_storage_page *)second
		),
		last_offset,
		"the last counter is not behind the line of the page it lies in"
	);
	last[TEST_COUNTER_SIZE - 1] = 1;
	TEST_ASSERT_EQUAL(
		second[last_offset / sizeof(uint64_t) + TEST_COUNTER_SIZE - 1],
		1,
		"a write through the last counter reaches its page"
	);

	counter_storage_free(storage);
	storage_arena_fini(&arena);
	registry_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// verifies that a storage continuing another one's pages keeps every
// carried counter where it was and places a new one behind them
static int
run_carried_counter_keeps_its_place_test(void) {
	struct registry_fixture fixture;
	TEST_ASSERT_SUCCESS(
		registry_fixture_init(&fixture, 2, TEST_COUNTER_SIZE),
		"failed to initialize registry fixture"
	);

	struct storage_arena arena;
	TEST_ASSERT_SUCCESS(
		storage_arena_init(&arena), "storage arena init failed"
	);

	// The next configuration keeps both counters and adds a third.
	struct counter_storage *first = counter_storage_spawn(
		&arena.memory_context, NULL, &fixture.registry
	);
	struct counter_registry *grown = registry_fixture_grow(&fixture, 3);
	TEST_ASSERT_NOT_NULL(first, "failed to spawn the first storage");
	TEST_ASSERT_NOT_NULL(grown, "failed to build the grown registry");
	for (uint64_t idx = 0; idx < fixture.registry.count; ++idx) {
		counter_get_address(idx, first)[0] = 100 + idx;
	}

	struct counter_storage *next =
		counter_storage_spawn(&arena.memory_context, first, grown);
	TEST_ASSERT_NOT_NULL(next, "failed to spawn the continuing storage");

	TEST_ASSERT_SUCCESS(
		continued_storage_keeps_carried_counters(first, next, grown),
		"the continuing storage misplaced a counter"
	);

	counter_storage_free(next);
	counter_registry_fini(grown);
	free(grown);
	counter_storage_free(first);
	storage_arena_fini(&arena);
	registry_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// verifies that a storage continuing a pool behind its line takes the
// page its grown counters move into and keeps the carried ones where
// they were
static int
run_grown_pool_keeps_carried_counters_test(void) {
	struct registry_fixture fixture;
	TEST_ASSERT_SUCCESS(
		registry_fixture_init(
			&fixture, PAGE_FILLING_COUNTER_COUNT, TEST_COUNTER_SIZE
		),
		"failed to initialize registry fixture"
	);

	struct storage_arena arena;
	TEST_ASSERT_SUCCESS(
		storage_arena_init(&arena), "storage arena init failed"
	);

	struct counter_storage *first = counter_storage_spawn(
		&arena.memory_context, NULL, &fixture.registry
	);
	TEST_ASSERT_NOT_NULL(first, "failed to spawn the first storage");
	uint64_t line = page_line(
		first_page(first, COUNTER_MAX_SIZE_EXP), TEST_COUNTER_SIZE
	);
	TEST_ASSERT(line != 0, "the scenario needs a page off the first line");
	TEST_ASSERT_EQUAL(
		first->pools[COUNTER_MAX_SIZE_EXP].block_count,
		2,
		"the pool takes the page its last counter moves into"
	);
	for (uint64_t idx = 0; idx < fixture.registry.count; ++idx) {
		counter_get_address(idx, first)[0] = 100 + idx;
	}

	// The next configuration doubles the counters: behind the line
	// they end in a third page.
	struct counter_registry *grown =
		registry_fixture_grow(&fixture, 2 * PAGE_FILLING_COUNTER_COUNT);
	TEST_ASSERT_NOT_NULL(grown, "failed to build the grown registry");

	struct counter_storage *next =
		counter_storage_spawn(&arena.memory_context, first, grown);
	TEST_ASSERT_NOT_NULL(next, "failed to spawn the continuing storage");
	TEST_ASSERT_EQUAL(
		next->pools[COUNTER_MAX_SIZE_EXP].block_count,
		3,
		"the continuing pool takes the page its last counter moves into"
	);

	TEST_ASSERT_SUCCESS(
		continued_storage_keeps_carried_counters(first, next, grown),
		"the continuing storage misplaced a counter"
	);

	counter_storage_free(next);
	counter_registry_fini(grown);
	free(grown);
	counter_storage_free(first);
	storage_arena_fini(&arena);
	registry_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	int poisoned_single_block_result = run_oom_scenario(
		SINGLE_BLOCK_COUNTER_COUNT,
		POISONED_ARENA_FILL,
		UNSHIFTED_SINGLE_BLOCK_COUNT
	);
	int zeroed_multi_block_result = run_oom_scenario(
		MULTI_BLOCK_COUNTER_COUNT,
		ZEROED_ARENA_FILL,
		UNSHIFTED_MULTI_BLOCK_COUNT
	);
	int emptied_registry_result = run_emptied_registry_takes_no_pages();
	if (poisoned_single_block_result != TEST_SUCCESS ||
	    zeroed_multi_block_result != TEST_SUCCESS ||
	    emptied_registry_result != TEST_SUCCESS ||
	    run_values_start_on_their_page_line_test() != TEST_SUCCESS ||
	    run_rows_stay_on_their_first_page_test() != TEST_SUCCESS ||
	    run_line_spills_pool_into_next_page_test() != TEST_SUCCESS ||
	    run_carried_counter_keeps_its_place_test() != TEST_SUCCESS ||
	    run_grown_pool_keeps_carried_counters_test() != TEST_SUCCESS) {
		return EXIT_FAILURE;
	}
	return EXIT_SUCCESS;
}
