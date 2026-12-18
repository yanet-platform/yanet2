// Generation commit pass: module and device commit handlers run
// exactly once per config item as a preparation hook.
//
// Pins the once-per-item semantics (a repeated pass on an already
// committed generation or an item carried over unchanged must not
// re-run handlers, a replaced or newly inserted item must), the
// silent skip of handlers never registered and of out-of-range slot
// indices, that the harness deliverance path runs the handlers during
// its in-place delivery, that the delivery wait completes once a
// real worker holds the delivered context, and that a mapping error
// refuses the generation.

#include <errno.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#include "common/exp_array.h"
#include "common/memory.h"
#include "common/memory_address.h"
#include "common/shm_vmap.h"
#include "common/test_assert.h"

#include "lib/controlplane/config/cp_device.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/registry.h"
#include "lib/controlplane/config/registry_sanitize.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/pipeline/econtext.h"
#include "lib/logging/log.h"
#include "lib/tests/dataplane/fixture.h"

// Registry capacity for the ownerless test registries; two entries per
// generation is the most any scenario registers.
#define COMMIT_TEST_REGISTRY_CAPACITY 4

// Invocation counters shared by the counting handlers.
static uint64_t commit_test_module_runs;
static uint64_t commit_test_device_runs;

static void
commit_test_module_count(
	struct dp_config *dp_config, struct cp_module *cp_module
) {
	(void)dp_config;
	(void)cp_module;
	commit_test_module_runs += 1;
}

static void
commit_test_device_count(
	struct dp_config *dp_config, struct cp_device *cp_device
) {
	(void)dp_config;
	(void)cp_device;
	commit_test_device_runs += 1;
}

// Check both of a generation's registries after a mutation.
//
// This suite compiles the inline registry mutations without the
// library's sanitize flag, so the checks are explicit.
static void
commit_test_check(struct cp_config_gen *gen) {
	registry_sanitize_index(
		&gen->module_registry.entity_registry.registry, NULL
	);
	registry_sanitize_index(
		&gen->device_registry.entity_registry.registry, NULL
	);
}

// Builds an empty generation with ownerless module and device
// registries on the fixture's memory context.
static int
commit_test_gen_init(
	struct dp_config *cfg, struct cp_config_gen *gen, uint64_t gen_number
) {
	memset(gen, 0, sizeof(*gen));
	gen->gen = gen_number;

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->module_registry.entity_registry.registry,
		    COMMIT_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->module_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	if (registry_init(
		    &cfg->memory_context,
		    NULL,
		    &gen->device_registry.entity_registry.registry,
		    COMMIT_TEST_REGISTRY_CAPACITY
	    )) {
		return -1;
	}
	SET_OFFSET_OF(
		&gen->device_registry.entity_registry.memory_context,
		&cfg->memory_context
	);

	return 0;
}

// Appends a dataplane module slot to the config and registers a
// module config in the generation pointing at it, mirroring what
// module loading and a generation upsert do together.
static int
commit_test_add_module(
	struct dp_config *cfg,
	struct cp_config_gen *gen,
	struct cp_module *cp_module,
	module_commit_handler commit_handler
) {
	struct dp_module *dp_modules = ADDR_OF(&cfg->dp_modules);
	if (mem_array_expand_exp(
		    &cfg->memory_context,
		    (void **)&dp_modules,
		    sizeof(*dp_modules),
		    &cfg->module_count
	    )) {
		return -1;
	}
	SET_OFFSET_OF(&cfg->dp_modules, dp_modules);

	memset(cp_module, 0, sizeof(*cp_module));
	registry_item_init(&cp_module->entity.config_item);
	snprintf(cp_module->type, sizeof(cp_module->type), "%s", "test");
	snprintf(cp_module->name, sizeof(cp_module->name), "%s", "m0");
	cp_module->dp_module_idx = cfg->module_count - 1;

	struct dp_module *dp_module =
		ADDR_OF(&cfg->dp_modules) + cp_module->dp_module_idx;
	dp_module->commit_handler = commit_handler;

	int ret = registry_insert(
		&gen->module_registry.entity_registry.registry,
		NULL,
		&cp_module->entity.config_item
	);
	commit_test_check(gen);
	return ret;
}

