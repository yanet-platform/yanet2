/*
 * Regression test for GH#2159: growing a module's runtime counter
 * registry array must never move a populated registry.
 *
 * A counter registry embeds shared-memory offsets relative to its own
 * address, so a registry whose bytes are copied to a new array slot
 * resolves its names and string index to shifted, bogus targets. The
 * growth path therefore allocates each registry out-of-line and
 * reallocates only the array of pointers to them; these scenarios drive
 * a second tag through that growth and then keep using the first
 * registry, including under swept arena exhaustion.
 *
 * GH#3413: a registry the module has no memory for is refused as an
 * exhausted resource, at its creation and at the link a publication
 * makes to the module it replaces.
 *
 * The exhaustion scenarios need a private allocator per round, fork
 * isolation and free-size introspection, which the shared in-process
 * harnesses cannot provide, hence a plain C test.
 */

#include "common/asan.h"
#include "common/memory.h"
#include "common/memory_block.h"
#include "common/test_assert.h"

#include "lib/controlplane/config/cp_module.h"
#include "lib/counters/counters.h"
#include "lib/errors/errors.h"

#include <inttypes.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/wait.h>
#include <unistd.h>

#define ARENA_BUFFER_SIZE MEMORY_BLOCK_ALLOCATOR_MAX_ALIGN
#define FULL_ARENA_SIZE (64u * 1024u)
#define SWEEP_MIN_ARENA_SIZE 256u
#define SWEEP_MAX_ARENA_SIZE (16u * 1024u)
#define SWEEP_STEP 8u
#define DRAIN_REQUEST_SIZE MEMORY_BLOCK_ALLOCATOR_MIN_SIZE

// Puts a fresh garbage-filled arena under its own allocator.
static void
arena_init(
	struct block_allocator *allocator, void *arena_buffer, size_t arena_size
) {
	// Round N+1 reuses a buffer the previous round's frees left
	// poisoned; lift the poison before overwriting it.
	asan_unpoison_memory_region(arena_buffer, arena_size);
	memset(arena_buffer, 0xa5, arena_size);
	block_allocator_init(allocator);
	block_allocator_put_arena(allocator, arena_buffer, arena_size);
}

// Builds a module whose runtime registry allocations come from a fresh
// poisoned arena of the given size carved out of arena_buffer.
static void
module_init(
	struct cp_module *module,
	struct block_allocator *allocator,
	void *arena_buffer,
	size_t arena_size
) {
	memset(module, 0, sizeof(*module));
	arena_init(allocator, arena_buffer, arena_size);
	memory_context_init(
		&module->entity.memory_context, "cp-module-test", allocator
	);
	strtcpy(module->type, "test", sizeof(module->type));
	strtcpy(module->name, "test0", sizeof(module->name));
}

// Tears the module down and requires the arena to come back whole.
//
// Every block the module and its registries borrowed must return, so
// the restored free size catches a growth or failure path that strands
// an allocation; the context's own counters are unreadable here because
// the teardown zeroes them.
static int
module_fini(
	struct cp_module *module,
	struct block_allocator *allocator,
	size_t initial_free_size
) {
	cp_module_fini(module);

	TEST_ASSERT_EQUAL(
		block_allocator_free_size(allocator),
		initial_free_size,
		"arena not fully restored after teardown"
	);
	block_allocator_fini(allocator);
	return TEST_SUCCESS;
}

// The block an allocation takes: the allocator rounds a request up to a
// whole power-of-two block.
static size_t
allocated_block_size(struct block_allocator *allocator, size_t size) {
	return block_allocator_pool_size(
		allocator,
		block_allocator_pool_index(allocator, size + 2 * ASAN_RED_ZONE)
	);
}

