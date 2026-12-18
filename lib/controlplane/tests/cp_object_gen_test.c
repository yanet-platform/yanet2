/*
 * End-to-end test of published objects. Updating and replacing them
 * drives the same gen-swap path as modules, devices and pipelines; a
 * delete takes the object out of the published generation itself while
 * no reader pins it. The refcount-based reclamation releases exactly
 * the objects each generation retires. Updates naming a module or an
 * object twice are refused here too.
 */

#include "api/agent.h"

#include "common/memory.h"
#include "common/memory_block.h"
#include "common/strutils.h"
#include "common/test_assert.h"

#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_object.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/controlplane/tests/bare_device.h"
#include "lib/controlplane/tests/bare_module.h"
#include "lib/dataplane/object/object.h"

#include "lib/counters/counters.h"

#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/errors/errors.h"

#include "lib/logging/log.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CP_OBJECT_GEN_TEST_MEMORY_LIMIT (4u * 1024u * 1024u)
// A link-object unit test allocates only a base cp_module and a small objects
// array, so a small arena is plenty and avoids cumulative cp-pool pressure
// from the other tests' no-op agent_detach cycles.
#define CP_MODULE_LINK_TEST_MEMORY_LIMIT (256u * 1024u)
// The module-object-link integration test builds a full
// device-pipeline-function-chain-module ectx tree plus a decap module
// and an object.
#define MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT (2u * 1024u * 1024u)
// The overlong-name test publishes the same device-pipeline-function-chain-
// module ectx tree as the module-object-link test above.
#define OVERLONG_NAME_TEST_MEMORY_LIMIT (2u * 1024u * 1024u)