// Appends a dataplane device slot to the config and registers a
// device config in the generation pointing at it.
static int
commit_test_add_device(
	struct dp_config *cfg,
	struct cp_config_gen *gen,
	struct cp_device *cp_device,
	device_commit_handler commit_handler
) {
	struct dp_device *dp_devices = ADDR_OF(&cfg->dp_devices);
	if (mem_array_expand_exp(
		    &cfg->memory_context,
		    (void **)&dp_devices,
		    sizeof(*dp_devices),
		    &cfg->device_count
	    )) {
		return -1;
	}
	SET_OFFSET_OF(&cfg->dp_devices, dp_devices);

	memset(cp_device, 0, sizeof(*cp_device));
	registry_item_init(&cp_device->entity.config_item);
	snprintf(cp_device->type, sizeof(cp_device->type), "%s", "test");
	snprintf(cp_device->name, sizeof(cp_device->name), "%s", "d0");
	cp_device->dp_device_idx = cfg->device_count - 1;

	struct dp_device *dp_device =
		ADDR_OF(&cfg->dp_devices) + cp_device->dp_device_idx;
	dp_device->commit_handler = commit_handler;

	int ret = registry_insert(
		&gen->device_registry.entity_registry.registry,
		NULL,
		&cp_device->entity.config_item
	);
	commit_test_check(gen);
	return ret;
}

// Wires a single worker into the config, standing in for the
// per-instance worker array the assigner walks.
static int
commit_test_wire_worker(struct dp_config *cfg, struct dp_worker *worker) {
	memset(worker, 0, sizeof(*worker));

	struct dp_worker **workers = (struct dp_worker **)memory_balloc(
		&cfg->memory_context, sizeof(struct dp_worker *)
	);
	TEST_ASSERT_NOT_NULL(workers, "worker array alloc failed");
	SET_OFFSET_OF(workers, worker);
	SET_OFFSET_OF(&cfg->workers, workers);
	cfg->worker_count = 1;

	return TEST_SUCCESS;
}

// Verifies that the commit pass runs each module and device handler
// exactly once per item: neither a second pass on the same generation
// nor a successor generation carrying the same items re-invokes it.
static int
test_commit_runs_once_per_gen(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct cp_config_gen gen;
	struct cp_module cp_module;
	struct cp_device cp_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen, 7), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen, &cp_module, commit_test_module_count
		),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			cfg, &gen, &cp_device, commit_test_device_count
		),
		"add device failed"
	);

	commit_test_module_runs = 0;
	commit_test_device_runs = 0;

	dp_config_prepare_gen(cfg, &gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		1,
		"module handler must run once on first commit"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		1,
		"device handler must run once on first commit"
	);

	dp_config_prepare_gen(cfg, &gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		1,
		"a committed generation must not re-run the module handler"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		1,
		"a committed generation must not re-run the device handler"
	);

	struct cp_config_gen next_gen;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &next_gen, 8), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		registry_insert(
			&next_gen.module_registry.entity_registry.registry,
			NULL,
			&cp_module.entity.config_item
		),
		"carry module failed"
	);
	TEST_ASSERT_SUCCESS(
		registry_insert(
			&next_gen.device_registry.entity_registry.registry,
			NULL,
			&cp_device.entity.config_item
		),
		"carry device failed"
	);
	commit_test_check(&next_gen);
	dp_config_prepare_gen(cfg, &next_gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		1,
		"an item carried over unchanged must not re-run the module "
		"handler"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		1,
		"an item carried over unchanged must not re-run the device "
		"handler"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that an item replaced by a new one at the same index and an
// item inserted into a previously empty slot run their handlers, while
// the item carried over beside them does not.
static int
test_commit_runs_for_new_items_only(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct cp_config_gen first_gen;
	struct cp_module first_module;
	struct cp_device first_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &first_gen, 1), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &first_gen, &first_module, commit_test_module_count
		),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			cfg, &first_gen, &first_device, commit_test_device_count
		),
		"add device failed"
	);

	commit_test_module_runs = 0;
	commit_test_device_runs = 0;

	dp_config_prepare_gen(cfg, &first_gen);
	TEST_ASSERT_EQUAL(commit_test_module_runs, 1, "first module must run");
	TEST_ASSERT_EQUAL(commit_test_device_runs, 1, "first device must run");

	struct cp_config_gen replaced_gen;
	struct cp_module replaced_module;
	struct cp_device replaced_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &replaced_gen, 2), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg,
			&replaced_gen,
			&replaced_module,
			commit_test_module_count
		),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			cfg,
			&replaced_gen,
			&replaced_device,
			commit_test_device_count
		),
		"add device failed"
	);
	dp_config_prepare_gen(cfg, &replaced_gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		2,
		"a module replaced at the same index must run its handler"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		2,
		"a device replaced at the same index must run its handler"
	);

	struct cp_config_gen inserted_gen;
	struct cp_module inserted_module;
	struct cp_device inserted_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &inserted_gen, 3), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		registry_insert(
			&inserted_gen.module_registry.entity_registry.registry,
			NULL,
			&replaced_module.entity.config_item
		),
		"carry module failed"
	);
	TEST_ASSERT_SUCCESS(
		registry_insert(
			&inserted_gen.device_registry.entity_registry.registry,
			NULL,
			&replaced_device.entity.config_item
		),
		"carry device failed"
	);
	commit_test_check(&inserted_gen);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg,
			&inserted_gen,
			&inserted_module,
			commit_test_module_count
		),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			cfg,
			&inserted_gen,
			&inserted_device,
			commit_test_device_count
		),
		"add device failed"
	);
	dp_config_prepare_gen(cfg, &inserted_gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		3,
		"only the inserted module may run its handler"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		3,
		"only the inserted device may run its handler"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that modules and devices which registered no commit handler
// are skipped without disturbing the pass.
static int
test_null_handlers_skipped(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct cp_config_gen gen;
	struct cp_module cp_module;
	struct cp_device cp_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen, 1), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen, &cp_module, NULL),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(cfg, &gen, &cp_device, NULL),
		"add device failed"
	);

	dp_config_prepare_gen(cfg, &gen);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that an item whose slot index points past the loaded array