// Requires the error a refusal left to report an exhausted resource, and
// releases it.
static int
require_exhausted(yanet_error **err, const char *refusal, size_t arena_size) {
	TEST_ASSERT_NOT_NULL(
		*err, "%s left no error at arena size %zu", refusal, arena_size
	);
	TEST_ASSERT_EQUAL(
		yanet_error_kind(*err),
		YANET_ERROR_RESOURCE_EXHAUSTED,
		"%s at arena size %zu must report an exhausted resource",
		refusal,
		arena_size
	);
	yanet_error_free(*err);
	*err = NULL;
	return TEST_SUCCESS;
}

// What an arena is drained into, so that its blocks can go back.
struct arena_drain {
	struct memory_context *memory_context;
	void **blocks;
	size_t count;
};

// Takes whatever the arena still has, as smallest-size requests, so that
// the next allocation of any size is refused.
static int
arena_drain_take(struct arena_drain *drain, struct memory_context *context) {
	struct block_allocator *allocator = ADDR_OF(&context->block_allocator);
	size_t room = block_allocator_free_size(allocator) / DRAIN_REQUEST_SIZE;
	drain->memory_context = context;
	drain->count = 0;
	drain->blocks = malloc((room + 1) * sizeof(*drain->blocks));
	TEST_ASSERT_NOT_NULL(drain->blocks, "failed to allocate the drain");

	for (;;) {
		void *block = memory_balloc(context, DRAIN_REQUEST_SIZE);
		if (block == NULL) {
			break;
		}
		drain->blocks[drain->count++] = block;
	}

	TEST_ASSERT_EQUAL(
		block_allocator_free_size(allocator),
		0,
		"the arena must be left without a free block"
	);
	return TEST_SUCCESS;
}

// Returns every block the drain took.
static void
arena_drain_release(struct arena_drain *drain) {
	for (size_t idx = 0; idx < drain->count; ++idx) {
		memory_bfree(
			drain->memory_context,
			drain->blocks[idx],
			DRAIN_REQUEST_SIZE
		);
	}
	free(drain->blocks);
	drain->blocks = NULL;
	drain->count = 0;
}

// Refuses a fresh module's first tagged registry as an exhausted resource.
//
// The refusal must follow a given number of allocations, all returned:
// none when the registry's slot is what the module cannot afford, one
// when it is the pointer array behind it.
static int
run_registry_refusal(size_t arena_size, size_t taken) {
	void *arena_buffer =
		aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(arena_buffer, "failed to allocate arena buffer");

	struct block_allocator allocator;
	struct cp_module module;
	module_init(&module, &allocator, arena_buffer, arena_size);
	size_t initial_free_size = block_allocator_free_size(&allocator);

	yanet_error *err = NULL;
	uint64_t idx = UINT64_MAX;
	TEST_ASSERT(
		cp_module_counter_registry(&module, "first", &idx, &err) ==
			NULL,
		"the registry must be refused at arena size %zu",
		arena_size
	);
	char *message = yanet_error_format(err);
	TEST_ASSERT_NOT_NULL(message, "failed to format the refusal");
	TEST_ASSERT_STR_CONTAINS(
		message,
		"failed to allocate counter registry 'first' for module "
		"'test:test0'",
		"the refusal must name the registry and its module"
	);
	free(message);
	int exhausted = require_exhausted(&err, "the registry", arena_size);
	if (exhausted != TEST_SUCCESS) {
		return exhausted;
	}

	// The context counts what the module took and returned, which tells
	// the two allocations apart: the slot is what a fresh module takes
	// first, the pointer array what it takes second.
	TEST_ASSERT_EQUAL(
		module.entity.memory_context.balloc_count,
		taken,
		"unexpected allocations before the refusal at arena size %zu",
		arena_size
	);
	TEST_ASSERT_EQUAL(
		module.entity.memory_context.bfree_count,
		taken,
		"the refusal must return what it took at arena size %zu",
		arena_size
	);

	int fini_result = module_fini(&module, &allocator, initial_free_size);
	free(arena_buffer);
	return fini_result;
}

