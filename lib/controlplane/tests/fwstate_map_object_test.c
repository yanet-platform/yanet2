/*
 * Memory tests for the fwstate map objects: layers and stashes are charged
 * to the object's own memory context and given back with the object.
 *
 * A map is created once, its stash before its first layer; a refused
 * create leaves no stash, and a create failing part way gives back what it
 * took, so a smaller create succeeds afterwards.
 */

#include "api/agent.h"

#include "common/memory.h"
#include "common/memory_block.h"
#include "common/test_assert.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_object.h"

#include "objects/fwstate/api/fwstate_map_v4_object.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <errno.h>
#include <stdio.h>
#include <string.h>

#define FWSTATE_MAP_TEST_MEMORY_LIMIT (32u * 1024u * 1024u)

// A fresh IPv4 map object of the agent, not created.
static struct fwstate_map_v4_object *
new_map(struct agent *agent, const char *name) {
	yanet_error *err = NULL;
	struct cp_object *object =
		fwstate_map_v4_object_config_new(agent, name, &err);
	if (object == NULL) {
		yanet_error_free(err);
		return NULL;
	}
	return container_of(object, struct fwstate_map_v4_object, cp_object);
}

// Free a map object no generation holds.
static int
free_map(struct fwstate_map_v4_object *map) {
	yanet_error *err = NULL;
	int rc = fwstate_map_v4_object_config_free(&map->cp_object, &err);
	yanet_error_free(err);
	return rc;
}

// Growing and reclaiming a map's chain charges the object's memory
// context, both ways, and leaves the agent's untouched.
static int
test_layer_bytes_charged_to_object_context(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"fwstate-map-layers",
		FWSTATE_MAP_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct fwstate_map_v4_object *map = new_map(agent, "mem_v4");
	TEST_ASSERT_NOT_NULL(map, "map object allocation failed");
	struct fwstate_map_create_config create = {
		.index_size = 1024, .extra_bucket_count = 64, .worker_count = 2
	};
	TEST_ASSERT_SUCCESS(
		fwstate_map_v4_object_create(map, &create), "map create failed"
	);
	struct memory_context agent_before = agent->memory_context;
	struct memory_context *object_context =
		&map->cp_object.entity.memory_context;
	size_t allocated = object_context->balloc_size;
	size_t freed = object_context->bfree_size;

	TEST_ASSERT_SUCCESS(
		fwstate_map_v4_object_insert_layer(map, 1024, 64, 2),
		"layer insert failed"
	);
	TEST_ASSERT(
		object_context->balloc_size > allocated,
		"the layer must be charged to the object"
	);
	TEST_ASSERT(
		agent->memory_context.balloc_size == agent_before.balloc_size,
		"the layer must not be charged to the agent"
	);

	// A far-future time parks the empty tail layer; its release must
	// charge the context it was allocated from.
	TEST_ASSERT_SUCCESS(
		fwstate_map_v4_object_unlink_stale_layers(map, 1ull << 62),
		"unlink failed"
	);
	fwstate_map_v4_object_free_stale_layers(map);
	TEST_ASSERT(
		object_context->bfree_size > freed,
		"the release must be charged to the object"
	);
	TEST_ASSERT(
		agent->memory_context.bfree_size == agent_before.bfree_size,
		"the release must not be charged to the agent"
	);

	TEST_ASSERT_SUCCESS(free_map(map), "map free failed");
	agent_detach(agent);
	return TEST_SUCCESS;
}

// A zero stash size selects 64 records, sizes and worker counts outside
// the bounds and a second create are refused, and freeing the map returns
// every object, layer and stash byte.
static int
test_stash_created_once_and_freed_with_object(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm, 0, "fwstate-map-stash", FWSTATE_MAP_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	size_t baseline = block_allocator_free_size(&agent->block_allocator);
	struct fwstate_map_v4_object *map = new_map(agent, "stash_v4");
	TEST_ASSERT_NOT_NULL(map, "map object allocation failed");

	struct fwstate_map_create_config refused[] = {
		{.index_size = 1024,
		 .extra_bucket_count = 64,
		 .worker_count = 2,
		 .stash_size = FWSTATE_STASH_MAX_SIZE + 1},
		{.index_size = 1024,
		 .extra_bucket_count = 64,
		 .worker_count = 2,
		 .stash_size = FWSTATE_STASH_MIN_SIZE - 1},
		{.index_size = 1024, .extra_bucket_count = 64, .worker_count = 0
		},
	};
	for (size_t idx = 0; idx < sizeof(refused) / sizeof(refused[0]);
	     ++idx) {
		TEST_ASSERT(
			fwstate_map_v4_object_create(map, &refused[idx]) ==
					-1 &&
				errno == EINVAL,
			"an out-of-bounds create must fail with EINVAL"
		);
		TEST_ASSERT_EQUAL(
			map->stash.size,
			0,
			"a refused create must leave no stash"
		);
	}

	struct fwstate_map_create_config create = {
		.index_size = 1024, .extra_bucket_count = 64, .worker_count = 2
	};
	TEST_ASSERT_SUCCESS(
		fwstate_map_v4_object_create(map, &create), "map create failed"
	);
	TEST_ASSERT_EQUAL(
		map->stash.size,
		64 * sizeof(struct fwstate_sync_record),
		"a zero stash size must select 64 records"
	);
	create.stash_size = 1024;
	TEST_ASSERT(
		fwstate_map_v4_object_create(map, &create) == -1 &&
			errno == EEXIST,
		"a second create must fail with EEXIST"
	);
	TEST_ASSERT_EQUAL(
		map->stash.size,
		FWSTATE_STASH_DEFAULT_SIZE,
		"a refused second create must keep the stash"
	);

	TEST_ASSERT_SUCCESS(free_map(map), "map free failed");
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&agent->block_allocator),
		(long)baseline,
		"freeing the map must return every byte"
	);
	agent_detach(agent);
	return TEST_SUCCESS;
}