// is skipped defensively while the valid items' handlers still run,
// and that the skipped generation commit does not re-run them.
static int
test_out_of_range_indices_skip(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct cp_config_gen gen;
	struct cp_module cp_module;
	struct cp_device cp_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen, 2), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen, &cp_module, commit_test_module_count
		),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			cfg, &gen, &cp_device, commit_test_device_count
		),
		"add device failed"
	);
	cp_module.dp_module_idx = cfg->module_count;
	cp_device.dp_device_idx = cfg->device_count;

	commit_test_module_runs = 0;
	commit_test_device_runs = 0;

	dp_config_prepare_gen(cfg, &gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		0,
		"no handler may run for an out-of-range index"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		0,
		"no handler may run for an out-of-range index"
	);

	// The skip is defensive only: a successor generation with valid
	// items commits and runs the handlers.
	struct cp_config_gen next_gen;
	struct cp_module next_module;
	struct cp_device next_device;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &next_gen, 3), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &next_gen, &next_module, commit_test_module_count
		),
		"add module failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_device(
			cfg, &next_gen, &next_device, commit_test_device_count
		),
		"add device failed"
	);
	dp_config_prepare_gen(cfg, &next_gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		1,
		"the counting handler must run once for the successor"
	);
	TEST_ASSERT_EQUAL(
		commit_test_device_runs,
		1,
		"the counting device handler must run once for the successor"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that an absent generation commits nothing.
static int
test_null_gen_commits_nothing(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	TEST_ASSERT_SUCCESS(
		dp_config_prepare_gen(cfg, NULL), "absent generation refused"
	);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that the harness deliverance path runs the commit handlers
// during its in-place delivery under the round lock, exactly once per
// generation.
static int
test_external_round_delivery_runs_handlers(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	pthread_mutex_init(dp_config_external_round_lock(cfg), NULL);
	cfg->external_worker_rounds = true;

	struct cp_config_gen gen;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen, 11), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen, &cp_module, commit_test_module_count
		),
		"add module failed"
	);

	commit_test_module_runs = 0;

	TEST_ASSERT_SUCCESS(
		dp_config_deliver_gen(cfg, &gen), "harness delivery refused"
	);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		1,
		"the commit pass must run inside the harness delivery"
	);
	dp_config_wait_for_gen(cfg, &gen);
	TEST_ASSERT_EQUAL(
		commit_test_module_runs,
		1,
		"the committed generation must not re-run the handler"
	);

	pthread_mutex_destroy(dp_config_external_round_lock(cfg));
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that the delivery wait completes once a real worker holds
// the generation's context and has acknowledged it — the observation
// walks the worker array and the generation's own context array
// rather than an empty loop.
static int
test_wait_completes_on_real_worker(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	struct cp_config_gen gen;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen, 9), "gen init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen, &cp_module, commit_test_module_count
		),
		"add module failed"
	);
	dp_config_prepare_gen(cfg, &gen);

	// Leave the worker in the state the assigner and the worker
	// itself produce after a delivery: it holds the generation's
	// context (released store, as the assigner writes it) and has
	// acknowledged the generation.
	struct dp_worker worker;
	TEST_ASSERT_SUCCESS(
		commit_test_wire_worker(cfg, &worker), "worker wiring failed"
	);
	struct config_gen_ectx *config_gen_ectx =
		(struct config_gen_ectx *)memory_balloc(
			&cfg->memory_context, sizeof(struct config_gen_ectx)
		);
	TEST_ASSERT_NOT_NULL(config_gen_ectx, "ectx alloc failed");
	memset(config_gen_ectx, 0, sizeof(*config_gen_ectx));
	struct config_gen_ectx **config_gen_ectxs =
		(struct config_gen_ectx **)memory_balloc(
			&cfg->memory_context, sizeof(struct config_gen_ectx *)
		);
	TEST_ASSERT_NOT_NULL(config_gen_ectxs, "ectx array alloc failed");
	SET_OFFSET_OF(config_gen_ectxs, config_gen_ectx);
	SET_OFFSET_OF(&gen.config_gen_ectxs, config_gen_ectxs);
	gen.config_gen_ectx_count = 1;
	ATOMIC_SET_OFFSET_OF(&worker.config_gen_ectx, config_gen_ectx);
	worker.gen = gen.gen;

	// Watchdog: a broken observation must fail the suite, not hang it.
	alarm(10);
	dp_config_wait_for_gen(cfg, &gen);
	alarm(0);

	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Checks whether any mapping in procfs backed by the given file descriptor