// verifies that a tagged registry whose slot the module has no memory
// for is refused as an exhausted resource
static int
run_slot_exhaustion_reports_exhausted_test(void) {
	struct block_allocator allocator;
	block_allocator_init(&allocator);

	// One granularity step short of the slot's block leaves the module
	// nothing to carve a slot from.
	size_t slot_block = allocated_block_size(
		&allocator, sizeof(struct cp_module_counter_registry)
	);
	return run_registry_refusal(
		slot_block - MEMORY_BLOCK_ALLOCATOR_MIN_SIZE, 0
	);
}

// verifies that a tagged registry whose pointer array the module has no
// memory for is refused as an exhausted resource
static int
run_array_exhaustion_reports_exhausted_test(void) {
	struct block_allocator allocator;
	block_allocator_init(&allocator);

	// An arena of exactly one slot block leaves nothing for the pointer
	// array behind it.
	size_t slot_block = allocated_block_size(
		&allocator, sizeof(struct cp_module_counter_registry)
	);
	return run_registry_refusal(slot_block, 1);
}

// Registers one counter of the given name.
static int
counter_register(
	struct counter_registry *registry, const char *name, yanet_error **err
) {
	TEST_ASSERT(
		counter_registry_register(registry, name, 2, err) !=
			COUNTER_INVALID,
		"failed to register counter '%s'",
		name
	);
	return TEST_SUCCESS;
}

// Prepares a fresh module for a publication: links its own registry and
// opens a tagged registry for its rules.
static int
module_rules_open(
	struct cp_module *module,
	struct counter_registry **rules,
	yanet_error **err
) {
	TEST_ASSERT_SUCCESS(
		counter_registry_init(
			&module->counter_registry,
			&module->entity.memory_context
		),
		"failed to initialize the module's registry"
	);
	TEST_ASSERT_SUCCESS(
		counter_registry_link(&module->counter_registry, NULL, err),
		"failed to link the module's registry"
	);
	*rules = cp_module_counter_registry(module, "rules", NULL, err);
	TEST_ASSERT_NOT_NULL(*rules, "failed to open the rules registry");
	return TEST_SUCCESS;
}

// A module over a private arena, as an agent's memory holds one, with the
// drain its exhaustion leaves.
struct test_module {
	void *arena_buffer;
	struct block_allocator allocator;
	size_t initial_free_size;
	struct cp_module module;
	// The module's tagged registry, opened with the module.
	struct counter_registry *rules;
	struct arena_drain drain;
};

// Builds a fresh module whose rules count a given number of counters,
// linked as a publication leaves them.
static int
test_module_init(
	struct test_module *owner, uint64_t carried, yanet_error **err
) {
	memset(owner, 0, sizeof(*owner));
	owner->arena_buffer =
		aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(
		owner->arena_buffer, "failed to allocate a module arena"
	);
	module_init(
		&owner->module,
		&owner->allocator,
		owner->arena_buffer,
		FULL_ARENA_SIZE
	);
	owner->initial_free_size = block_allocator_free_size(&owner->allocator);
	TEST_ASSERT_SUCCESS(
		module_rules_open(&owner->module, &owner->rules, err),
		"failed to open the rules registry"
	);

	char name[COUNTER_NAME_LEN];
	for (uint64_t idx = 0; idx < carried; ++idx) {
		snprintf(name, sizeof(name), "carried%" PRIu64, idx);
		TEST_ASSERT_SUCCESS(
			counter_register(owner->rules, name, err),
			"failed to register a carried counter"
		);
	}
	TEST_ASSERT_SUCCESS(
		counter_registry_link(owner->rules, NULL, err),
		"failed to link the rules registry"
	);
	return TEST_SUCCESS;
}

// Tears the module down and requires its arena to come back whole.
//
// The drain hands its blocks back through the module's context, which
// the teardown zeroes, so it goes first.
static int
test_module_fini(struct test_module *owner) {
	arena_drain_release(&owner->drain);
	int fini_result = module_fini(
		&owner->module, &owner->allocator, owner->initial_free_size
	);
	free(owner->arena_buffer);
	return fini_result;
}