// Update installs objects into the live generation; lookup, lookup_index,
// and get_object all agree on identity and index, and a missing name
// resolves to NULL / failure. Objects are then deleted and the arena is
// returned to its pre-test size by tearing each object down explicitly.
static int
test_cp_object_gen_update_and_lookup(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-gen-lookup",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	struct cp_object *obj1 = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj1, "object allocation (obj1) failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj1, agent, "test", "lookup-1", &err),
		"cp_object_init(obj1) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_object *obj2 = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj2, "object allocation (obj2) failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj2, agent, "test", "lookup-2", &err),
		"cp_object_init(obj2) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_object *objects[] = {obj1, obj2};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 2, objects, &err),
		"agent_update_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		2,
		"loaded_entity_count must be 2 after update installs both "
		"objects"
	);

	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct cp_config_gen *gen = cp_config_current_gen(cp_config);

	TEST_ASSERT(
		cp_config_gen_lookup_object(gen, "test", "lookup-1") == obj1,
		"lookup_object(lookup-1) must return obj1"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_object(gen, "test", "lookup-2") == obj2,
		"lookup_object(lookup-2) must return obj2"
	);

	uint64_t idx1;
	uint64_t idx2;
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "lookup-1", &idx1
		),
		"lookup_object_index(lookup-1) failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "lookup-2", &idx2
		),
		"lookup_object_index(lookup-2) failed"
	);
	TEST_ASSERT(idx1 != idx2, "indices for distinct objects collide");

	TEST_ASSERT(
		cp_config_gen_get_object(gen, idx1) == obj1,
		"get_object(idx1) must agree with lookup"
	);
	TEST_ASSERT(
		cp_config_gen_get_object(gen, idx2) == obj2,
		"get_object(idx2) must agree with lookup"
	);

	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(gen, "test", "no-such-object"),
		"lookup of missing object must return NULL"
	);
	uint64_t unused_index;
	TEST_ASSERT(
		cp_config_gen_lookup_object_index(
			gen, "test", "no-such-object", &unused_index
		) != 0,
		"lookup_index of missing object must fail"
	);

	// Deleting each object takes it out of the live generation, which
	// drops its last generation reference, so each delete mirrors the
	// drop into the agent's loaded count.
	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "lookup-1", &err),
		"delete_object(lookup-1) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "lookup-2", &err),
		"delete_object(lookup-2) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		0,
		"loaded_entity_count must balance to 0 after both objects "
		"are deleted"
	);

	// The objects' storage remains in the agent's arena until torn down
	// explicitly; the registry free callback only tracks the refcount.
	cp_object_fini(obj1);
	memory_bfree(&agent->memory_context, obj1, sizeof(*obj1));
	cp_object_fini(obj2);
	memory_bfree(&agent->memory_context, obj2, sizeof(*obj2));

	size_t after = block_allocator_free_size(&agent->block_allocator);
	TEST_ASSERT_EQUAL(
		(long)after,
		(long)baseline,
		"arena did not return to baseline: baseline=%zu after=%zu",
		baseline,
		after
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Replace is slot-preserving (the new object inherits the old index) and
// the replacement's counter registry inherits the prior object's counter
// definitions via counter_registry_link. Delete removes the object from
// the live generation. Each of them mirrors its generation-reference
// changes into the agent's loaded count, so the count returns to zero
// once every object is deleted; the arena is then returned to its
// pre-test size by tearing each object down explicitly.
static int
test_cp_object_gen_replace_delete(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-gen-replace",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	// obj1 carries a named counter so the replace step can verify the
	// counter definition is linked forward to its replacement.
	struct cp_object *obj1 = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj1, "object allocation (obj1) failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj1, agent, "test", "replace-me", &err),
		"cp_object_init(obj1) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		counter_registry_register(
			&obj1->counter_registry, "bytes", 2, &err
		) != COUNTER_INVALID,
		"failed to register counter on obj1"
	);

	struct cp_object *obj2 = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj2, "object allocation (obj2) failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj2, agent, "test", "delete-me", &err),
		"cp_object_init(obj2) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_object *objects[] = {obj1, obj2};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 2, objects, &err),
		"agent_update_objects(initial) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		2,
		"loaded_entity_count must be 2 after the initial update"
	);

	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct cp_config_gen *gen = cp_config_current_gen(cp_config);

	uint64_t idx1;
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "replace-me", &idx1
		),
		"lookup_object_index(replace-me) failed before replace"
	);

	// Replace obj1 with a fresh object of the same name: the slot index
	// is preserved and the replacement inherits obj1's counter. obj1 is
	// still referenced by the prior generation until that generation is
	// freed by the install; the replace and the retire each mirror their
	// reference change into loaded_entity_count and the two cancel.
	struct cp_object *new_obj1 = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(new_obj1, "object allocation (new_obj1) failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(new_obj1, agent, "test", "replace-me", &err),
		"cp_object_init(new_obj1) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_object *replace_batch[] = {new_obj1};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 1, replace_batch, &err),
		"agent_update_objects(replace) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		2,
		"loaded_entity_count must stay 2 after replace: new_obj1 "
		"gains a reference while obj1 loses its last one"
	);

	gen = cp_config_current_gen(cp_config);
	uint64_t new_idx1;
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "replace-me", &new_idx1
		),
		"lookup_object_index(replace-me) failed after replace"
	);
	TEST_ASSERT_EQUAL(
		(long)new_idx1,
		(long)idx1,
		"replace must preserve the slot index"
	);
	TEST_ASSERT(
		cp_config_gen_get_object(gen, new_idx1) == new_obj1,
		"get_object after replace must return the new object"
	);
	TEST_ASSERT_EQUAL(
		(long)new_obj1->counter_registry.count,
		1L,
		"replacement must inherit the linked counter"
	);

	// Delete the second object: it leaves the live generation, which held
	// its last reference.
	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "delete-me", &err),
		"delete_object(delete-me) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		1,
		"loaded_entity_count must be 1 after delete-me retires"
	);

	gen = cp_config_current_gen(cp_config);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(gen, "test", "delete-me"),
		"deleted object must not be findable in the live generation"
	);

	// Delete new_obj1 so every object's last reference has dropped.
	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "replace-me", &err),
		"delete_object(replace-me) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		0,
		"loaded_entity_count must balance to 0 after every object is "
		"retired"
	);

	// Each object's storage remains in the agent's arena until torn
	// down explicitly.
	cp_object_fini(obj1);
	memory_bfree(&agent->memory_context, obj1, sizeof(*obj1));
	cp_object_fini(obj2);
	memory_bfree(&agent->memory_context, obj2, sizeof(*obj2));
	cp_object_fini(new_obj1);
	memory_bfree(&agent->memory_context, new_obj1, sizeof(*new_obj1));

	size_t after = block_allocator_free_size(&agent->block_allocator);
	TEST_ASSERT_EQUAL(
		(long)after,
		(long)baseline,
		"arena did not return to baseline: baseline=%zu after=%zu",
		baseline,
		after
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// After install, the object's per-worker execution context owns a spawned
// counter storage carrying the object's registered counters, and that storage
// is reachable through the config generation's tag-indexed counter storage
// registry under the object_type and object_name tags.
//
// Only the objects a module configuration links get a context, so a module
// links this one; it runs in no chain, the link alone counts. Deleting the
// module leaves the object published without a context.
static int
test_cp_object_gen_ectx_counter_storage(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-gen-ectx",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	struct cp_object *obj = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj, "object allocation failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj, agent, "test", "with-counters", &err),
		"cp_object_init failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		counter_registry_register(
			&obj->counter_registry, "bytes", 2, &err
		) != COUNTER_INVALID,
		"failed to register counter on object"
	);
	TEST_ASSERT(
		counter_registry_register(
			&obj->link_counter_registry, "lookups", 1, &err
		) != COUNTER_INVALID,
		"failed to register counter on object link counter registry"
	);

	struct cp_object *objects[] = {obj};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 1, objects, &err),
		"agent_update_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_module *holder =
		bare_module_new(agent, "decap", "holder", &err);
	TEST_ASSERT_NOT_NULL(
		holder,
		"building the module linking the object failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	uint64_t link_idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			holder, "test", "with-counters", &link_idx, &err
		),
		"cp_module_link_object failed"
	);
	struct cp_module *modules[] = {holder};
	TEST_ASSERT_SUCCESS(
		agent_update_modules(agent, 1, modules, &err),
		"agent_update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct cp_config_gen *gen = cp_config_current_gen(cp_config);

	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "with-counters", &idx
		),
		"lookup_object_index(with-counters) failed"
	);

	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");

	struct object_ectx *object_ectx = config_gen_ectx_get_object(ectx, idx);
	TEST_ASSERT_NOT_NULL(
		object_ectx,
		"object execution context must exist for the linked object"
	);

	struct counter_storage *storage =
		ADDR_OF(&object_ectx->counter_storage);
	TEST_ASSERT_NOT_NULL(
		storage,
		"object execution context must own a spawned counter storage"
	);

	struct counter_registry *storage_registry = ADDR_OF(&storage->registry);
	TEST_ASSERT_EQUAL(
		(long)storage_registry->count,
		1L,
		"spawned storage must carry the object's registered counter"
	);

	// The dedicated link counter registry is independent of the object's
	// own registry: it carries the relation counter registered above, and
	// the object's spawned storage does not include it.
	TEST_ASSERT_EQUAL(
		(long)obj->link_counter_registry.count,
		1L,
		"link counter registry must hold its registered counter"
	);
	TEST_ASSERT(
		storage_registry != &obj->link_counter_registry,
		"object storage must spawn from the object's own registry, not "
		"the link registry"
	);

	// The same storage is reachable through the tag-indexed registry, so
	// the object's counters are queryable by object_type and object_name.
	struct counter_tag tags[] = {
		{.key = "object_type", .value = "test"},
		{.key = "object_name", .value = "with-counters"}
	};
	struct cp_counter_storage **found =
		cp_config_counter_storage_registry_find(
			ADDR_OF(&ectx->counter_storage_registry), tags, 2, NULL
		);
	TEST_ASSERT_NOT_NULL(found, "tag find must not fail");
	TEST_ASSERT(
		found[0] != NULL && found[1] == NULL,
		"tag find must match exactly the one object storage"
	);
	TEST_ASSERT(
		ADDR_OF(&found[0]->storage) == storage,
		"tag find must return the object execution context's storage"
	);
	free(found);

	TEST_ASSERT_SUCCESS(
		agent_delete_module(agent, "decap", "holder", &err),
		"delete_module(holder) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		bare_module_free(holder, &err),
		"freeing the deleted module failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// The object stays published, with no context now that no module
	// links it.
	gen = cp_config_current_gen(cp_config);
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "with-counters", &idx
		),
		"lookup_object_index(with-counters) failed once unlinked"
	);
	TEST_ASSERT_NULL(
		config_gen_ectx_get_object(
			cp_config_gen_worker_ectx(gen, 0), idx
		),
		"an object no module links must have no execution context"
	);

	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "with-counters", &err),
		"delete_object(with-counters) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	cp_object_fini(obj);
	memory_bfree(&agent->memory_context, obj, sizeof(*obj));

	size_t after = block_allocator_free_size(&agent->block_allocator);
	TEST_ASSERT_EQUAL(
		(long)after,
		(long)baseline,
		"arena did not return to baseline: baseline=%zu after=%zu",
		baseline,
		after
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that an object no module configuration links is published
// without an execution context.
//
// The worker's object table has an empty slot for it and the tag-indexed
// registry finds no storage of it, while the object resolves as published,
// and a delete takes it without a refusal.
static int
test_cp_object_unlinked_gets_no_ectx(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-unlinked-ectx",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	struct cp_object *obj = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj, "object allocation failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj, agent, "test", "unlinked", &err),
		"cp_object_init failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		counter_registry_register(
			&obj->counter_registry, "bytes", 2, &err
		) != COUNTER_INVALID,
		"failed to register counter on object"
	);

	struct cp_object *objects[] = {obj};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 1, objects, &err),
		"agent_update_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct cp_config_gen *gen = cp_config_current_gen(cp_config);

	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "unlinked", &idx
		),
		"lookup_object_index(unlinked) failed: the object is published"
	);

	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");
	TEST_ASSERT_NULL(
		config_gen_ectx_get_object(ectx, idx),
		"an object no module links must have no execution context"
	);

	struct counter_tag tags[] = {
		{.key = "object_type", .value = "test"},
		{.key = "object_name", .value = "unlinked"}
	};
	struct cp_counter_storage **found =
		cp_config_counter_storage_registry_find(
			ADDR_OF(&ectx->counter_storage_registry), tags, 2, NULL
		);
	TEST_ASSERT_NOT_NULL(found, "tag find must not fail");
	TEST_ASSERT(
		found[0] == NULL,
		"an object no module links must register no storage"
	);
	free(found);

	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "unlinked", &err),
		"delete_object(unlinked) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	cp_object_fini(obj);
	memory_bfree(&agent->memory_context, obj, sizeof(*obj));

	size_t after = block_allocator_free_size(&agent->block_allocator);
	TEST_ASSERT_EQUAL(
		(long)after,
		(long)baseline,
		"arena did not return to baseline: baseline=%zu after=%zu",
		baseline,
		after
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// cp_module_link_object keys links by the object's (type, name): a repeat link
// returns the existing index, a same-name different-type object is a distinct
// link, and cp_module_fini reclaims the array. Uses a base cp_module whose
// memory context is initialized directly, avoiding module-type loading.
static int
test_cp_module_link_object(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-module-link-object",
		CP_MODULE_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	struct cp_module *module = (struct cp_module *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_module)
	);
	TEST_ASSERT_NOT_NULL(module, "module allocation failed");
	memset(module, 0, sizeof(struct cp_module));
	memory_context_init_from(
		&module->entity.memory_context,
		&agent->memory_context,
		"test-module"
	);

	uint64_t idx1;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(module, "test", "obj-a", &idx1, &err),
		"link_object(test:obj-a) failed"
	);
	TEST_ASSERT_EQUAL((long)idx1, 0L, "first link must be at index 0");

	uint64_t idx1_again;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			module, "test", "obj-a", &idx1_again, &err
		),
		"link_object(test:obj-a) repeat failed"
	);
	TEST_ASSERT_EQUAL(
		(long)idx1_again,
		0L,
		"repeat link must return the existing index"
	);

	uint64_t idx2;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(module, "other", "obj-a", &idx2, &err),
		"link_object(other:obj-a) failed"
	);
	TEST_ASSERT_EQUAL(
		(long)idx2,
		1L,
		"same name, different type must append at index 1"
	);

	uint64_t idx3;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(module, "test", "obj-b", &idx3, &err),
		"link_object(test:obj-b) failed"
	);
	TEST_ASSERT_EQUAL(
		(long)idx3, 2L, "third distinct link must append at index 2"
	);
	TEST_ASSERT_EQUAL(
		(long)module->object_count, 3L, "object_count must be 3"
	);

	struct cp_module_object *objects = ADDR_OF(&module->objects);
	TEST_ASSERT(
		!strncmp(objects[0].type, "test", CP_OBJECT_TYPE_LEN) &&
			!strncmp(objects[0].name, "obj-a", CP_OBJECT_NAME_LEN),
		"link 0 must keep the (test, obj-a) identity"
	);
	TEST_ASSERT(
		!strncmp(objects[1].type, "other", CP_OBJECT_TYPE_LEN) &&
			!strncmp(objects[1].name, "obj-a", CP_OBJECT_NAME_LEN),
		"link 1 must keep the (other, obj-a) identity"
	);
	TEST_ASSERT(
		!strncmp(objects[2].type, "test", CP_OBJECT_TYPE_LEN) &&
			!strncmp(objects[2].name, "obj-b", CP_OBJECT_NAME_LEN),
		"link 2 must keep the (test, obj-b) identity"
	);

	// cp_module_fini frees the objects array (and the base allocations),
	// verifying the new cleanup path; the struct itself is then returned to
	// the agent arena.
	cp_module_fini(module);
	memory_bfree(&agent->memory_context, module, sizeof(*module));

	size_t after = block_allocator_free_size(&agent->block_allocator);
	TEST_ASSERT_EQUAL(
		(long)after,
		(long)baseline,
		"arena did not return to baseline: baseline=%zu after=%zu",
		baseline,
		after
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Fills the whole buffer but its last byte with a name, NUL-terminated;
// a buffer longer than the field the name is stored in gives a name the
// field cuts, one of the field's size the longest name it holds.
static void
fill_overlong_name(char *buf, size_t size, char fill) {
	memset(buf, fill, size - 1);
	buf[size - 1] = '\0';
}

// Fills the buffer, as long as the device name field, with the name of the
// topology port of this suite whose device name fills that field.
static void
fill_full_port_name(char *buf) {
	fill_overlong_name(buf, CP_DEVICE_NAME_LEN, 'u');
}

// Fills the buffer, longer than the device name field, with the configured
// name of the topology port of this suite whose name that field cuts.
static void
fill_overlong_port_name(char *buf, size_t size) {
	fill_overlong_name(buf, size, 'q');
}

// Returns a zeroed base module whose memory context is a child of the
// agent's, bypassing module-type loading.
static struct cp_module *
base_module_new(struct agent *agent) {
	struct cp_module *module = (struct cp_module *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_module)
	);
	if (module == NULL) {
		return NULL;
	}
	memset(module, 0, sizeof(struct cp_module));
	memory_context_init_from(
		&module->entity.memory_context,
		&agent->memory_context,
		"test-module"
	);
	return module;
}