// overlaps the half-open virtual address range.
static int
commit_test_has_fd_vma(int fd, const void *start, size_t len) {
	struct stat st;
	if (fstat(fd, &st) != 0) {
		return -1;
	}
	FILE *fp = fopen("/proc/self/maps", "r");
	if (fp == NULL) {
		return -1;
	}
	uintptr_t range_start = (uintptr_t)start;
	uintptr_t range_end = range_start + len;
	int found = 0;
	char line[512];
	while (fgets(line, sizeof(line), fp) != NULL) {
		unsigned long long vma_start = 0;
		unsigned long long vma_end = 0;
		unsigned long long offset = 0;
		unsigned long long inode = 0;
		char perms[8];
		char dev[32];
		if (sscanf(line,
			   "%llx-%llx %7s %llx %31s %llu",
			   &vma_start,
			   &vma_end,
			   perms,
			   &offset,
			   dev,
			   &inode) != 6) {
			continue;
		}
		if (inode == (unsigned long long)st.st_ino &&
		    (uintptr_t)vma_start < range_end &&
		    range_start < (uintptr_t)vma_end) {
			found = 1;
			break;
		}
	}
	fclose(fp);
	return found;
}

// Verifies one worker acknowledgement order for deferred virtual-mapping
// reaping, checking that the mapping stays live and readable while either
// worker lags and disappears completely once both workers catch up.
static int
commit_test_vmap_reap_order(bool worker0_first) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	long raw_page = sysconf(_SC_PAGESIZE);
	TEST_ASSERT(raw_page > 0, "invalid host page size");
	const size_t page = (size_t)raw_page;
	const size_t backing_size = 8 * page;

	int fd = memfd_create("commit_test_vmap", MFD_CLOEXEC);
	TEST_ASSERT(fd >= 0, "memfd_create failed");
	TEST_ASSERT_SUCCESS(ftruncate(fd, (off_t)backing_size), "ftruncate");

	uint8_t *backing = mmap(
		NULL, backing_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
	TEST_ASSERT(backing != MAP_FAILED, "mmap backing failed");

	TEST_ASSERT_SUCCESS(
		dp_vmap_attach_storage(cfg, fd, backing, 0, backing_size),
		"dp_vmap_attach_storage failed"
	);

	// Seed pages 4 and 2 out of order so stitched reads prove MMU aliasing.
	backing[4 * page] = 0x11;
	backing[4 * page + page - 1] = 0x22;
	backing[2 * page] = 0x33;
	backing[2 * page + page - 1] = 0x44;

	struct shm_vmap_extent *extents =
		(struct shm_vmap_extent *)(backing + page);
	SET_OFFSET_OF(&extents[0].block, backing + 4 * page);
	extents[0].bytes = page;
	SET_OFFSET_OF(&extents[1].block, backing + 2 * page);
	extents[1].bytes = page;

	struct shm_vmap_desc *desc =
		(struct shm_vmap_desc *)(backing + 3 * page);
	memset(desc, 0, sizeof(*desc));
	SET_OFFSET_OF(&desc->extents, extents);
	desc->extent_count = 2;
	desc->total_bytes = 2 * page;
	desc->elem_len = 2 * page;

	struct cp_config_gen gen1;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen1, 1), "gen1 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen1, &cp_module, NULL),
		"add module failed"
	);
	SET_OFFSET_OF(&cp_module.entity.vmaps, desc);
	cp_module.entity.vmap_id = 1;
	cp_module.entity.vmap_extent_count = 2;

	// Wire two real workers both running generation 1.
	struct dp_worker w0;
	struct dp_worker w1;
	memset(&w0, 0, sizeof(w0));
	memset(&w1, 0, sizeof(w1));
	w0.gen = 1;
	w1.gen = 1;
	struct dp_worker **workers = (struct dp_worker **)memory_balloc(
		&cfg->memory_context, 2 * sizeof(struct dp_worker *)
	);
	TEST_ASSERT_NOT_NULL(workers, "worker array alloc failed");
	SET_OFFSET_OF(&workers[0], &w0);
	SET_OFFSET_OF(&workers[1], &w1);
	SET_OFFSET_OF(&cfg->workers, workers);
	cfg->worker_count = 2;

	dp_config_prepare_gen(cfg, &gen1);
	void *resolved = NULL;
	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(cfg, desc, &resolved),
		0,
		"dp_vmap_resolve failed"
	);
	uint8_t *view = resolved;
	TEST_ASSERT_NOT_NULL(view, "dp_vmap_resolve returned NULL");
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, view, 2 * page),
		1,
		"reservation must be present in /proc/self/maps after mount"
	);
	TEST_ASSERT_EQUAL(view[0], 0x11, "extent 0 start mismatch");
	TEST_ASSERT_EQUAL(view[page - 1], 0x22, "extent 0 end mismatch");
	TEST_ASSERT_EQUAL(view[page], 0x33, "extent 1 start mismatch");
	TEST_ASSERT_EQUAL(view[2 * page - 1], 0x44, "extent 1 end mismatch");

	// Drop the module in generation 2 so its reservation enters retirement.
	struct cp_config_gen gen2;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen2, 2), "gen2 init failed"
	);
	dp_config_prepare_gen(cfg, &gen2);

	struct dp_vmap_stats stats;
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.active_entities, 0, "expected 0 active");
	TEST_ASSERT_EQUAL(stats.retired_entities, 1, "expected 1 retired");
	TEST_ASSERT_EQUAL(stats.munmap_calls, 0, "expected 0 munmaps");

	// Advance only one worker and confirm the old view remains mapped and
	// readable while the other worker still lags at generation 1.
	struct dp_worker *first = worker0_first ? &w0 : &w1;
	struct dp_worker *second = worker0_first ? &w1 : &w0;
	__atomic_store_n(&first->gen, 2, __ATOMIC_RELEASE);
	dp_vmap_reap(cfg);
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(
		stats.retired_entities,
		1,
		"reap must wait while either worker lags at gen 1"
	);
	TEST_ASSERT_EQUAL(
		stats.munmap_calls, 0, "must not unmap before min(worker->gen)"
	);
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, view, 2 * page),
		1,
		"retired reservation must stay mapped while a worker lags"
	);
	TEST_ASSERT_EQUAL(view[0], 0x11, "lagging read extent 0 start");
	TEST_ASSERT_EQUAL(view[page - 1], 0x22, "lagging read extent 0 end");
	TEST_ASSERT_EQUAL(view[page], 0x33, "lagging read extent 1 start");
	TEST_ASSERT_EQUAL(
		view[2 * page - 1], 0x44, "lagging read extent 1 end"
	);

	// Once the lagging worker catches up, reap releases the reservation in
	// one unmap and the entire virtual range vanishes from /proc/self/maps.
	__atomic_store_n(&second->gen, 2, __ATOMIC_RELEASE);
	dp_vmap_reap(cfg);
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.retired_entities, 0, "expected 0 retired");
	TEST_ASSERT_EQUAL(stats.munmap_calls, 1, "expected 1 batched munmap");
	TEST_ASSERT_EQUAL(stats.reap_count, 1, "expected 1 reap");
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, view, 2 * page),
		0,
		"entire reservation must disappear from /proc/self/maps after "
		"reap"
	);

	dp_vmap_detach_storage(cfg);
	munmap(backing, backing_size);
	close(fd);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that retirement reaping with real workers waits until every worker