// Publishes the module under the identity every test module carries.
static int
test_module_publish(
	struct test_module *owner,
	struct cp_module_registry *modules,
	yanet_error **err
) {
	TEST_ASSERT_SUCCESS(
		cp_module_registry_upsert(
			modules, "test", "test0", &owner->module, err
		),
		"failed to publish a module"
	);
	return TEST_SUCCESS;
}

// One allocation a publication asks of the replacement's memory, and the
// state that makes it the first such allocation to be refused.
struct publication_exhaustion_case {
	// The allocation that gives out.
	const char *allocation;
	// The message the refusal must carry below its registry link, down
	// to the allocation.
	const char *refusal;
	// Whether the replacement's own counters fill its names array.
	bool names_full;
	// Counters the replacement registers of its own.
	uint64_t own_counters;
	// Counters the running module hands over to be carried.
	uint64_t carried_counters;
	// Whether the running module holds a slot a counter released to it.
	bool released_slot;
};

// Requires a refused publication to report an exhausted resource and to
// leave the running module in place.
//
// Publishes the modules the case needs, then exhausts the replacement's
// arena so that the case's allocation is the first one refused.
static int
run_publication_exhaustion_case(
	const struct publication_exhaustion_case *tc,
	struct memory_context *registry_context
) {
	yanet_error *err = NULL;
	struct cp_module_registry modules;
	TEST_ASSERT_SUCCESS(
		cp_module_registry_init(registry_context, NULL, &modules, &err),
		"failed to initialize the module registry for want of %s",
		tc->allocation
	);

	// A carried counter ages out one publication later, so a running
	// module holding a released slot is the third of a line: the first
	// counts the counter, the second carries it, the running one lets it
	// go.
	struct test_module line[3];
	size_t line_len = 0;
	if (tc->released_slot) {
		TEST_ASSERT_SUCCESS(
			test_module_init(&line[0], 1, &err),
			"failed to build the first module for want of %s",
			tc->allocation
		);
		TEST_ASSERT_SUCCESS(
			test_module_publish(&line[0], &modules, &err),
			"failed to publish the first module for want of %s",
			tc->allocation
		);
		TEST_ASSERT_SUCCESS(
			test_module_init(&line[1], 0, &err),
			"failed to build the second module for want of %s",
			tc->allocation
		);
		TEST_ASSERT_SUCCESS(
			test_module_publish(&line[1], &modules, &err),
			"failed to publish the second module for want of %s",
			tc->allocation
		);
		line_len = 2;
	}
	struct test_module *running = &line[line_len++];
	TEST_ASSERT_SUCCESS(
		test_module_init(
			running,
			tc->released_slot ? 0 : tc->carried_counters,
			&err
		),
		"failed to build the running module for want of %s",
		tc->allocation
	);
	TEST_ASSERT_SUCCESS(
		test_module_publish(running, &modules, &err),
		"failed to publish the running module for want of %s",
		tc->allocation
	);

	// The replacement keeps the tag but names all of its counters anew.
	struct test_module replacement;
	TEST_ASSERT_SUCCESS(
		test_module_init(&replacement, 0, &err),
		"failed to build the replacement for want of %s",
		tc->allocation
	);
	char name[COUNTER_NAME_LEN];
	if (tc->names_full) {
		// The first carried counter has to grow the names array.
		TEST_ASSERT_SUCCESS(
			counter_register(replacement.rules, "own0", &err),
			"failed to register the first own counter"
		);
		while (replacement.rules->count < replacement.rules->capacity) {
			snprintf(
				name,
				sizeof(name),
				"own%" PRIu64,
				replacement.rules->count
			);
			TEST_ASSERT_SUCCESS(
				counter_register(replacement.rules, name, &err),
				"failed to fill the names array"
			);
		}
	}
	for (uint64_t own = 0; own < tc->own_counters; ++own) {
		snprintf(name, sizeof(name), "own%" PRIu64, own);
		TEST_ASSERT_SUCCESS(
			counter_register(replacement.rules, name, &err),
			"failed to register an own counter"
		);
	}
	TEST_ASSERT_SUCCESS(
		arena_drain_take(
			&replacement.drain,
			&replacement.module.entity.memory_context
		),
		"failed to exhaust the replacement for want of %s",
		tc->allocation
	);

	TEST_ASSERT(
		cp_module_registry_upsert(
			&modules, "test", "test0", &replacement.module, &err
		) == -1,
		"a publication without memory for %s must be refused",
		tc->allocation
	);
	char *message = yanet_error_format(err);
	TEST_ASSERT_NOT_NULL(message, "failed to format the refusal");
	TEST_ASSERT_STR_CONTAINS(
		message,
		"failed to link counter registry 'rules': ",
		"the refusal for want of %s must lead through the registry "
		"link",
		tc->allocation
	);
	TEST_ASSERT_STR_CONTAINS(
		message,
		tc->refusal,
		"the refusal must be for want of %s",
		tc->allocation
	);
	free(message);
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err),
		YANET_ERROR_RESOURCE_EXHAUSTED,
		"a publication refused for want of %s must report an exhausted "
		"resource",
		tc->allocation
	);
	yanet_error_free(err);

	// The refusal answers before the registry is touched.
	TEST_ASSERT(
		cp_module_registry_lookup(&modules, "test", "test0") ==
			&running->module,
		"a refused publication must leave the replaced module running"
	);

	cp_module_registry_fini(&modules);
	for (size_t idx = line_len; idx-- > 0;) {
		TEST_ASSERT_SUCCESS(
			test_module_fini(&line[idx]),
			"failed to release module %zu",
			idx
		);
	}
	return test_module_fini(&replacement);
}