// A stash whose buffers exhaust the agent part way gives back every
// buffer it took and leaves no stash, and a smaller create succeeds.
static int
test_failed_stash_create_unwinds(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"fwstate-map-stash-fail",
		FWSTATE_MAP_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct fwstate_map_v4_object *map = new_map(agent, "stash_fail_v4");
	TEST_ASSERT_NOT_NULL(map, "map object allocation failed");
	size_t before = block_allocator_free_size(&agent->block_allocator);

	// 65535 workers with a default buffer each need far more than the
	// agent holds.
	struct fwstate_map_create_config create = {
		.index_size = 1024,
		.extra_bucket_count = 64,
		.worker_count = 65535
	};
	TEST_ASSERT(
		fwstate_map_v4_object_create(map, &create) == -1 &&
			errno == ENOMEM,
		"an exhausted stash create must fail with ENOMEM"
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&agent->block_allocator),
		(long)before,
		"a failed stash create must give back every buffer"
	);
	TEST_ASSERT_EQUAL(
		map->stash.size, 0, "a failed create must leave no stash"
	);

	create.worker_count = 2;
	TEST_ASSERT_SUCCESS(
		fwstate_map_v4_object_create(map, &create),
		"a smaller create must succeed"
	);
	TEST_ASSERT_SUCCESS(free_map(map), "map free failed");
	agent_detach(agent);
	return TEST_SUCCESS;
}

// A first layer the agent cannot hold gives back the stash already
// taken, and a smaller create succeeds.
static int
test_failed_layer_create_frees_stash(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"fwstate-map-layer-fail",
		FWSTATE_MAP_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct fwstate_map_v4_object *map = new_map(agent, "layer_fail_v4");
	TEST_ASSERT_NOT_NULL(map, "map object allocation failed");
	size_t before = block_allocator_free_size(&agent->block_allocator);

	struct fwstate_map_create_config create = {
		.index_size = 1u << 30,
		.extra_bucket_count = 64,
		.worker_count = 2
	};
	TEST_ASSERT(
		fwstate_map_v4_object_create(map, &create) == -1,
		"a layer beyond the agent's memory must fail"
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&agent->block_allocator),
		(long)before,
		"a failed layer create must give back the stash"
	);
	TEST_ASSERT_EQUAL(
		map->stash.size, 0, "a failed create must leave no stash"
	);

	create.index_size = 1024;
	TEST_ASSERT_SUCCESS(
		fwstate_map_v4_object_create(map, &create),
		"a smaller create must succeed"
	);
	TEST_ASSERT_SUCCESS(free_map(map), "map free failed");
	agent_detach(agent);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	const char *port_names[] = {"01:00.0"};
	const char *devs_to_load[] = {"plain"};
	const char *objs_to_load[] = {FWSTATE_MAP_V4_OBJECT_TYPE};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 28,
		.dp_memory = 1u << 20,
		.worker_count = 2,
		.devices = port_names,
		.device_count = 1,
		.devices_to_load = devs_to_load,
		.devices_to_load_count = 1,
		.objects_to_load = objs_to_load,
		.objects_to_load_count = 1,
	};

	struct dataplane_ut *ut = dataplane_ut_new(&cfg);
	if (ut == NULL) {
		fprintf(stderr, "dataplane_ut_new failed\n");
		return 1;
	}
	struct yanet_shm *shm = dataplane_ut_shm(ut);
	if (shm == NULL) {
		fprintf(stderr, "dataplane_ut_shm returned NULL\n");
		dataplane_ut_free(ut);
		return 1;
	}

	int (*tests[])(struct yanet_shm *) = {
		test_layer_bytes_charged_to_object_context,
		test_stash_created_once_and_freed_with_object,
		test_failed_stash_create_unwinds,
		test_failed_layer_create_frees_stash,
	};
	int res = TEST_SUCCESS;
	for (size_t idx = 0;
	     res == TEST_SUCCESS && idx < sizeof(tests) / sizeof(tests[0]);
	     ++idx) {
		res = tests[idx](shm);
	}

	dataplane_ut_free(ut);
	return (res == TEST_SUCCESS) ? 0 : 1;
}