// acknowledges the retirement generation across both acknowledgement orders.
static int
test_vmap_reap_waits_for_slowest_worker(void) {
	if (commit_test_vmap_reap_order(false) != TEST_SUCCESS) {
		return TEST_FAILED;
	}
	return commit_test_vmap_reap_order(true);
}

// Mapping budget margin the dataplane keeps for the process's own growth.
#define COMMIT_TEST_VMA_MARGIN 4096ULL

// View the joined module's commit handler resolves for its descriptor, and
// the status of that resolve.
static uint8_t *commit_test_joined_view;
static int commit_test_joined_rc;

static void
commit_test_resolve_joined(
	struct dp_config *dp_config, struct cp_module *cp_module
) {
	void *resolved = NULL;
	commit_test_joined_rc = dp_vmap_resolve(
		dp_config, ADDR_OF(&cp_module->entity.vmaps), &resolved
	);
	commit_test_joined_view = resolved;
}

// Verifies that the descriptor of an entity the next generation drops can
// join a new entity of that generation, as on a handover or when an in-place
// delete frees memory the next generation reuses.
//
// Mounts are found by entity and identifier, so the descriptor resolves to a
// fresh reservation over its new extents, already when module commit runs,
// while the retired one keeps the old view for lagging workers until the reap.
// The instance also shares the process mapping budget with two others.
static int
test_vmap_descriptor_joins_new_entity(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test_join", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;

	long raw_page = sysconf(_SC_PAGESIZE);
	TEST_ASSERT(raw_page > 0, "invalid host page size");
	const size_t page = (size_t)raw_page;
	const size_t backing_size = 8 * page;

	int fd = memfd_create("commit_test_vmap_join", MFD_CLOEXEC);
	TEST_ASSERT(fd >= 0, "memfd_create failed");
	TEST_ASSERT_SUCCESS(ftruncate(fd, (off_t)backing_size), "ftruncate");
	uint8_t *backing = mmap(
		NULL, backing_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
	TEST_ASSERT(backing != MAP_FAILED, "mmap backing failed");
	cfg->instance_count = 3;
	TEST_ASSERT_SUCCESS(
		dp_vmap_attach_storage(cfg, fd, backing, 0, backing_size),
		"dp_vmap_attach_storage failed"
	);

	// Each instance takes its share of the process map limit, less a growth
	// margin, halved for blue-green replacement.
	TEST_ASSERT(cfg->vmap_vma_budget > 0, "budget must be positive");
	unsigned long long max_map_count = 0;
	FILE *fp = fopen("/proc/sys/vm/max_map_count", "r");
	if (fp != NULL) {
		if (fscanf(fp, "%llu", &max_map_count) != 1) {
			max_map_count = 0;
		}
		fclose(fp);
	}
	if (max_map_count > COMMIT_TEST_VMA_MARGIN) {
		TEST_ASSERT(
			cfg->vmap_vma_budget * 2 * cfg->instance_count <=
				max_map_count - COMMIT_TEST_VMA_MARGIN,
			"instances must share the map limit less the margin"
		);
	}

	// Pages 4 and 2 back the dropped entity. Pages 5 and 6 back the new
	// one.
	backing[4 * page] = 0x11;
	backing[2 * page] = 0x33;
	backing[5 * page] = 0x55;
	backing[5 * page + page - 1] = 0x66;
	backing[6 * page] = 0x77;
	backing[6 * page + page - 1] = 0x88;

	struct shm_vmap_extent *extents =
		(struct shm_vmap_extent *)(backing + page);
	SET_OFFSET_OF(&extents[0].block, backing + 4 * page);
	extents[0].bytes = page;
	SET_OFFSET_OF(&extents[1].block, backing + 2 * page);
	extents[1].bytes = page;

	struct shm_vmap_desc *desc =
		(struct shm_vmap_desc *)(backing + 3 * page);
	memset(desc, 0, sizeof(*desc));
	SET_OFFSET_OF(&desc->extents, extents);
	desc->extent_count = 2;
	desc->total_bytes = 2 * page;
	desc->elem_len = 2 * page;

	struct dp_worker worker;
	TEST_ASSERT_SUCCESS(
		commit_test_wire_worker(cfg, &worker), "worker wiring failed"
	);
	worker.gen = 1;

	struct cp_config_gen gen1;
	struct cp_module dropped;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen1, 1), "gen1 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen1, &dropped, NULL),
		"add dropped module failed"
	);
	SET_OFFSET_OF(&dropped.entity.vmaps, desc);
	dropped.entity.vmap_id = 1;
	dropped.entity.vmap_extent_count = 2;

	dp_config_prepare_gen(cfg, &gen1);
	void *resolved = NULL;
	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(cfg, desc, &resolved),
		0,
		"old view resolve failed"
	);
	uint8_t *old_view = resolved;
	TEST_ASSERT_NOT_NULL(old_view, "old view NULL");
	TEST_ASSERT_EQUAL(old_view[0], 0x11, "old view extent 0 start");
	TEST_ASSERT_EQUAL(old_view[page], 0x33, "old view extent 1 start");

	// Generation 2 drops the entity and links its descriptor, now pointing
	// at other pages, onto a new entity.
	SET_OFFSET_OF(&extents[0].block, backing + 5 * page);
	SET_OFFSET_OF(&extents[1].block, backing + 6 * page);
	struct cp_config_gen gen2;
	struct cp_module joined;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen2, 2), "gen2 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(
			cfg, &gen2, &joined, commit_test_resolve_joined
		),
		"add joined module failed"
	);
	SET_OFFSET_OF(&joined.entity.vmaps, desc);
	joined.entity.vmap_id = 2;
	joined.entity.vmap_extent_count = 2;

	dp_config_prepare_gen(cfg, &gen2);

	struct dp_vmap_stats stats;
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.active_entities, 1, "expected 1 active");
	TEST_ASSERT_EQUAL(stats.retired_entities, 1, "expected 1 retired");
	TEST_ASSERT_EQUAL(stats.mount_count, 2, "new entity must mount");
	TEST_ASSERT_EQUAL(stats.munmap_calls, 0, "reap has not run yet");

	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(cfg, desc, &resolved),
		0,
		"new view resolve failed"
	);
	uint8_t *new_view = resolved;
	TEST_ASSERT_NOT_NULL(new_view, "new view NULL");
	TEST_ASSERT(
		new_view != old_view,
		"new entity must not reuse the retired reservation"
	);
	TEST_ASSERT_EQUAL(new_view[0], 0x55, "new view extent 0 start");
	TEST_ASSERT_EQUAL(new_view[page - 1], 0x66, "new view extent 0 end");
	TEST_ASSERT_EQUAL(new_view[page], 0x77, "new view extent 1 start");
	TEST_ASSERT_EQUAL(
		new_view[2 * page - 1], 0x88, "new view extent 1 end"
	);
	TEST_ASSERT_EQUAL(
		commit_test_joined_rc, 0, "module commit resolve failed"
	);
	TEST_ASSERT(
		commit_test_joined_view == new_view,
		"module commit must resolve the new mount"
	);
	TEST_ASSERT_EQUAL(old_view[0], 0x11, "retired view keeps old pages");
	TEST_ASSERT_EQUAL(old_view[page], 0x33, "retired view keeps old pages");

	// Once the worker runs generation 2, the reap releases only the
	// retired reservation.
	__atomic_store_n(&worker.gen, 2, __ATOMIC_RELEASE);
	dp_vmap_reap(cfg);
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.active_entities, 1, "new entity stays active");
	TEST_ASSERT_EQUAL(stats.retired_entities, 0, "retired entry reaped");
	TEST_ASSERT_EQUAL(stats.munmap_calls, 1, "expected 1 unmap");
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, old_view, 2 * page),
		0,
		"retired reservation must be unmapped"
	);
	TEST_ASSERT_EQUAL(
		commit_test_has_fd_vma(fd, new_view, 2 * page),
		1,
		"new reservation must stay mapped after reap"
	);
	TEST_ASSERT_EQUAL(
		dp_vmap_resolve(cfg, desc, &resolved),
		0,
		"post-reap resolve failed"
	);
	TEST_ASSERT(
		resolved == new_view,
		"descriptor must stay bound to the new entity after reap"
	);
	TEST_ASSERT_EQUAL(new_view[0], 0x55, "post-reap extent 0 start");
	TEST_ASSERT_EQUAL(new_view[page - 1], 0x66, "post-reap extent 0 end");
	TEST_ASSERT_EQUAL(new_view[page], 0x77, "post-reap extent 1 start");
	TEST_ASSERT_EQUAL(
		new_view[2 * page - 1], 0x88, "post-reap extent 1 end"
	);

	dp_vmap_detach_storage(cfg);
	munmap(backing, backing_size);
	close(fd);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