// verifies that a publication refused for want of memory reports an
// exhausted resource and keeps the replaced module running
//
// One case per allocation a link makes, each the first its drained
// arena refuses.
static int
run_publication_exhaustion_reports_exhausted_test(void) {
	const struct publication_exhaustion_case cases[] = {
		{
			.allocation = "the names array",
			.refusal = "failed to expand counter registry: "
				   "failed to allocate counter names",
			.names_full = true,
			.carried_counters = 1,
		},
		{
			.allocation = "the string index",
			.refusal = "failed to insert counter registry index",
			.own_counters = 1,
			.carried_counters = 2,
		},
		{
			.allocation = "the free-slot list",
			.refusal = "failed to allocate free counter slots",
			.released_slot = true,
		},
	};

	// The module registry stands for the configuration a publication
	// installs into; every case gets its own.
	void *registry_buffer =
		aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(
		registry_buffer,
		"failed to allocate the module registry's arena"
	);
	struct block_allocator registry_allocator;
	arena_init(&registry_allocator, registry_buffer, FULL_ARENA_SIZE);
	struct memory_context registry_context;
	memory_context_init(
		&registry_context,
		"cp-module-registry-test",
		&registry_allocator
	);

	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		TEST_ASSERT_SUCCESS(
			run_publication_exhaustion_case(
				&cases[idx], &registry_context
			),
			"publication case %s failed",
			cases[idx].allocation
		);
	}

	memory_context_fini(&registry_context);
	free(registry_buffer);
	return TEST_SUCCESS;
}