// Verifies that linking an overlong device name twice finds the link stored
// with the cut name: the repeat returns its index and appends nothing.
static int
test_cp_module_link_device_overlong_name(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-module-link-device-overlong",
		CP_MODULE_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct cp_module *module = base_module_new(agent);
	TEST_ASSERT_NOT_NULL(module, "module allocation failed");

	char name[CP_DEVICE_NAME_LEN * 2];
	fill_overlong_name(name, sizeof(name), 'd');

	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_device(module, name, &idx, &err),
		"link_device(overlong) failed"
	);
	uint64_t idx_again;
	TEST_ASSERT_SUCCESS(
		cp_module_link_device(module, name, &idx_again, &err),
		"link_device(overlong) repeat failed"
	);
	TEST_ASSERT_EQUAL(
		(long)idx_again,
		(long)idx,
		"repeat link must return the existing index"
	);
	TEST_ASSERT_EQUAL(
		(long)module->device_count, 1L, "device_count must be 1"
	);

	cp_module_fini(module);
	memory_bfree(&agent->memory_context, module, sizeof(*module));

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that linking an object with an overlong type and name twice finds
// the link stored with both cut: the repeat returns its index and appends
// nothing.
static int
test_cp_module_link_object_overlong_name(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-module-link-object-overlong",
		CP_MODULE_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct cp_module *module = base_module_new(agent);
	TEST_ASSERT_NOT_NULL(module, "module allocation failed");

	char type[CP_OBJECT_TYPE_LEN * 2];
	char name[CP_OBJECT_NAME_LEN * 2];
	fill_overlong_name(type, sizeof(type), 't');
	fill_overlong_name(name, sizeof(name), 'n');

	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(module, type, name, &idx, &err),
		"link_object(overlong) failed"
	);
	uint64_t idx_again;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(module, type, name, &idx_again, &err),
		"link_object(overlong) repeat failed"
	);
	TEST_ASSERT_EQUAL(
		(long)idx_again,
		(long)idx,
		"repeat link must return the existing index"
	);
	TEST_ASSERT_EQUAL(
		(long)module->object_count, 1L, "object_count must be 1"
	);

	cp_module_fini(module);
	memory_bfree(&agent->memory_context, module, sizeof(*module));

	agent_detach(agent);
	return TEST_SUCCESS;
}

static int
install_device_with_pipeline(
	struct agent *agent,
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *device_name,
	const char *pipeline_name,
	yanet_error **err
) {
	struct bare_device_pipeline input = {
		.name = pipeline_name,
		.weight = 1,
	};
	struct bare_device_config config = {
		.type = "plain",
		.name = device_name,
		.input_pipelines = &input,
		.input_count = 1,
	};
	struct cp_device *dev = bare_device_new(agent, &config, err);
	if (dev == NULL) {
		return -1;
	}
	struct cp_device *devs[] = {dev};
	int rc = cp_config_update_devices(dp_config, cp_config, 1, devs, err);
	// On success the live generation references the device and the free
	// attempt is answered with EAGAIN for a later retry; on failure the
	// device was never registered, is dangling at zero references, and
	// the free destroys it on the spot.
	yanet_error *free_err = NULL;
	int free_rc = bare_device_free(dev, &free_err);
	yanet_error_free(free_err);
	if (rc == 0) {
		if (!(free_rc == -1 && errno == EAGAIN)) {
			return -1;
		}
	} else if (free_rc != 0) {
		return -1;
	}
	return rc;
}