// Verifies that an actual extent mapping error refuses the generation.
//
// Closing the backing descriptor after attachment makes the extent mapping
// fail with EBADF after reservation. The refusal names the module, leaves
// no mount behind and records no commit.
static int
test_vmap_mmap_failure_refuses_with_errno(void) {
	struct dataplane_test_fixture fixture;
	TEST_ASSERT_SUCCESS(
		dataplane_test_fixture_init(&fixture, "commit_test", 1),
		"fixture init failed"
	);
	struct dp_config *cfg = &fixture.dp_config;
	long raw_page = sysconf(_SC_PAGESIZE);
	TEST_ASSERT(raw_page > 0, "invalid host page size");
	const size_t page = (size_t)raw_page;
	const size_t backing_size = 6 * page;
	int fd = memfd_create("commit_test_vmap_ebadf", MFD_CLOEXEC);
	TEST_ASSERT(fd >= 0, "memfd_create failed");
	TEST_ASSERT_SUCCESS(ftruncate(fd, (off_t)backing_size), "ftruncate");
	uint8_t *backing = mmap(
		NULL, backing_size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0
	);
	TEST_ASSERT(backing != MAP_FAILED, "mmap backing failed");
	TEST_ASSERT_SUCCESS(
		dp_vmap_attach_storage(cfg, fd, backing, 0, backing_size),
		"dp_vmap_attach_storage failed"
	);

	struct shm_vmap_extent *extents =
		(struct shm_vmap_extent *)(backing + page);
	SET_OFFSET_OF(&extents[0].block, backing + 4 * page);
	extents[0].bytes = page;
	SET_OFFSET_OF(&extents[1].block, backing + 2 * page);
	extents[1].bytes = page;

	struct shm_vmap_desc *desc =
		(struct shm_vmap_desc *)(backing + 3 * page);
	memset(desc, 0, sizeof(*desc));
	SET_OFFSET_OF(&desc->extents, extents);
	desc->extent_count = 2;
	desc->total_bytes = 2 * page;
	desc->elem_len = 2 * page;

	struct cp_config_gen gen1;
	struct cp_module cp_module;
	TEST_ASSERT_SUCCESS(
		commit_test_gen_init(cfg, &gen1, 1), "gen1 init failed"
	);
	TEST_ASSERT_SUCCESS(
		commit_test_add_module(cfg, &gen1, &cp_module, NULL),
		"add module failed"
	);
	SET_OFFSET_OF(&cp_module.entity.vmaps, desc);
	cp_module.entity.vmap_id = 1;
	cp_module.entity.vmap_extent_count = 2;

	// Close the backing descriptor so extent mapping fails with EBADF.
	close(fd);
	TEST_ASSERT_EQUAL(
		dp_config_prepare_gen(cfg, &gen1),
		-EBADF,
		"the mapping error must refuse the generation with its errno"
	);
	TEST_ASSERT_EQUAL(
		gen1.verdict.kind,
		CP_CONFIG_GEN_VERDICT_MODULE,
		"the refusal must name the module"
	);
	TEST_ASSERT(
		strcmp(gen1.verdict.type, "test") == 0 &&
			strcmp(gen1.verdict.name, "m0") == 0,
		"the refusal must name the module type and name"
	);
	TEST_ASSERT_EQUAL(
		cfg->committed_gen_seq, 0, "a refusal must record no commit"
	);
	struct dp_vmap_stats stats;
	TEST_ASSERT_SUCCESS(dp_vmap_stats(cfg, &stats), "stats failed");
	TEST_ASSERT_EQUAL(stats.active_entities, 0, "no mount may stay");
	TEST_ASSERT_EQUAL(stats.mount_count, 0, "no mount may be counted");

	dp_vmap_detach_storage(cfg);
	munmap(backing, backing_size);
	dataplane_test_fixture_fini(&fixture);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("info");

	LOG(INFO, "=== Starting Commit Test Suite ===");

	struct {
		const char *name;
		int (*fn)(void);
	} tests[] = {
		{"commit_runs_once_per_gen", test_commit_runs_once_per_gen},
		{"commit_runs_for_new_items_only",
		 test_commit_runs_for_new_items_only},
		{"null_handlers_skipped", test_null_handlers_skipped},
		{"out_of_range_indices_skip", test_out_of_range_indices_skip},
		{"null_gen_commits_nothing", test_null_gen_commits_nothing},
		{"external_round_delivery_runs_handlers",
		 test_external_round_delivery_runs_handlers},
		{"wait_completes_on_real_worker",
		 test_wait_completes_on_real_worker},
		{"vmap_reap_waits_for_slowest_worker",
		 test_vmap_reap_waits_for_slowest_worker},
		{"vmap_descriptor_joins_new_entity",
		 test_vmap_descriptor_joins_new_entity},
		{"vmap_mmap_failure_refuses_with_errno",
		 test_vmap_mmap_failure_refuses_with_errno},
	};

	size_t total = sizeof(tests) / sizeof(tests[0]);
	size_t failed = 0;

	for (size_t idx = 0; idx < total; ++idx) {
		LOG(INFO,
		    "[%zu/%zu] running %s...",
		    idx + 1,
		    total,
		    tests[idx].name);
		if (tests[idx].fn() != TEST_SUCCESS) {
			LOG(ERROR, "%s FAILED", tests[idx].name);
			++failed;
		} else {
			LOG(INFO, "%s passed", tests[idx].name);
		}
	}

	if (failed == 0) {
		LOG(INFO, "=== All %zu commit tests passed! ===", total);
	} else {
		LOG(ERROR, "=== %zu/%zu commit tests failed ===", failed, total
		);
	}

	return failed == 0 ? TEST_SUCCESS : TEST_FAILED;
}