// verifies that a registry registered before an array growth keeps
// resolving counters and backing per-worker storage afterwards
static int
run_first_registry_survives_growth_test(void) {
	void *arena_buffer =
		aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(arena_buffer, "failed to allocate arena buffer");

	struct block_allocator allocator;
	struct cp_module module;
	module_init(&module, &allocator, arena_buffer, FULL_ARENA_SIZE);
	size_t initial_free_size = block_allocator_free_size(&allocator);

	yanet_error *err = NULL;

	uint64_t first_idx = UINT64_MAX;
	struct counter_registry *first =
		cp_module_counter_registry(&module, "first", &first_idx, &err);
	TEST_ASSERT_NOT_NULL(first, "first tag registration failed");
	TEST_ASSERT_EQUAL(first_idx, 0, "unexpected first registry index");

	uint64_t c0 = counter_registry_register(first, "c0", 2, &err);
	TEST_ASSERT(c0 != COUNTER_INVALID, "c0 registration failed");

	uint64_t second_idx = UINT64_MAX;
	struct counter_registry *second = cp_module_counter_registry(
		&module, "second", &second_idx, &err
	);
	TEST_ASSERT_NOT_NULL(second, "second tag registration failed");
	TEST_ASSERT_EQUAL(second_idx, 1, "unexpected second registry index");

	// The first registry must resolve through its own offsets after the
	// array growth: re-registering the pre-growth counter resolves to
	// its existing id, and a fresh counter goes through the same names
	// and string index.
	TEST_ASSERT(
		counter_registry_register(first, "c0", 2, &err) == c0,
		"pre-growth counter no longer resolves"
	);
	uint64_t c1 = counter_registry_register(first, "c1", 2, &err);
	TEST_ASSERT(c1 != COUNTER_INVALID, "c1 registration failed");

	TEST_ASSERT_SUCCESS(
		counter_registry_link(first, NULL, &err),
		"failed to link the first registry"
	);

	struct counter_storage *storage = counter_storage_spawn(
		&module.entity.memory_context, NULL, first
	);
	TEST_ASSERT_NOT_NULL(
		storage, "failed to spawn storage for the first registry"
	);

	uint64_t *c0_value =
		counter_handle_get_value(counter_get_value_handle(c0, storage));
	uint64_t *c1_value =
		counter_handle_get_value(counter_get_value_handle(c1, storage));
	*c0_value += 1;
	*c1_value += 2;
	TEST_ASSERT_EQUAL(*c0_value, 1, "c0 storage round-trip failed");
	TEST_ASSERT_EQUAL(*c1_value, 2, "c1 storage round-trip failed");

	counter_storage_free(storage);

	uint64_t idx = UINT64_MAX;
	TEST_ASSERT(
		cp_module_counter_registry(&module, "first", &idx, &err) ==
				first &&
			idx == 0,
		"first tag no longer resolves to its registry"
	);
	TEST_ASSERT(
		cp_module_counter_registry(&module, "second", &idx, &err) ==
				second &&
			idx == 1,
		"second tag no longer resolves to its registry"
	);

	int fini_result = module_fini(&module, &allocator, initial_free_size);
	free(arena_buffer);
	return fini_result;
}

enum sweep_outcome {
	OUTCOME_FIRST_FAILED,
	OUTCOME_GROWTH_FAILED,
	OUTCOME_GROWN,
};

// One exhaustion round: registers the first tag and one counter, then
// drives the array growth, and checks whichever state the arena leaves.
static int
run_sweep_round(
	void *arena_buffer, size_t arena_size, enum sweep_outcome *outcome
) {
	struct block_allocator allocator;
	struct cp_module module;
	module_init(&module, &allocator, arena_buffer, arena_size);
	size_t initial_free_size = block_allocator_free_size(&allocator);

	yanet_error *err = NULL;

	struct counter_registry *first =
		cp_module_counter_registry(&module, "first", NULL, &err);
	// The first counter registered on a fresh registry always gets id
	// zero; anything else means the registry resolves to the wrong
	// arena address.
	if (first == NULL ||
	    counter_registry_register(first, "c0", 2, &err) != 0) {
		*outcome = OUTCOME_FIRST_FAILED;
		int exhausted = require_exhausted(
			&err, "the first registry", arena_size
		);
		if (exhausted != TEST_SUCCESS) {
			return exhausted;
		}
		return module_fini(&module, &allocator, initial_free_size);
	}

	struct counter_registry *second =
		cp_module_counter_registry(&module, "second", NULL, &err);
	if (second == NULL) {
		*outcome = OUTCOME_GROWTH_FAILED;
		int exhausted =
			require_exhausted(&err, "the array growth", arena_size);
		if (exhausted != TEST_SUCCESS) {
			return exhausted;
		}

		// The failed growth must leave the previous array in place:
		// the first registry still answers by tag and keeps resolving
		// and re-registering its counter through its own offsets.
		uint64_t idx = UINT64_MAX;
		TEST_ASSERT(
			cp_module_counter_registry(
				&module, "first", &idx, &err
			) == first &&
				idx == 0,
			"first registry lost after a failed growth at arena "
			"size %zu",
			arena_size
		);
		TEST_ASSERT(
			counter_registry_register(first, "c0", 2, &err) == 0,
			"counter lookup broke after a failed growth at arena "
			"size %zu",
			arena_size
		);
		TEST_ASSERT(
			counter_registry_register(first, "c0", 2, &err) == 0,
			"counter re-registration broke after a failed growth "
			"at arena size %zu",
			arena_size
		);
	} else {
		*outcome = OUTCOME_GROWN;
	}

	return module_fini(&module, &allocator, initial_free_size);
}