// A decap module linked to an installed object produces a per-worker link
// execution context whose spawned counter storage carries the object's link
// counters and is reachable through the tag-indexed registry under tags
// inherited from both the module's path and the linked object.
static int
test_module_object_link_ectx(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"mod-obj-link-ectx",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	// Install the object first so its per-worker ectx exists before the
	// module ectx build resolves the link.
	struct cp_object *obj = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj, "object allocation failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj, agent, "test", "linked", &err),
		"cp_object_init failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		counter_registry_register(
			&obj->link_counter_registry, "lookups", 1, &err
		) != COUNTER_INVALID,
		"failed to register link counter"
	);

	struct cp_object *objects[] = {obj};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 1, objects, &err),
		"agent_update_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// Create the decap module and link the object to it before install.
	struct cp_module *module =
		bare_module_new(agent, "decap", "decap0", &err);
	TEST_ASSERT_NOT_NULL(module, "building the decap module failed");
	uint64_t link_idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			module, "test", "linked", &link_idx, &err
		),
		"cp_module_link_object failed"
	);
	TEST_ASSERT_EQUAL(
		(long)link_idx, 0L, "first object link must be at index 0"
	);
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// Install the function, pipeline, then the device. The device install
	// triggers the full ectx build where the module's object link is
	// resolved and the link counter storage is spawned and registered.
	const char *const chain_types[] = {"decap"};
	const char *const chain_names[] = {"decap0"};
	struct cp_chain_config *chain_cfg =
		cp_chain_config_create("chain0", 1, chain_types, chain_names);
	TEST_ASSERT_NOT_NULL(chain_cfg, "chain_config_create failed");
	struct cp_function_config *func_cfg =
		cp_function_config_create("func0", 1);
	TEST_ASSERT_NOT_NULL(func_cfg, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(func_cfg, 0, chain_cfg, 1),
		"set_chain failed"
	);
	struct cp_function_config *func_cfgs[] = {func_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(
			dp_config, cp_config, 1, func_cfgs, &err
		),
		"update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(func_cfg);

	struct cp_pipeline_config *pipe_cfg =
		cp_pipeline_config_create("pipe0", 1);
	TEST_ASSERT_NOT_NULL(pipe_cfg, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipe_cfg, 0, "func0"),
		"set_function failed"
	);
	struct cp_pipeline_config *pipe_cfgs[] = {pipe_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_pipelines(
			dp_config, cp_config, 1, pipe_cfgs, &err
		),
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(pipe_cfg);

	TEST_ASSERT_SUCCESS(
		install_device_with_pipeline(
			agent, dp_config, cp_config, "dev0", "pipe0", &err
		),
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// The link counter storage is registered under tags combining the
	// module's path and the linked object's identity.
	struct cp_config_gen *gen = cp_config_current_gen(cp_config);
	struct config_gen_ectx *ectx = cp_config_gen_worker_ectx(gen, 0);
	TEST_ASSERT_NOT_NULL(ectx, "worker 0 execution context must exist");

	struct counter_tag tags[] = {
		{.key = "module_type", .value = "decap"},
		{.key = "module_name", .value = "decap0"},
		{.key = "object_type", .value = "test"},
		{.key = "object_name", .value = "linked"}
	};
	struct cp_counter_storage **found =
		cp_config_counter_storage_registry_find(
			ADDR_OF(&ectx->counter_storage_registry), tags, 4, NULL
		);
	TEST_ASSERT_NOT_NULL(found, "tag find must not fail");
	TEST_ASSERT(
		found[0] != NULL && found[1] == NULL,
		"tag find must match exactly the one link storage"
	);

	// The spawned storage carries the link counter registered on the
	// object's link counter registry.
	struct counter_storage *link_storage = ADDR_OF(&found[0]->storage);
	struct counter_registry *storage_registry =
		ADDR_OF(&link_storage->registry);
	TEST_ASSERT_EQUAL(
		(long)storage_registry->count,
		1L,
		"link storage must carry the object's link counter"
	);
	free(found);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Publishes a test object of the name, counting the link counter of the
// name when one is given, or returns NULL.
static struct cp_object *
publish_linkable_object(
	struct agent *agent, const char *name, const char *link_counter
) {
	yanet_error *err = NULL;
	struct cp_object *object = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	if (object == NULL ||
	    cp_object_init(object, agent, "test", name, &err)) {
		yanet_error_free(err);
		return NULL;
	}
	if (link_counter != NULL &&
	    counter_registry_register(
		    &object->link_counter_registry, link_counter, 1, &err
	    ) == COUNTER_INVALID) {
		yanet_error_free(err);
		return NULL;
	}
	struct cp_object *objects[] = {object};
	if (agent_update_objects(agent, 1, objects, &err)) {
		yanet_error_free(err);
		return NULL;
	}
	return object;
}

// Installs a decap module of the name linking the test objects of the names,
// on a chain, function, pipeline and device of the same name, so the workers
// build its link contexts.
static int
install_linking_module(
	struct agent *agent,
	const char *name,
	uint64_t object_count,
	const char *const object_names[]
) {
	yanet_error *err = NULL;
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	struct cp_module *module = bare_module_new(agent, "decap", name, &err);
	TEST_ASSERT_NOT_NULL(module, "building the decap module failed");
	for (uint64_t idx = 0; idx < object_count; ++idx) {
		uint64_t link_idx;
		TEST_ASSERT_SUCCESS(
			cp_module_link_object(
				module,
				"test",
				object_names[idx],
				&link_idx,
				&err
			),
			"cp_module_link_object failed"
		);
	}
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const chain_types[] = {"decap"};
	const char *const chain_names[] = {name};
	struct cp_chain_config *chain_cfg =
		cp_chain_config_create(name, 1, chain_types, chain_names);
	TEST_ASSERT_NOT_NULL(chain_cfg, "chain_config_create failed");
	struct cp_function_config *func_cfg =
		cp_function_config_create(name, 1);
	TEST_ASSERT_NOT_NULL(func_cfg, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(func_cfg, 0, chain_cfg, 1),
		"set_chain failed"
	);
	struct cp_function_config *func_cfgs[] = {func_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(
			dp_config, cp_config, 1, func_cfgs, &err
		),
		"update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(func_cfg);

	struct cp_pipeline_config *pipe_cfg =
		cp_pipeline_config_create(name, 1);
	TEST_ASSERT_NOT_NULL(pipe_cfg, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipe_cfg, 0, name),
		"set_function failed"
	);
	struct cp_pipeline_config *pipe_cfgs[] = {pipe_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_pipelines(
			dp_config, cp_config, 1, pipe_cfgs, &err
		),
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(pipe_cfg);

	TEST_ASSERT_SUCCESS(
		install_device_with_pipeline(
			agent, dp_config, cp_config, name, name, &err
		),
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	return TEST_SUCCESS;
}

// Returns how many storages worker 0's counter storage registry holds under
// the object name, or -1 when the find fails.
static long
registered_object_storages(struct agent *agent, const char *object_name) {
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct config_gen_ectx *ectx =
		cp_config_gen_worker_ectx(cp_config_current_gen(cp_config), 0);
	if (ectx == NULL) {
		return -1;
	}
	struct counter_tag tags[1] = {{.key = "object_name"}};
	strtcpy(tags[0].value, object_name, sizeof(tags[0].value));
	struct cp_counter_storage **found =
		cp_config_counter_storage_registry_find(
			ADDR_OF(&ectx->counter_storage_registry), tags, 1, NULL
		);
	if (found == NULL) {
		return -1;
	}
	long count = 0;
	while (found[count] != NULL) {
		++count;
	}
	free(found);
	return count;
}

// A module linking objects registers an object's storage only when the
// object's own counter registry holds counters, and a link's only when the
// object's link counter registry does. An object of no counters keeps its
// spawned storage.
static int
test_module_object_link_registers_counted_storages(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"counted-link-ectx",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	TEST_ASSERT_NOT_NULL(
		publish_linkable_object(agent, "counterless", NULL),
		"publishing the object without counters failed"
	);
	TEST_ASSERT_NOT_NULL(
		publish_linkable_object(agent, "link-counted", "lookups"),
		"publishing the object with link counters failed"
	);
	const char *const names[] = {"counterless", "link-counted"};
	TEST_ASSERT_SUCCESS(
		install_linking_module(agent, "counted", 2, names),
		"installing the linking module failed"
	);

	TEST_ASSERT_EQUAL(
		registered_object_storages(agent, "counterless"),
		0L,
		"no storage of the object without counters may be registered"
	);
	TEST_ASSERT_EQUAL(
		registered_object_storages(agent, "link-counted"),
		1L,
		"only the link storage of the object with link counters may be "
		"registered"
	);
	struct cp_config_gen *gen =
		cp_config_current_gen(ADDR_OF(&agent->cp_config));
	uint64_t idx;
	TEST_ASSERT_SUCCESS(
		cp_config_gen_lookup_object_index(
			gen, "test", "counterless", &idx
		),
		"lookup_object_index(counterless) failed"
	);
	struct object_ectx *object_ectx = config_gen_ectx_get_object(
		cp_config_gen_worker_ectx(gen, 0), idx
	);
	TEST_ASSERT_NOT_NULL(
		object_ectx, "the object without counters must have a context"
	);
	TEST_ASSERT_NOT_NULL(
		ADDR_OF(&object_ectx->counter_storage),
		"the object without counters must keep its spawned storage"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// A link whose counters all left leaves the counter storage registry.
static int
test_module_object_link_counters_left_unregisters(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"left-link-ectx",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	TEST_ASSERT_NOT_NULL(
		publish_linkable_object(agent, "counters-left", "lookups"),
		"publishing the object with link counters failed"
	);
	const char *const names[] = {"counters-left"};
	TEST_ASSERT_SUCCESS(
		install_linking_module(agent, "left", 1, names),
		"installing the linking module failed"
	);
	TEST_ASSERT_EQUAL(
		registered_object_storages(agent, "counters-left"),
		1L,
		"the link with counters must be registered"
	);

	// A replacement carries a name it does not register for one
	// generation, so the second one leaves the link counters empty.
	struct cp_object *replacement = NULL;
	for (int round = 0; round < 2; ++round) {
		replacement =
			publish_linkable_object(agent, "counters-left", NULL);
		TEST_ASSERT_NOT_NULL(
			replacement, "publishing the replacement failed"
		);
	}
	TEST_ASSERT_EQUAL(
		(long)replacement->link_counter_registry.count,
		0L,
		"the link counters must have left"
	);

	TEST_ASSERT_EQUAL(
		registered_object_storages(agent, "counters-left"),
		0L,
		"the link whose counters left must leave the registry"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// A module linking an object that is not installed must fail its own
// update: the declared links are validated against the new generation's
// object registry before anything is published, so no live generation
// can carry a module whose link cannot resolve.
//
// Uses a distinct module name so the inherited generation's state is not
// disturbed.
static int
test_module_object_link_missing_fails(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"mod-obj-link-missing",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	// Create the decap module linking to an object that was never
	// installed.
	struct cp_module *module =
		bare_module_new(agent, "decap", "decap-missing", &err);
	TEST_ASSERT_NOT_NULL(module, "building the decap module failed");
	uint64_t link_idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			module, "test", "nonexistent", &link_idx, &err
		),
		"cp_module_link_object failed"
	);
	struct cp_module *modules[] = {module};
	int rc = cp_config_update_modules(
		dp_config, cp_config, 1, modules, &err
	);
	TEST_ASSERT(
		rc != 0,
		"module update must fail when a linked object is missing"
	);
	TEST_ASSERT_STR_CONTAINS(
		yanet_error_message(err),
		"linked object 'test:nonexistent' not found for module "
		"'decap:decap-missing'",
		"the failure must name the missing object and the linking "
		"module"
	);
	yanet_error_free(err);
	err = NULL;

	// The rejected update leaves the prior generation live and the
	// module uninstalled.
	struct cp_config_gen *config_gen = cp_config_current_gen(cp_config);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_module(
			config_gen, "decap", "decap-missing"
		),
		"a module from a rejected update must not be published"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that deleting an object with an overlong name that a published
// module links is refused as busy and leaves the object published, as for a
// name that fits.
static int
test_delete_overlong_linked_object_refused(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"del-overlong-linked-object",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	char name[CP_OBJECT_NAME_LEN * 2];
	fill_overlong_name(name, sizeof(name), 'o');

	struct cp_object *obj = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj, "object allocation failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj, agent, "test", name, &err),
		"cp_object_init failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_object *objects[] = {obj};
	TEST_ASSERT_SUCCESS(
		agent_update_objects(agent, 1, objects, &err),
		"agent_update_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_module *module =
		bare_module_new(agent, "decap", "decap-overlong", &err);
	TEST_ASSERT_NOT_NULL(module, "building the decap module failed");
	uint64_t link_idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(module, "test", name, &link_idx, &err),
		"cp_module_link_object failed"
	);
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	TEST_ASSERT(
		agent_delete_object(agent, "test", name, &err) != 0,
		"deleting a linked object must fail"
	);
	TEST_ASSERT_EQUAL(
		(long)yanet_error_kind(err),
		(long)YANET_ERROR_BUSY,
		"the refusal must be reported as busy"
	);
	TEST_ASSERT_STR_CONTAINS(
		yanet_error_message(err),
		"is linked by module 'decap:decap-overlong'",
		"the refusal must name the linking module"
	);
	yanet_error_free(err);
	err = NULL;

	TEST_ASSERT_NOT_NULL(
		cp_config_gen_lookup_object(
			cp_config_current_gen(cp_config), "test", name
		),
		"a refused delete must leave the object published"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that a module, function, pipeline and device published under a
// name longer than its field keeps are each found by that name and deleted
// by it, as they are under a name that fits.
static int
run_overlong_names_found_and_deleted_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm, 0, "overlong-names", OVERLONG_NAME_TEST_MEMORY_LIMIT, &err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	size_t baseline = block_allocator_free_size(&agent->block_allocator);
	uint64_t loaded_before = agent->loaded_entity_count;

	char module_name[CP_MODULE_NAME_LEN * 2];
	char function_name[CP_FUNCTION_NAME_LEN * 2];
	char pipeline_name[CP_PIPELINE_NAME_LEN * 2];
	char device_name[CP_DEVICE_NAME_LEN * 2];
	fill_overlong_name(module_name, sizeof(module_name), 'm');
	fill_overlong_name(function_name, sizeof(function_name), 'f');
	fill_overlong_name(pipeline_name, sizeof(pipeline_name), 'p');
	fill_overlong_name(device_name, sizeof(device_name), 'd');

	// Publish the tree bottom up; every level names the one below it by
	// its overlong name.
	struct cp_module *module =
		bare_module_new(agent, "decap", module_name, &err);
	TEST_ASSERT_NOT_NULL(
		module,
		"building the decap module failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const chain_types[] = {"decap"};
	const char *const chain_names[] = {module_name};
	struct cp_chain_config *chain_cfg = cp_chain_config_create(
		"overlong-chain", 1, chain_types, chain_names
	);
	TEST_ASSERT_NOT_NULL(chain_cfg, "chain_config_create failed");
	struct cp_function_config *func_cfg =
		cp_function_config_create(function_name, 1);
	TEST_ASSERT_NOT_NULL(func_cfg, "function_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_function_config_set_chain(func_cfg, 0, chain_cfg, 1),
		"set_chain failed"
	);
	struct cp_function_config *func_cfgs[] = {func_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_functions(
			dp_config, cp_config, 1, func_cfgs, &err
		),
		"update_functions failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_function_config_free(func_cfg);

	struct cp_pipeline_config *pipe_cfg =
		cp_pipeline_config_create(pipeline_name, 1);
	TEST_ASSERT_NOT_NULL(pipe_cfg, "pipeline_config_create failed");
	TEST_ASSERT_SUCCESS(
		cp_pipeline_config_set_function(pipe_cfg, 0, function_name),
		"set_function failed"
	);
	struct cp_pipeline_config *pipe_cfgs[] = {pipe_cfg};
	TEST_ASSERT_SUCCESS(
		cp_config_update_pipelines(
			dp_config, cp_config, 1, pipe_cfgs, &err
		),
		"update_pipelines failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_pipeline_config_free(pipe_cfg);

	TEST_ASSERT_SUCCESS(
		install_device_with_pipeline(
			agent,
			dp_config,
			cp_config,
			device_name,
			pipeline_name,
			&err
		),
		"update_devices failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config_gen *gen = cp_config_current_gen(cp_config);
	TEST_ASSERT(
		cp_config_gen_lookup_module(gen, "decap", module_name) ==
			module,
		"the module must be found by its overlong name"
	);
	TEST_ASSERT_NOT_NULL(
		cp_config_gen_lookup_function(gen, function_name),
		"the function must be found by its overlong name"
	);
	TEST_ASSERT_NOT_NULL(
		cp_config_gen_lookup_pipeline(gen, pipeline_name),
		"the pipeline must be found by its overlong name"
	);
	struct cp_device *device = cp_device_registry_lookup(
		&gen->device_registry, "plain", device_name
	);
	TEST_ASSERT_NOT_NULL(
		device, "the device must be found by its overlong name"
	);

	// Take the tree down the same way, each by the name it was published
	// under and a dependent before what it depends on.
	TEST_ASSERT_SUCCESS(
		agent_delete_device(agent, device_name, &err),
		"delete_device failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		bare_device_free(device, &err),
		"freeing the deleted device failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_pipeline(agent, pipeline_name, &err),
		"delete_pipeline failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_function(agent, function_name, &err),
		"delete_function failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		agent_delete_module(agent, "decap", module_name, &err),
		"delete_module failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		bare_module_free(module, &err),
		"freeing the deleted module failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	gen = cp_config_current_gen(cp_config);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_module(gen, "decap", module_name),
		"a deleted module must not be found"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_function(gen, function_name),
		"a deleted function must not be found"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_pipeline(gen, pipeline_name),
		"a deleted pipeline must not be found"
	);
	TEST_ASSERT_NULL(
		cp_device_registry_lookup(
			&gen->device_registry, "plain", device_name
		),
		"a deleted device must not be found"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		loaded_before,
		"the deleted module and device must leave the agent's loaded "
		"count"
	);

	size_t after = block_allocator_free_size(&agent->block_allocator);
	TEST_ASSERT_EQUAL(
		(long)after,
		(long)baseline,
		"arena did not return to baseline: baseline=%zu after=%zu",
		baseline,
		after
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that predefined topology devices stay refused to delete under a
// longer name that resolves to them: one by its name that fills the device
// name field and by that name with one byte more, the other by its
// configured name that the field cuts. Both stay published.
static int
run_delete_predefined_device_under_longer_name_refused_test(
	struct yanet_shm *shm
) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"del-predefined-longer-name",
		CP_MODULE_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	char full_name[CP_DEVICE_NAME_LEN];
	fill_full_port_name(full_name);

	char longer_name[CP_DEVICE_NAME_LEN + 1];
	fill_full_port_name(longer_name);
	size_t full_len = strlen(longer_name);
	longer_name[full_len] = 'x';
	longer_name[full_len + 1] = '\0';

	char configured_name[CP_DEVICE_NAME_LEN * 2];
	fill_overlong_port_name(configured_name, sizeof(configured_name));

	// The name that fills the field, the same with one byte more, and the
	// configured name that the field cuts: the first two resolve to one
	// predefined device, the last to the other.
	const char *const names[] = {full_name, longer_name, configured_name};
	for (uint64_t idx = 0; idx < sizeof(names) / sizeof(names[0]); ++idx) {
		TEST_ASSERT(
			agent_delete_device(agent, names[idx], &err) != 0,
			"deleting the predefined device under '%s' must fail",
			names[idx]
		);
		TEST_ASSERT_EQUAL(
			(long)yanet_error_kind(err),
			(long)YANET_ERROR_FAILED_PRECONDITION,
			"the refusal under '%s' must be reported as failed "
			"precondition",
			names[idx]
		);
		TEST_ASSERT_STR_CONTAINS(
			yanet_error_message(err),
			"is a predefined topology device",
			"the refusal under '%s' must name the device as "
			"predefined",
			names[idx]
		);
		yanet_error_free(err);
		err = NULL;
	}

	char stored_name[CP_DEVICE_NAME_LEN];
	strtcpy(stored_name, configured_name, sizeof(stored_name));
	struct cp_config_gen *gen = cp_config_current_gen(cp_config);
	TEST_ASSERT_NOT_NULL(
		cp_device_registry_lookup(
			&gen->device_registry, "plain", full_name
		),
		"the device of the full name must stay published"
	);
	TEST_ASSERT_NOT_NULL(
		cp_device_registry_lookup(
			&gen->device_registry, "plain", stored_name
		),
		"the device of the configured name must stay published"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Constructor of the "test" object type, which the harness resolves from
// this executable: it declares no hook and no prepared buffer.
struct object *
new_object_test(void) {
	struct object *object =
		(struct object *)calloc(1, sizeof(struct object));
	if (object != NULL) {
		strtcpy(object->name, "test", sizeof(object->name));
	}
	return object;
}

// Build an unpublished object of type "test" in the agent's memory, or
// return NULL.
static struct cp_object *
new_test_object(struct agent *agent, const char *name) {
	yanet_error *err = NULL;
	struct cp_object *object = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	if (object == NULL) {
		return NULL;
	}
	if (cp_object_init(object, agent, "test", name, &err)) {
		yanet_error_free(err);
		memory_bfree(&agent->memory_context, object, sizeof(*object));
		return NULL;
	}
	return object;
}

// Finalise an unpublished object and return its block to the agent.
static void
free_test_object(struct agent *agent, struct cp_object *object) {
	cp_object_fini(object);
	memory_bfree(&agent->memory_context, object, sizeof(*object));
}

// Publishes a fresh object of the test type under the name given, NULL on
// failure.
static struct cp_object *
publish_test_object(struct agent *agent, const char *name) {
	yanet_error *err = NULL;
	struct cp_object *object = new_test_object(agent, name);
	if (object == NULL) {
		return NULL;
	}
	struct cp_object *objects[] = {object};
	if (agent_update_objects(agent, 1, objects, &err)) {
		yanet_error_free(err);
		free_test_object(agent, object);
		return NULL;
	}
	return object;
}

// Verifies that deleting several unlinked objects at once, with no
// reader pinning the published generation, takes them out of that
// generation as it is: no generation is installed, the workers'
// contexts stay, the objects leave its registry and the one not named
// stays, the owner's loaded count drops by each, nothing is taken from
// the control-plane zone, and the deleted objects are their owner's to
// destroy.
static int
run_delete_objects_in_place_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-delete-in-place",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	struct cp_object *first = publish_test_object(agent, "in-place-first");
	struct cp_object *second =
		publish_test_object(agent, "in-place-second");
	struct cp_object *kept = publish_test_object(agent, "in-place-kept");
	TEST_ASSERT(
		first != NULL && second != NULL && kept != NULL,
		"publishing the objects failed"
	);
	struct cp_config_gen *published = cp_config_current_gen(cp_config);
	struct config_gen_ectx **ectxs = ADDR_OF(&published->config_gen_ectxs);
	size_t zone_free =
		block_allocator_free_size(&cp_config->block_allocator);

	const char *const names[] = {"in-place-first", "in-place-second"};
	TEST_ASSERT_SUCCESS(
		cp_config_delete_objects(
			dp_config, cp_config, "test", 2, names, &err
		),
		"delete_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	TEST_ASSERT(
		cp_config_current_gen(cp_config) == published,
		"the delete must build no generation"
	);
	TEST_ASSERT(
		ADDR_OF(&published->config_gen_ectxs) == ectxs,
		"the workers' contexts must stay"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(
			published, "test", "in-place-first"
		),
		"the first deleted object must be gone"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(
			published, "test", "in-place-second"
		),
		"the second deleted object must be gone"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_object(
			published, "test", "in-place-kept"
		) == kept,
		"the object not named must stay"
	);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		1,
		"loaded_entity_count must drop by each deleted object"
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&cp_config->block_allocator),
		(long)zone_free,
		"the delete must take nothing from the control-plane zone"
	);

	// A deleted object is its owner's to destroy; one still published
	// refuses. Each successful gate holds the agent for the typed destroy.
	TEST_ASSERT_SUCCESS(
		cp_object_try_destroy(first, &err),
		"a deleted object must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_SUCCESS(
		cp_object_try_destroy(second, &err),
		"a deleted object must be destroyable: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT(
		cp_object_try_destroy(kept, &err) != 0,
		"an object still published must refuse its destroy"
	);
	yanet_error_free(err);
	err = NULL;
	cp_object_fini(first);
	memory_bfree(&agent->memory_context, first, sizeof(*first));
	agent_destroy_released(agent);
	cp_object_fini(second);
	memory_bfree(&agent->memory_context, second, sizeof(*second));
	agent_destroy_released(agent);

	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "in-place-kept", &err),
		"delete_object(in-place-kept) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	cp_object_fini(kept);
	memory_bfree(&agent->memory_context, kept, sizeof(*kept));
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		0,
		"loaded_entity_count must balance to 0"
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&agent->block_allocator),
		(long)baseline,
		"the agent's arena must return to its baseline"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that deleting several unlinked objects at once while a reader
// pins the published generation installs one generation, which holds
// none of them and keeps the others.
//
// The pinned generation stays whole for its reader, so the owner's
// loaded count drops by each deleted object once that reader releases
// it.
static int
run_delete_objects_pinned_generation_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-delete-batch",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	size_t baseline = block_allocator_free_size(&agent->block_allocator);

	struct cp_object *first = publish_test_object(agent, "batch-first");
	struct cp_object *second = publish_test_object(agent, "batch-second");
	struct cp_object *kept = publish_test_object(agent, "batch-kept");
	TEST_ASSERT(
		first != NULL && second != NULL && kept != NULL,
		"publishing the objects failed"
	);
	struct cp_config_gen *pinned = cp_config_gen_acquire(cp_config);
	TEST_ASSERT_EQUAL(
		(long)pinned->gen,
		(long)cp_config_current_gen(cp_config)->gen,
		"the pin must name the published generation"
	);

	const char *const names[] = {"batch-first", "batch-second"};
	TEST_ASSERT_SUCCESS(
		cp_config_delete_objects(
			dp_config, cp_config, "test", 2, names, &err
		),
		"delete_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config_gen *current = cp_config_current_gen(cp_config);
	TEST_ASSERT_EQUAL(
		(long)current->gen,
		(long)(pinned->gen + 1),
		"the delete must install one generation"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(current, "test", "batch-first"),
		"the first deleted object must be gone"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(current, "test", "batch-second"),
		"the second deleted object must be gone"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_object(current, "test", "batch-kept") ==
			kept,
		"the object not named must stay"
	);
	// Both generations reference the kept object, and the pinned one
	// the two deleted.
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		4,
		"the pinned generation still references the deleted objects"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_object(pinned, "test", "batch-first") ==
			first,
		"the pinned generation must keep the first object"
	);
	TEST_ASSERT(
		cp_config_gen_lookup_object(pinned, "test", "batch-second") ==
			second,
		"the pinned generation must keep the second object"
	);

	cp_config_gen_release(cp_config, pinned);
	TEST_ASSERT_EQUAL(
		agent->loaded_entity_count,
		1,
		"the release must drop the deleted objects' references"
	);

	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "batch-kept", &err),
		"delete_object(batch-kept) failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	struct cp_object *objects[] = {first, second, kept};
	for (size_t idx = 0; idx < 3; ++idx) {
		cp_object_fini(objects[idx]);
		memory_bfree(
			&agent->memory_context,
			objects[idx],
			sizeof(*objects[idx])
		);
	}
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&agent->block_allocator),
		(long)baseline,
		"the agent's arena must return to its baseline"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that deleting in place the last published object of a
// superseded agent reclaims that agent in the same delete.
static int
run_delete_in_place_reclaims_superseded_agent_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *superseded = agent_attach(
		shm,
		0,
		"cp-object-delete-superseded",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(
		superseded,
		"agent_attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_NOT_NULL(
		publish_test_object(superseded, "superseded-last"),
		"publishing the object failed"
	);

	// An attach of the same name supersedes the first agent, which its
	// published object keeps alive.
	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-delete-superseded",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(
		agent,
		"the superseding attach failed: %s",
		err ? yanet_error_message(err) : "?"
	);
	TEST_ASSERT_NOT_NULL(
		ADDR_OF(&agent->prev),
		"the superseded agent must stay while its object is published"
	);

	TEST_ASSERT_SUCCESS(
		agent_delete_object(agent, "test", "superseded-last", &err),
		"delete_object(superseded-last) failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	// The reclaimed agent's memory must not be read afterwards, so the
	// surviving agent's chain tells the outcome.
	TEST_ASSERT_NULL(
		ADDR_OF(&agent->prev),
		"the delete must reclaim the superseded agent"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that a delete naming one object the published generation does
// not hold, one a published module links, wherever it stands and however
// long its name, or one twice, deletes none of the objects and installs no
// generation, and that one naming no object installs none either.
static int
run_delete_objects_refused_whole_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-delete-batch-refused",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	TEST_ASSERT_NOT_NULL(
		publish_test_object(agent, "refused-kept"),
		"publishing the kept object failed"
	);
	TEST_ASSERT_NOT_NULL(
		publish_test_object(agent, "refused-linked"),
		"publishing the linked object failed"
	);
	// A linked name filling its field, and one the field cuts to it.
	char long_linked[CP_OBJECT_NAME_LEN];
	char overlong_linked[CP_OBJECT_NAME_LEN + 8];
	memset(long_linked, 'l', CP_OBJECT_NAME_LEN - 1);
	long_linked[CP_OBJECT_NAME_LEN - 1] = '\0';
	snprintf(
		overlong_linked, sizeof(overlong_linked), "%sextra", long_linked
	);
	TEST_ASSERT_NOT_NULL(
		publish_test_object(agent, long_linked),
		"publishing the long linked object failed"
	);
	struct cp_module *module =
		bare_module_new(agent, "decap", "decap-delete-batch", &err);
	TEST_ASSERT_NOT_NULL(module, "building the decap module failed");
	uint64_t link_idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			module, "test", "refused-linked", &link_idx, &err
		),
		"cp_module_link_object failed"
	);
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			module, "test", long_linked, &link_idx, &err
		),
		"cp_module_link_object(long) failed"
	);
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const absent[] = {"refused-kept", "refused-absent"};
	const char *const linked[] = {"refused-kept", "refused-linked"};
	const char *const linked_first[] = {"refused-linked", "refused-kept"};
	const char *const linked_cut[] = {"refused-kept", overlong_linked};
	const char *const repeated[] = {"refused-kept", "refused-kept"};
	// Two names equal in the bytes their field keeps.
	char cut_first[CP_OBJECT_NAME_LEN + 1];
	char cut_second[CP_OBJECT_NAME_LEN + 1];
	memset(cut_first, 'k', CP_OBJECT_NAME_LEN - 1);
	memcpy(cut_second, cut_first, CP_OBJECT_NAME_LEN - 1);
	cut_first[CP_OBJECT_NAME_LEN - 1] = 'a';
	cut_second[CP_OBJECT_NAME_LEN - 1] = 'b';
	cut_first[CP_OBJECT_NAME_LEN] = '\0';
	cut_second[CP_OBJECT_NAME_LEN] = '\0';
	const char *const cut[] = {cut_first, cut_second};
	struct {
		const char *name;
		const char *const *names;
		enum yanet_error_kind kind;
		const char *text;
	} cases[] = {
		{"an object not published",
		 absent,
		 YANET_ERROR_NOT_FOUND,
		 "object 'test:refused-absent' not found"},
		{"an object a module links",
		 linked,
		 YANET_ERROR_BUSY,
		 "is linked by module"},
		{"a linked object named first",
		 linked_first,
		 YANET_ERROR_BUSY,
		 "is linked by module"},
		{"a linked name its field cuts",
		 linked_cut,
		 YANET_ERROR_BUSY,
		 "is linked by module"},
		{"an object named twice",
		 repeated,
		 YANET_ERROR_FAILED_PRECONDITION,
		 "appears more than once in one delete"},
		{"names their field cuts to one",
		 cut,
		 YANET_ERROR_FAILED_PRECONDITION,
		 "appears more than once in one delete"},
	};
	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		uint64_t gen = cp_config_current_gen(cp_config)->gen;
		TEST_ASSERT(
			cp_config_delete_objects(
				dp_config,
				cp_config,
				"test",
				2,
				cases[idx].names,
				&err
			) != 0,
			"%s: the delete must be refused",
			cases[idx].name
		);
		TEST_ASSERT_EQUAL(
			(long)yanet_error_kind(err),
			(long)cases[idx].kind,
			"%s: the refusal's kind",
			cases[idx].name
		);
		TEST_ASSERT_NOT_NULL(
			strstr(yanet_error_message(err), cases[idx].text),
			"%s: the refusal's text: %s",
			cases[idx].name,
			yanet_error_message(err)
		);
		yanet_error_free(err);
		err = NULL;
		struct cp_config_gen *current =
			cp_config_current_gen(cp_config);
		TEST_ASSERT_EQUAL(
			(long)current->gen,
			(long)gen,
			"%s: no generation is installed",
			cases[idx].name
		);
		TEST_ASSERT_NOT_NULL(
			cp_config_gen_lookup_object(
				current, "test", "refused-kept"
			),
			"%s: the published object must stay",
			cases[idx].name
		);
	}

	uint64_t gen = cp_config_current_gen(cp_config)->gen;
	TEST_ASSERT_SUCCESS(
		cp_config_delete_objects(
			dp_config, cp_config, "test", 0, NULL, &err
		),
		"a delete of no objects must succeed"
	);
	TEST_ASSERT_EQUAL(
		(long)cp_config_current_gen(cp_config)->gen,
		(long)gen,
		"a delete of no objects installs no generation"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that a delete of several objects succeeds while a published
// module links another object of their type, which stays.
static int
run_delete_objects_beside_link_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-delete-beside-link",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct dp_config *dp_config = agent_dp_config(agent);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	TEST_ASSERT(
		publish_test_object(agent, "beside-a") != NULL &&
			publish_test_object(agent, "beside-b") != NULL &&
			publish_test_object(agent, "beside-linked") != NULL,
		"publishing the objects failed"
	);
	struct cp_module *module =
		bare_module_new(agent, "decap", "decap-beside-link", &err);
	TEST_ASSERT_NOT_NULL(module, "building the decap module failed");
	uint64_t link_idx;
	TEST_ASSERT_SUCCESS(
		cp_module_link_object(
			module, "test", "beside-linked", &link_idx, &err
		),
		"cp_module_link_object failed"
	);
	struct cp_module *modules[] = {module};
	TEST_ASSERT_SUCCESS(
		cp_config_update_modules(
			dp_config, cp_config, 1, modules, &err
		),
		"update_modules failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	const char *const names[] = {"beside-a", "beside-b"};
	TEST_ASSERT_SUCCESS(
		cp_config_delete_objects(
			dp_config, cp_config, "test", 2, names, &err
		),
		"delete_objects failed: %s",
		err ? yanet_error_message(err) : "?"
	);

	struct cp_config_gen *current = cp_config_current_gen(cp_config);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(current, "test", "beside-a"),
		"the first deleted object must be gone"
	);
	TEST_ASSERT_NULL(
		cp_config_gen_lookup_object(current, "test", "beside-b"),
		"the second deleted object must be gone"
	);
	TEST_ASSERT_NOT_NULL(
		cp_config_gen_lookup_object(current, "test", "beside-linked"),
		"the linked object must stay"
	);

	agent_detach(agent);
	return TEST_SUCCESS;
}

// Names an update gives with one of them twice, in a row and apart.
static const char *const repeated_in_a_row[] = {
	"rep-a", "rep-a", "rep-b", "rep-c"
};
static const char *const repeated_apart[] = {
	"rep-a", "rep-b", "rep-c", "rep-a"
};

#define REPEATED_COUNT                                                         \
	(sizeof(repeated_in_a_row) / sizeof(repeated_in_a_row[0]))

static const struct {
	const char *name;
	const char *const *names;
} repeated_cases[] = {
	{"named twice in a row", repeated_in_a_row},
	{"named again after others", repeated_apart},
};

// Verifies that an update naming an object twice, in a row or apart, is
// refused as a failed precondition, installing no generation, publishing
// none of the objects and leaving the owner's loaded count as it was.
static int
run_update_repeated_object_refused_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"update-repeated-object",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	for (size_t test = 0;
	     test < sizeof(repeated_cases) / sizeof(repeated_cases[0]);
	     ++test) {
		const char *name = repeated_cases[test].name;
		struct cp_object *objects[REPEATED_COUNT];
		for (size_t idx = 0; idx < REPEATED_COUNT; ++idx) {
			objects[idx] = new_test_object(
				agent, repeated_cases[test].names[idx]
			);
			TEST_ASSERT_NOT_NULL(
				objects[idx], "%s: building object failed", name
			);
		}
		uint64_t gen = cp_config_current_gen(cp_config)->gen;
		uint64_t loaded = agent->loaded_entity_count;

		TEST_ASSERT(
			agent_update_objects(
				agent, REPEATED_COUNT, objects, &err
			) != 0,
			"%s: the update must be refused",
			name
		);
		TEST_ASSERT_EQUAL(
			(long)yanet_error_kind(err),
			(long)YANET_ERROR_FAILED_PRECONDITION,
			"%s: the refusal's kind",
			name
		);
		TEST_ASSERT_NOT_NULL(
			strstr(yanet_error_message(err),
			       "object 'test:rep-a' appears more than once in "
			       "one update"),
			"%s: the refusal's text: %s",
			name,
			yanet_error_message(err)
		);
		yanet_error_free(err);
		err = NULL;
		struct cp_config_gen *current =
			cp_config_current_gen(cp_config);
		TEST_ASSERT_EQUAL(
			(long)current->gen,
			(long)gen,
			"%s: no generation is installed",
			name
		);
		TEST_ASSERT_NULL(
			cp_config_gen_lookup_object(current, "test", "rep-b"),
			"%s: no object of the update is published",
			name
		);
		TEST_ASSERT_EQUAL(
			(long)agent->loaded_entity_count,
			(long)loaded,
			"%s: the update takes no object",
			name
		);

		for (size_t idx = 0; idx < REPEATED_COUNT; ++idx) {
			free_test_object(agent, objects[idx]);
		}
	}
	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that an update naming a module twice, in a row or apart, is
// refused as a failed precondition, installing no generation, publishing
// none of the modules and leaving the owner's loaded count as it was.
static int
run_update_repeated_module_refused_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;
	struct agent *agent = agent_attach(
		shm,
		0,
		"update-repeated-module",
		MODULE_OBJECT_LINK_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);

	for (size_t test = 0;
	     test < sizeof(repeated_cases) / sizeof(repeated_cases[0]);
	     ++test) {
		const char *name = repeated_cases[test].name;
		struct cp_module *modules[REPEATED_COUNT];
		for (size_t idx = 0; idx < REPEATED_COUNT; ++idx) {
			modules[idx] = bare_module_new(
				agent,
				"decap",
				repeated_cases[test].names[idx],
				&err
			);
			TEST_ASSERT_NOT_NULL(
				modules[idx], "%s: building module failed", name
			);
		}
		uint64_t gen = cp_config_current_gen(cp_config)->gen;
		uint64_t loaded = agent->loaded_entity_count;

		TEST_ASSERT(
			agent_update_modules(
				agent, REPEATED_COUNT, modules, &err
			) != 0,
			"%s: the update must be refused",
			name
		);
		TEST_ASSERT_EQUAL(
			(long)yanet_error_kind(err),
			(long)YANET_ERROR_FAILED_PRECONDITION,
			"%s: the refusal's kind",
			name
		);
		TEST_ASSERT_NOT_NULL(
			strstr(yanet_error_message(err),
			       "module 'decap:rep-a' appears more than once in "
			       "one update"),
			"%s: the refusal's text: %s",
			name,
			yanet_error_message(err)
		);
		yanet_error_free(err);
		err = NULL;
		struct cp_config_gen *current =
			cp_config_current_gen(cp_config);
		TEST_ASSERT_EQUAL(
			(long)current->gen,
			(long)gen,
			"%s: no generation is installed",
			name
		);
		TEST_ASSERT_NULL(
			cp_config_gen_lookup_module(current, "decap", "rep-b"),
			"%s: no module of the update is published",
			name
		);
		TEST_ASSERT_EQUAL(
			(long)agent->loaded_entity_count,
			(long)loaded,
			"%s: the update takes no module",
			name
		);

		for (size_t idx = 0; idx < REPEATED_COUNT; ++idx) {
			TEST_ASSERT_SUCCESS(
				bare_module_free(modules[idx], &err),
				"%s: freeing module failed",
				name
			);
		}
	}
	agent_detach(agent);
	return TEST_SUCCESS;
}

// Verifies that the C publisher returns the dataplane's refusal of a
// generation over the virtual mapping budget as a failed precondition,
// leaving the prior generation and the allocator untouched.
static int
run_vmap_budget_refused_test(struct yanet_shm *shm) {
	yanet_error *err = NULL;

	struct agent *agent = agent_attach(
		shm,
		0,
		"cp-object-vmap-budget",
		CP_OBJECT_GEN_TEST_MEMORY_LIMIT,
		&err
	);
	TEST_ASSERT_NOT_NULL(agent, "agent_attach failed");

	struct dp_config *dp_config = ADDR_OF(&agent->dp_config);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	uint64_t saved_budget = dp_config->vmap_vma_budget;
	dp_config->vmap_vma_budget = 4;

	struct cp_config_gen *gen_before = cp_config_current_gen(cp_config);
	size_t cp_free_before =
		block_allocator_free_size(&cp_config->block_allocator);

	struct cp_object *obj = (struct cp_object *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_object)
	);
	TEST_ASSERT_NOT_NULL(obj, "object allocation failed");
	TEST_ASSERT_SUCCESS(
		cp_object_init(obj, agent, "test", "over-budget", &err),
		"cp_object_init failed"
	);
	obj->entity.vmap_extent_count = 5;

	struct cp_object *objects[] = {obj};
	int rc = agent_update_objects(agent, 1, objects, &err);
	TEST_ASSERT(rc != 0, "over-budget update must be refused");
	TEST_ASSERT_NOT_NULL(err, "refused update must report an error");
	TEST_ASSERT_EQUAL(
		yanet_error_kind(err),
		YANET_ERROR_FAILED_PRECONDITION,
		"expected failed-precondition error kind"
	);
	char *text = yanet_error_format(err);
	TEST_ASSERT(
		text != NULL &&
			strstr(text, "dataplane refused generation") != NULL &&
			strstr(text, strerror(ENOSPC)) != NULL,
		"the error must carry the dataplane's ENOSPC refusal"
	);
	free(text);
	yanet_error_free(err);
	err = NULL;

	TEST_ASSERT(
		cp_config_current_gen(cp_config) == gen_before,
		"refused update must keep the prior generation active"
	);
	TEST_ASSERT_EQUAL(
		(long)block_allocator_free_size(&cp_config->block_allocator),
		(long)cp_free_before,
		"refused update must leak zero control-plane bytes"
	);

	dp_config->vmap_vma_budget = saved_budget;
	cp_object_fini(obj);
	memory_bfree(&agent->memory_context, obj, sizeof(*obj));
	agent_detach(agent);
	return TEST_SUCCESS;
}

int
main(void) {
	log_enable_name("debug");

	// The two long ports give this suite predefined devices with a name
	// that fills its field and with a configured name the field cuts.
	char full_port_name[CP_DEVICE_NAME_LEN];
	char overlong_port_name[CP_DEVICE_NAME_LEN * 2];
	fill_full_port_name(full_port_name);
	fill_overlong_port_name(overlong_port_name, sizeof(overlong_port_name));

	const char *port_names[] = {
		"01:00.0", full_port_name, overlong_port_name
	};
	const char *mods_to_load[] = {"decap"};
	const char *devs_to_load[] = {"plain"};
	const char *objs_to_load[] = {"test"};

	struct dataplane_ut_config cfg = {
		.cp_memory = 1u << 26,
		.dp_memory = 1u << 20,
		.worker_count = 1,
		.devices = port_names,
		.device_count = 3,
		.modules = mods_to_load,
		.module_count = 1,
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

	int res = test_cp_object_gen_update_and_lookup(shm);
	if (res == TEST_SUCCESS) {
		res = test_cp_object_gen_replace_delete(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_cp_object_gen_ectx_counter_storage(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_cp_object_unlinked_gets_no_ectx(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_cp_module_link_object(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_cp_module_link_device_overlong_name(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_cp_module_link_object_overlong_name(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_module_object_link_ectx(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_module_object_link_registers_counted_storages(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_module_object_link_counters_left_unregisters(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_module_object_link_missing_fails(shm);
	}
	if (res == TEST_SUCCESS) {
		res = test_delete_overlong_linked_object_refused(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_overlong_names_found_and_deleted_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_predefined_device_under_longer_name_refused_test(
			shm
		);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_objects_in_place_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_objects_pinned_generation_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_in_place_reclaims_superseded_agent_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_objects_refused_whole_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_delete_objects_beside_link_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_update_repeated_object_refused_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_update_repeated_module_refused_test(shm);
	}
	if (res == TEST_SUCCESS) {
		res = run_vmap_budget_refused_test(shm);
	}

	dataplane_ut_free(ut);

	return (res == TEST_SUCCESS) ? 0 : 1;
}