// verifies that an allocation failure while growing the registry array
// leaves the previous array intact, usable and fully reclaimable
static int
run_growth_failure_sweep_test(void) {
	void *arena_buffer =
		aligned_alloc(ARENA_BUFFER_SIZE, ARENA_BUFFER_SIZE);
	TEST_ASSERT_NOT_NULL(arena_buffer, "failed to allocate arena buffer");

	bool saw_growth_failed = false;
	bool saw_grown = false;

	for (size_t arena_size = SWEEP_MIN_ARENA_SIZE;
	     arena_size <= SWEEP_MAX_ARENA_SIZE;
	     arena_size += SWEEP_STEP) {
		enum sweep_outcome outcome;
		TEST_ASSERT_SUCCESS(
			run_sweep_round(arena_buffer, arena_size, &outcome),
			"sweep round failed at arena size %zu",
			arena_size
		);
		saw_growth_failed |= outcome == OUTCOME_GROWTH_FAILED;
		saw_grown |= outcome == OUTCOME_GROWN;
	}

	free(arena_buffer);

	TEST_ASSERT(
		saw_growth_failed,
		"sweep never hit an allocation failure during growth"
	);
	TEST_ASSERT(saw_grown, "sweep never grew the registry array");
	return TEST_SUCCESS;
}

// Isolates one scenario so a crash is reported as a failure of that
// scenario by name.
static int
run_isolated(const char *name, int (*scenario)(void)) {
	pid_t pid = fork();
	TEST_ASSERT(pid >= 0, "fork failed");
	if (pid == 0) {
		_exit(scenario() == TEST_SUCCESS ? EXIT_SUCCESS : EXIT_FAILURE);
	}

	int child_status = 0;
	TEST_ASSERT(waitpid(pid, &child_status, 0) == pid, "waitpid failed");
	TEST_ASSERT(
		WIFEXITED(child_status) && WEXITSTATUS(child_status) == 0,
		"scenario %s failed with status %d",
		name,
		child_status
	);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const struct {
		const char *name;
		int (*scenario)(void);
	} scenarios[] = {
		{"first registry survives growth",
		 run_first_registry_survives_growth_test},
		{"growth failure sweep", run_growth_failure_sweep_test},
		{"slot exhaustion reports exhausted",
		 run_slot_exhaustion_reports_exhausted_test},
		{"array exhaustion reports exhausted",
		 run_array_exhaustion_reports_exhausted_test},
		{"publication exhaustion reports exhausted",
		 run_publication_exhaustion_reports_exhausted_test},
	};
	for (size_t idx = 0; idx < sizeof(scenarios) / sizeof(scenarios[0]);
	     ++idx) {
		if (run_isolated(
			    scenarios[idx].name, scenarios[idx].scenario
		    ) != TEST_SUCCESS) {
			return EXIT_FAILURE;
		}
	}
	return EXIT_SUCCESS;
}
