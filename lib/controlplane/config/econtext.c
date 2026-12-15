#include "econtext.h"

#include <stdlib.h>
#include <string.h>

// cp_config and cp_config_gen
#include "lib/controlplane/config/zone.h"
#include "lib/errors/errors.h"

static void
module_ectx_free(
	struct cp_config_gen *cp_config_gen, struct module_ectx *module_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct counter_storage *counter_storage =
		ADDR_OF(&module_ectx->counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}

	struct counter_storage **runtime_storages =
		ADDR_OF(&module_ectx->runtime_counter_storages);
	if (runtime_storages != NULL) {
		for (uint64_t idx = 0;
		     idx < module_ectx->runtime_counter_storage_count;
		     ++idx) {
			struct counter_storage *storage =
				ADDR_OF(runtime_storages + idx);
			if (storage != NULL) {
				counter_storage_free(storage);
			}
		}
		memory_bfree(
			memory_context,
			runtime_storages,
			sizeof(struct counter_storage *) *
				module_ectx->runtime_counter_storage_count
		);
	}

	struct counter_storage **abs_runtime_storages =
		ADDR_OF(&module_ectx->abs_runtime_counter_storages);
	if (abs_runtime_storages != NULL) {
		memory_bfree(
			memory_context,
			abs_runtime_storages,
			sizeof(struct counter_storage *) *
				module_ectx->runtime_counter_storage_count
		);
	}

	struct module_device_target *device_targets =
		ADDR_OF(&module_ectx->device_targets);
	if (device_targets != NULL) {
		memory_bfree(
			memory_context,
			device_targets,
			sizeof(struct module_device_target) *
				module_ectx->device_target_count
		);
	}

	struct module_object_link_ectx *object_links =
		ADDR_OF(&module_ectx->object_links);
	if (object_links != NULL) {
		for (uint64_t idx = 0; idx < module_ectx->object_link_count;
		     ++idx) {
			struct counter_storage *link_storage =
				ADDR_OF(&object_links[idx].counter_storage);
			if (link_storage != NULL) {
				counter_storage_free(link_storage);
			}
		}
		memory_bfree(
			memory_context,
			object_links,
			sizeof(struct module_object_link_ectx) *
				module_ectx->object_link_count
		);
	}

	// The buffer is opaque here: only its size, read back from the
	// module's dataplane slot, and its lifetime are known.
	struct cp_module *cp_module = ADDR_OF(&module_ectx->cp_module);
	struct dp_config *dp_config = ADDR_OF(&cp_config->dp_config);
	struct dp_module *dp_module =
		ADDR_OF(&dp_config->dp_modules) + cp_module->dp_module_idx;
	void *module_prepared = ADDR_OF(&module_ectx->module_prepared);
	if (module_prepared != NULL) {
		memory_bfree(
			memory_context,
			module_prepared,
			dp_module->prepared_size
		);
	}

	memory_bfree(memory_context, module_ectx, sizeof(struct module_ectx));
}

static struct module_ectx *
module_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_module *cp_module,
	struct cp_config_gen *old_config_gen,
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct pipeline_ectx *pipeline_ectx,
	struct function_ectx *function_ectx,
	struct chain_ectx *chain_ectx,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct dp_config *dp_config = ADDR_OF(&cp_config->dp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	size_t ectx_size = sizeof(struct module_ectx);
	struct module_ectx *module_ectx =
		(struct module_ectx *)memory_balloc(memory_context, ectx_size);
	if (module_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for module execution context"
		);
		return NULL;
	}

	memset(module_ectx, 0, ectx_size);
	module_ectx->registry_device_id = device_ectx->device_id;
	SET_OFFSET_OF(&module_ectx->cp_module, cp_module);

	SET_OFFSET_OF(&module_ectx->config_gen_ectx, config_gen_ectx);
	module_ectx->packet_recirc_limit = dp_config->packet_recirc_limit;

	struct dp_module *dp_module =
		ADDR_OF(&dp_config->dp_modules) + cp_module->dp_module_idx;
	module_ectx->handler = dp_module->handler;

	// The buffer is opaque to the control plane: the module fills it
	// in the dataplane during the absolutization pass.
	if (dp_module->prepared_size > 0) {
		void *module_prepared =
			memory_balloc(memory_context, dp_module->prepared_size);
		if (module_prepared == NULL) {
			yanet_error_add(
				err,
				"failed to allocate the prepared buffer of "
				"module '%s:%s'",
				cp_module->type,
				cp_module->name
			);
			goto error;
		}
		memset(module_prepared, 0, dp_module->prepared_size);
		SET_OFFSET_OF(&module_ectx->module_prepared, module_prepared);
	}

	struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);
	struct cp_pipeline *cp_pipeline = ADDR_OF(&pipeline_ectx->cp_pipeline);
	struct cp_function *cp_function = ADDR_OF(&function_ectx->cp_function);
	struct cp_chain *cp_chain = ADDR_OF(&chain_ectx->cp_chain);

	struct counter_storage *old_counter_storage = NULL;
	struct config_gen_ectx *old_ectx =
		cp_config_gen_worker_ectx(old_config_gen, worker_idx);
	if (old_ectx != NULL) {
		old_counter_storage =
			cp_config_counter_storage_registry_lookup_module(
				ADDR_OF(&old_ectx->counter_storage_registry),
				cp_device->name,
				cp_pipeline->name,
				cp_function->name,
				cp_chain->name,
				cp_module->type,
				cp_module->name
			);
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&cp_config->counter_storage_memory_context,
		old_counter_storage,
		&cp_module->counter_registry
	);
	if (counter_storage == NULL) {
		yanet_error_add(
			err,
			"failed to spawn counter storage for module '%s:%s'",
			cp_module->type,
			cp_module->name
		);
		goto error;
	}

	struct cp_config_counter_storage_registry *registered =
		ADDR_OF(&config_gen_ectx->counter_storage_registry);
	if (cp_config_counter_storage_registry_insert_module(
		    registered,
		    cp_device->name,
		    cp_pipeline->name,
		    cp_function->name,
		    cp_chain->name,
		    cp_module->type,
		    cp_module->name,
		    counter_storage,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to insert counter storage for module '%s:%s'",
			cp_module->type,
			cp_module->name
		);
		goto error_storage;
	}

	SET_OFFSET_OF(&module_ectx->counter_storage, counter_storage);
	struct cp_counter_storage *items = ADDR_OF(&registered->items);
	SET_OFFSET_OF(
		&items[registered->count - 1].position_context, module_ectx
	);

	if (cp_module->runtime_counter_registry_count > 0) {
		struct counter_storage **runtime_storages =
			(struct counter_storage **)memory_balloc(
				memory_context,
				sizeof(struct counter_storage *) *
					cp_module
						->runtime_counter_registry_count
			);
		if (runtime_storages == NULL) {
			yanet_error_add(
				err,
				"failed to allocate runtime counter storages "
				"for module '%s:%s'",
				cp_module->type,
				cp_module->name
			);
			goto error;
		}
		memset(runtime_storages,
		       0,
		       sizeof(struct counter_storage *) *
			       cp_module->runtime_counter_registry_count);
		module_ectx->runtime_counter_storage_count =
			cp_module->runtime_counter_registry_count;
		SET_OFFSET_OF(
			&module_ectx->runtime_counter_storages, runtime_storages
		);

		struct counter_storage **abs_runtime_storages =
			(struct counter_storage **)memory_balloc(
				memory_context,
				sizeof(struct counter_storage *) *
					cp_module
						->runtime_counter_registry_count
			);
		if (abs_runtime_storages == NULL &&
		    cp_module->runtime_counter_registry_count > 0) {
			yanet_error_add(
				err,
				"failed to allocate memory for the runtime "
				"storage addresses of module '%s:%s'",
				cp_module->type,
				cp_module->name
			);
			goto error;
		}
		SET_OFFSET_OF(
			&module_ectx->abs_runtime_counter_storages,
			abs_runtime_storages
		);

		struct cp_module_counter_registry **runtime_registries =
			ADDR_OF(&cp_module->runtime_counter_registries);
		for (uint64_t idx = 0;
		     idx < cp_module->runtime_counter_registry_count;
		     ++idx) {
			struct cp_module_counter_registry *entry =
				ADDR_OF(runtime_registries + idx);
			struct counter_storage *old_storage = NULL;
			if (old_ectx != NULL) {
				old_storage =
					cp_config_counter_storage_registry_lookup_module_tagged(
						ADDR_OF(&old_ectx->counter_storage_registry
						),
						cp_device->name,
						cp_pipeline->name,
						cp_function->name,
						cp_chain->name,
						cp_module->type,
						cp_module->name,
						entry->tag
					);
			}

			struct counter_storage *storage = counter_storage_spawn(
				&cp_config->counter_storage_memory_context,
				old_storage,
				&entry->registry
			);
			if (storage == NULL) {
				yanet_error_add(
					err,
					"failed to spawn counter storage for "
					"registry '%s' on module '%s:%s'",
					entry->tag,
					cp_module->type,
					cp_module->name
				);
				goto error;
			}

			if (cp_config_counter_storage_registry_insert_module_tagged(
				    ADDR_OF(&config_gen_ectx
						     ->counter_storage_registry
				    ),
				    cp_device->name,
				    cp_pipeline->name,
				    cp_function->name,
				    cp_chain->name,
				    cp_module->type,
				    cp_module->name,
				    entry->tag,
				    storage,
				    err
			    )) {
				counter_storage_free(storage);
				yanet_error_add(
					err,
					"failed to insert counter storage for "
					"registry '%s' on module '%s:%s'",
					entry->tag,
					cp_module->type,
					cp_module->name
				);
				goto error;
			}

			SET_OFFSET_OF(runtime_storages + idx, storage);
		}
	}

	if (cp_module->object_count > 0) {
		struct memory_context *counter_storage_memory_context =
			&cp_config->counter_storage_memory_context;

		struct module_object_link_ectx *object_links =
			(struct module_object_link_ectx *)memory_balloc(
				memory_context,
				sizeof(struct module_object_link_ectx) *
					cp_module->object_count
			);
		if (object_links == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for module object "
				"link execution contexts"
			);
			goto error;
		}
		memset(object_links,
		       0,
		       sizeof(struct module_object_link_ectx) *
			       cp_module->object_count);
		module_ectx->object_link_count = cp_module->object_count;
		SET_OFFSET_OF(&module_ectx->object_links, object_links);

		struct cp_module_object *linked_objects =
			ADDR_OF(&cp_module->objects);
		for (uint64_t link_idx = 0; link_idx < cp_module->object_count;
		     ++link_idx) {
			uint64_t object_idx;
			if (cp_config_gen_lookup_object_index(
				    cp_config_gen,
				    linked_objects[link_idx].type,
				    linked_objects[link_idx].name,
				    &object_idx
			    )) {
				yanet_error_add_kind(
					err,
					YANET_ERROR_FAILED_PRECONDITION,
					"linked object '%s:%s' not found for "
					"module '%s:%s'",
					linked_objects[link_idx].type,
					linked_objects[link_idx].name,
					cp_module->type,
					cp_module->name
				);
				goto error;
			}

			struct cp_object *cp_object = cp_config_gen_get_object(
				cp_config_gen, object_idx
			);
			struct object_ectx *object_ectx =
				config_gen_ectx_get_object(
					config_gen_ectx, object_idx
				);
			if (object_ectx == NULL) {
				yanet_error_add(
					err,
					"object execution context for '%s:%s' "
					"not found for module '%s:%s'",
					linked_objects[link_idx].type,
					linked_objects[link_idx].name,
					cp_module->type,
					cp_module->name
				);
				goto error;
			}

			// Carry the prior generation's link storage so relation
			// counters survive unrelated config rebuilds, mirroring
			// the module's own storage above.
			struct counter_storage *old_link_storage = NULL;
			if (old_ectx != NULL) {
				old_link_storage =
					cp_config_counter_storage_registry_lookup_module_object_link(
						ADDR_OF(&old_ectx->counter_storage_registry
						),
						cp_device->name,
						cp_pipeline->name,
						cp_function->name,
						cp_chain->name,
						cp_module->type,
						cp_module->name,
						cp_object->type,
						cp_object->name
					);
			}

			struct counter_storage *link_storage =
				counter_storage_spawn(
					counter_storage_memory_context,
					old_link_storage,
					&cp_object->link_counter_registry
				);
			if (link_storage == NULL) {
				yanet_error_add(
					err,
					"failed to spawn link counter storage "
					"for object '%s:%s'",
					cp_object->type,
					cp_object->name
				);
				goto error;
			}
			SET_OFFSET_OF(
				&object_links[link_idx].counter_storage,
				link_storage
			);
			SET_OFFSET_OF(
				&object_links[link_idx].object_ectx, object_ectx
			);

			// Register the link storage, when the link counter
			// registry holds counters, under tags from both the
			// module's path and the linked object, so the relation
			// counters are queryable by any combination of them.
			if (cp_object->link_counter_registry.count > 0 &&
			    cp_config_counter_storage_registry_insert_module_object_link(
				    ADDR_OF(&config_gen_ectx
						     ->counter_storage_registry
				    ),
				    cp_device->name,
				    cp_pipeline->name,
				    cp_function->name,
				    cp_chain->name,
				    cp_module->type,
				    cp_module->name,
				    cp_object->type,
				    cp_object->name,
				    link_storage,
				    err
			    )) {
				yanet_error_add(
					err,
					"failed to insert link counter storage "
					"for module '%s:%s' and object '%s:%s'",
					cp_module->type,
					cp_module->name,
					cp_object->type,
					cp_object->name
				);
				goto error;
			}
		}
	}

	return module_ectx;

error_storage:
	counter_storage_free(counter_storage);

error:
	module_ectx_free(cp_config_gen, module_ectx);

	return NULL;
}

static void
chain_ectx_free(
	struct cp_config_gen *cp_config_gen, struct chain_ectx *chain_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct module_ectx **module_slots = chain_ectx_module_slots(chain_ectx);
	if (module_slots != NULL) {
		for (uint64_t idx = 0; idx < chain_ectx->length; ++idx) {
			struct module_ectx *module_ectx =
				ADDR_OF(module_slots + idx);
			if (module_ectx == NULL) {
				continue;
			}

			module_ectx_free(cp_config_gen, module_ectx);
		}
		// The array exists for several modules only: a chain of one
		// module keeps the module in the context itself.
		if (chain_ectx->length > 1) {
			memory_bfree(
				memory_context,
				module_slots,
				sizeof(struct module_ectx *) *
					chain_ectx->length
			);
		}
	}

	struct module_ectx **abs_modules = ADDR_OF(&chain_ectx->modules);
	if (abs_modules != NULL) {
		memory_bfree(
			memory_context,
			abs_modules,
			sizeof(struct module_ectx *) * chain_ectx->length
		);
	}

	struct counter_storage *counter_storage =
		ADDR_OF(&chain_ectx->counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}

	memory_bfree(memory_context, chain_ectx, sizeof(struct chain_ectx));
}

static struct chain_ectx *
chain_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_chain *cp_chain,
	struct cp_config_gen *old_config_gen,
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct pipeline_ectx *pipeline_ectx,
	struct function_ectx *function_ectx,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct chain_ectx *chain_ectx = (struct chain_ectx *)memory_balloc(
		memory_context, sizeof(struct chain_ectx)
	);
	if (chain_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for chain execution context"
		);
		return NULL;
	}

	memset(chain_ectx, 0, sizeof(struct chain_ectx));
	SET_OFFSET_OF(&chain_ectx->cp_chain, cp_chain);
	chain_ectx->length = cp_chain->length;

	// The pointer arrays exist for several modules only: a chain of one
	// module keeps the module in the context itself.
	if (cp_chain->length > 1) {
		struct module_ectx **module_ptrs =
			(struct module_ectx **)memory_balloc(
				memory_context,
				sizeof(struct module_ectx *) * cp_chain->length
			);
		if (module_ptrs == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for the modules "
				"of chain '%s'",
				cp_chain->name
			);
			goto error;
		}
		memset(module_ptrs,
		       0,
		       sizeof(struct module_ectx *) * cp_chain->length);
		SET_OFFSET_OF(&chain_ectx->module_ptrs, module_ptrs);

		struct module_ectx **abs_modules =
			(struct module_ectx **)memory_balloc(
				memory_context,
				sizeof(struct module_ectx *) * cp_chain->length
			);
		if (abs_modules == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for the module "
				"addresses of chain '%s'",
				cp_chain->name
			);
			goto error;
		}
		memset(abs_modules,
		       0,
		       sizeof(struct module_ectx *) * cp_chain->length);
		SET_OFFSET_OF(&chain_ectx->modules, abs_modules);
	}

	struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);
	struct cp_pipeline *cp_pipeline = ADDR_OF(&pipeline_ectx->cp_pipeline);
	struct cp_function *cp_function = ADDR_OF(&function_ectx->cp_function);

	struct counter_storage *old_counter_storage = NULL;
	struct config_gen_ectx *old_ectx =
		cp_config_gen_worker_ectx(old_config_gen, worker_idx);
	if (old_ectx != NULL) {
		old_counter_storage =
			cp_config_counter_storage_registry_lookup_chain(
				ADDR_OF(&old_ectx->counter_storage_registry),
				cp_device->name,
				cp_pipeline->name,
				cp_function->name,
				cp_chain->name
			);
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&cp_config->counter_storage_memory_context,
		old_counter_storage,
		&cp_chain->counter_registry
	);
	if (counter_storage == NULL) {
		yanet_error_add(
			err,
			"failed to spawn counter storage for chain '%s'",
			cp_chain->name
		);
		goto error;
	}

	SET_OFFSET_OF(&chain_ectx->counter_storage, counter_storage);

	if (cp_config_counter_storage_registry_insert_chain(
		    ADDR_OF(&config_gen_ectx->counter_storage_registry),
		    cp_device->name,
		    cp_pipeline->name,
		    cp_function->name,
		    cp_chain->name,
		    counter_storage,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to insert counter storage for chain '%s'",
			cp_chain->name
		);
		goto error;
	}

	for (uint64_t idx = 0; idx < cp_chain->length; ++idx) {
		struct cp_module *cp_module = cp_config_gen_lookup_module(
			cp_config_gen,
			cp_chain->modules[idx].type,
			cp_chain->modules[idx].name
		);

		if (cp_module == NULL || cp_module->retired) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"module '%s:%s' not found in chain '%s' of "
				"function '%s' in pipeline '%s'",
				cp_chain->modules[idx].type,
				cp_chain->modules[idx].name,
				cp_chain->name,
				cp_function->name,
				cp_pipeline->name
			);
			goto error;
		}

		struct module_ectx *module_ectx = module_ectx_create(
			cp_config_gen,
			cp_module,
			old_config_gen,
			config_gen_ectx,
			device_ectx,
			pipeline_ectx,
			function_ectx,
			chain_ectx,
			worker_idx,
			err
		);
		if (module_ectx == NULL) {
			yanet_error_add(
				err,
				"failed to create module execution context for "
				"module '%s:%s' in chain '%s'",
				cp_module->type,
				cp_module->name,
				cp_chain->name
			);
			goto error;
		}

		SET_OFFSET_OF(
			chain_ectx_module_slots(chain_ectx) + idx, module_ectx
		);
	}

	return chain_ectx;

error:
	chain_ectx_free(cp_config_gen, chain_ectx);
	return NULL;
}

static void
function_ectx_free(
	struct cp_config_gen *cp_config_gen, struct function_ectx *function_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct chain_ectx **chain_ptrs =
		function_ectx_chain_slots(function_ectx);
	if (chain_ptrs != NULL) {
		for (uint64_t idx = 0; idx < function_ectx->chain_count;
		     ++idx) {
			struct chain_ectx *chain_ectx =
				ADDR_OF(chain_ptrs + idx);
			if (chain_ectx == NULL) {
				continue;
			}

			chain_ectx_free(cp_config_gen, chain_ectx);
		}
		// The array exists for a real hash demux only: a function of
		// one chain keeps the chain in the context itself.
		if (function_ectx->chain_count > 1) {
			memory_bfree(
				memory_context,
				chain_ptrs,
				sizeof(struct chain_ectx *) *
					function_ectx->chain_count
			);
		}
	}

	struct chain_ectx **abs_chains = ADDR_OF(&function_ectx->chains);
	if (abs_chains != NULL) {
		memory_bfree(
			memory_context,
			abs_chains,
			sizeof(struct chain_ectx *) * function_ectx->chain_count
		);
	}

	struct counter_storage *counter_storage =
		ADDR_OF(&function_ectx->counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}

	size_t ectx_size =
		sizeof(struct function_ectx) +
		sizeof(struct chain_ectx *) * function_ectx->chain_map_size;
	memory_bfree(memory_context, function_ectx, ectx_size);
}

static struct function_ectx *
function_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_function *cp_function,
	struct cp_config_gen *old_config_gen,
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct pipeline_ectx *pipeline_ectx,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	// The accumulation is checked against the documented bound, which
	// also keeps the sum from wrapping.
	uint64_t weight_sum = 0;
	for (uint64_t idx = 0; idx < cp_function->chain_count; ++idx) {
		uint64_t weight = cp_function->chains[idx].weight;
		if (weight > YANET_MAX_WEIGHT_SUM - weight_sum) {
			yanet_error_add(
				err,
				"chain weight sum of function '%s' exceeds the "
				"maximum of %lu",
				cp_function->name,
				(uint64_t)YANET_MAX_WEIGHT_SUM
			);
			return NULL;
		}
		weight_sum += weight;
	}

	// The product and the header addition stay checked even with the
	// bound in place, as pure arithmetic defense.
	if (weight_sum > (SIZE_MAX - sizeof(struct function_ectx)) /
				 sizeof(struct chain_ectx *)) {
		yanet_error_add(
			err,
			"execution context size of function '%s' overflows",
			cp_function->name
		);
		return NULL;
	}

	size_t ectx_size = sizeof(struct function_ectx) +
			   sizeof(struct chain_ectx *) * weight_sum;

	struct function_ectx *function_ectx = (struct function_ectx *)
		memory_balloc(memory_context, ectx_size);
	if (function_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for function "
			"execution context"
		);
		return NULL;
	}

	memset(function_ectx, 0, ectx_size);
	SET_OFFSET_OF(&function_ectx->cp_function, cp_function);
	function_ectx->chain_map_size = weight_sum;
	// The count lands before the arrays, so a failure on the second array
	// still frees the first at its real size.
	function_ectx->chain_count = cp_function->chain_count;

	// A chain is what runs a function's packets.
	if (cp_function->chain_count == 0) {
		yanet_error_add(
			err, "function '%s' has no chains", cp_function->name
		);
		goto error;
	}

	// The pointer arrays exist for a real hash demux only: a function of
	// one chain keeps the chain in its context itself.
	if (cp_function->chain_count > 1) {
		struct chain_ectx **chains =
			(struct chain_ectx **)memory_balloc(
				memory_context,
				sizeof(struct chain_ectx *) *
					cp_function->chain_count
			);
		if (chains == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for chains array "
				"in function '%s'",
				cp_function->name
			);
			goto error;
		}
		memset(chains,
		       0,
		       sizeof(struct chain_ectx *) * cp_function->chain_count);
		SET_OFFSET_OF(&function_ectx->chain_ptrs, chains);

		struct chain_ectx **abs_chains =
			(struct chain_ectx **)memory_balloc(
				memory_context,
				sizeof(struct chain_ectx *) *
					cp_function->chain_count
			);
		if (abs_chains == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for the chain "
				"addresses of function '%s'",
				cp_function->name
			);
			goto error;
		}
		memset(abs_chains,
		       0,
		       sizeof(struct chain_ectx *) * cp_function->chain_count);
		SET_OFFSET_OF(&function_ectx->chains, abs_chains);
	}

	struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);
	struct cp_pipeline *cp_pipeline = ADDR_OF(&pipeline_ectx->cp_pipeline);

	struct counter_storage *old_counter_storage = NULL;
	struct config_gen_ectx *old_ectx =
		cp_config_gen_worker_ectx(old_config_gen, worker_idx);
	if (old_ectx != NULL) {
		old_counter_storage =
			cp_config_counter_storage_registry_lookup_function(
				ADDR_OF(&old_ectx->counter_storage_registry),
				cp_device->name,
				cp_pipeline->name,
				cp_function->name
			);
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&cp_config->counter_storage_memory_context,
		old_counter_storage,
		&cp_function->counter_registry
	);
	if (counter_storage == NULL) {
		yanet_error_add(
			err,
			"failed to spawn counter storage for function '%s'",
			cp_function->name
		);
		goto error;
	}

	SET_OFFSET_OF(&function_ectx->counter_storage, counter_storage);

	if (cp_config_counter_storage_registry_insert_function(
		    ADDR_OF(&config_gen_ectx->counter_storage_registry),
		    cp_device->name,
		    cp_pipeline->name,
		    cp_function->name,
		    counter_storage,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to insert counter storage for function '%s'",
			cp_function->name
		);
		goto error;
	}

	uint64_t pos = 0;
	for (uint64_t idx = 0; idx < cp_function->chain_count; ++idx) {
		struct cp_chain *cp_chain =
			ADDR_OF(&cp_function->chains[idx].cp_chain);
		struct chain_ectx *chain_ectx = chain_ectx_create(
			cp_config_gen,
			cp_chain,
			old_config_gen,
			config_gen_ectx,
			device_ectx,
			pipeline_ectx,
			function_ectx,
			worker_idx,
			err
		);
		if (chain_ectx == NULL) {
			goto error;
		}
		SET_OFFSET_OF(
			function_ectx_chain_slots(function_ectx) + idx,
			chain_ectx
		);

		for (uint64_t weight_idx = 0;
		     weight_idx < cp_function->chains[idx].weight;
		     ++weight_idx) {
			SET_OFFSET_OF(
				function_ectx->chain_map + pos, chain_ectx
			);
			++pos;
		}
	}

	return function_ectx;

error:
	function_ectx_free(cp_config_gen, function_ectx);

	return NULL;
}

static void
pipeline_ectx_free(
	struct cp_config_gen *cp_config_gen, struct pipeline_ectx *pipeline_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct function_ectx **function_slots =
		pipeline_ectx_function_slots(pipeline_ectx);
	if (function_slots != NULL) {
		for (uint64_t idx = 0; idx < pipeline_ectx->length; ++idx) {
			struct function_ectx *function_ectx =
				ADDR_OF(function_slots + idx);
			if (function_ectx == NULL) {
				continue;
			}

			function_ectx_free(cp_config_gen, function_ectx);
		}
		// The array exists for several functions only: a pipeline of
		// one function keeps the function in the context itself.
		if (pipeline_ectx->length > 1) {
			memory_bfree(
				memory_context,
				function_slots,
				sizeof(struct function_ectx *) *
					pipeline_ectx->length
			);
		}
	}

	struct function_ectx **abs_functions =
		ADDR_OF(&pipeline_ectx->functions);
	if (abs_functions != NULL) {
		memory_bfree(
			memory_context,
			abs_functions,
			sizeof(struct function_ectx *) * pipeline_ectx->length
		);
	}

	struct counter_storage *counter_storage =
		ADDR_OF(&pipeline_ectx->counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}

	memory_bfree(
		memory_context, pipeline_ectx, sizeof(struct pipeline_ectx)
	);
}

static struct pipeline_ectx *
pipeline_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_pipeline *cp_pipeline,
	struct cp_config_gen *old_config_gen,
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct pipeline_ectx *pipeline_ectx = (struct pipeline_ectx *)
		memory_balloc(memory_context, sizeof(struct pipeline_ectx));
	if (pipeline_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for pipeline "
			"execution context"
		);
		return NULL;
	}
	memset(pipeline_ectx, 0, sizeof(struct pipeline_ectx));
	SET_OFFSET_OF(&pipeline_ectx->cp_pipeline, cp_pipeline);
	pipeline_ectx->length = cp_pipeline->length;

	// The pointer arrays exist for several functions only: a pipeline of
	// one function keeps the function in the context itself.
	if (cp_pipeline->length > 1) {
		struct function_ectx **function_ptrs =
			(struct function_ectx **)memory_balloc(
				memory_context,
				sizeof(struct function_ectx *) *
					cp_pipeline->length
			);
		if (function_ptrs == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for the functions "
				"of pipeline '%s'",
				cp_pipeline->name
			);
			goto error;
		}
		memset(function_ptrs,
		       0,
		       sizeof(struct function_ectx *) * cp_pipeline->length);
		SET_OFFSET_OF(&pipeline_ectx->function_ptrs, function_ptrs);

		struct function_ectx **abs_functions =
			(struct function_ectx **)memory_balloc(
				memory_context,
				sizeof(struct function_ectx *) *
					cp_pipeline->length
			);
		if (abs_functions == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for the function "
				"addresses of pipeline '%s'",
				cp_pipeline->name
			);
			goto error;
		}
		memset(abs_functions,
		       0,
		       sizeof(struct function_ectx *) * cp_pipeline->length);
		SET_OFFSET_OF(&pipeline_ectx->functions, abs_functions);
	}

	struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);

	struct counter_storage *old_counter_storage = NULL;
	struct config_gen_ectx *old_ectx =
		cp_config_gen_worker_ectx(old_config_gen, worker_idx);
	if (old_ectx != NULL) {
		old_counter_storage =
			cp_config_counter_storage_registry_lookup_pipeline(
				ADDR_OF(&old_ectx->counter_storage_registry),
				cp_device->name,
				cp_pipeline->name
			);
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&cp_config->counter_storage_memory_context,
		old_counter_storage,
		&cp_pipeline->counter_registry
	);
	if (counter_storage == NULL) {
		yanet_error_add(
			err,
			"failed to spawn counter storage for pipeline '%s'",
			cp_pipeline->name
		);
		goto error;
	}

	SET_OFFSET_OF(&pipeline_ectx->counter_storage, counter_storage);

	if (cp_config_counter_storage_registry_insert_pipeline(
		    ADDR_OF(&config_gen_ectx->counter_storage_registry),
		    cp_device->name,
		    cp_pipeline->name,
		    counter_storage,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to insert counter storage for pipeline '%s'",
			cp_pipeline->name
		);
		goto error;
	}

	for (uint64_t idx = 0; idx < cp_pipeline->length; ++idx) {
		struct cp_function *cp_function = cp_config_gen_lookup_function(
			cp_config_gen, cp_pipeline->functions[idx].name
		);
		if (cp_function == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"function '%s' not found for pipeline '%s'",
				cp_pipeline->functions[idx].name,
				cp_pipeline->name
			);
			goto error;
		}

		struct function_ectx *function_ectx = function_ectx_create(
			cp_config_gen,
			cp_function,
			old_config_gen,
			config_gen_ectx,
			device_ectx,
			pipeline_ectx,
			worker_idx,
			err
		);
		if (function_ectx == NULL) {
			goto error;
		}

		SET_OFFSET_OF(
			pipeline_ectx_function_slots(pipeline_ectx) + idx,
			function_ectx
		);
	}

	return pipeline_ectx;

error:
	pipeline_ectx_free(cp_config_gen, pipeline_ectx);

	return NULL;
}

static void
device_entry_ectx_free(
	struct cp_config_gen *cp_config_gen,
	struct device_entry_ectx *device_entry_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct pipeline_ectx **pipeline_ptrs =
		device_entry_ectx_pipeline_slots(device_entry_ectx);
	if (pipeline_ptrs != NULL) {
		for (uint64_t idx = 0; idx < device_entry_ectx->pipeline_count;
		     ++idx) {
			struct pipeline_ectx *pipeline_ectx =
				ADDR_OF(pipeline_ptrs + idx);
			if (pipeline_ectx == NULL) {
				continue;
			}
			pipeline_ectx_free(cp_config_gen, pipeline_ectx);
		}

		// The array exists for a real hash demux only: an entry of one
		// pipeline keeps the pipeline in the context itself.
		if (device_entry_ectx->pipeline_count > 1) {
			memory_bfree(
				memory_context,
				pipeline_ptrs,
				sizeof(struct pipeline_ectx *) *
					device_entry_ectx->pipeline_count
			);
		}
	}

	struct pipeline_ectx **abs_pipelines =
		ADDR_OF(&device_entry_ectx->pipelines);
	if (abs_pipelines != NULL) {
		memory_bfree(
			memory_context,
			abs_pipelines,
			sizeof(struct pipeline_ectx *) *
				device_entry_ectx->pipeline_count
		);
	}

	size_t ectx_size = sizeof(struct device_entry_ectx) +
			   sizeof(struct pipeline_ectx *) *
				   device_entry_ectx->pipeline_map_size;

	memory_bfree(memory_context, device_entry_ectx, ectx_size);
}

static struct device_entry_ectx *
device_entry_ectx_create(
	struct cp_config_gen *new_config_gen,
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	device_handler handler,
	struct cp_device_entry *cp_device_entry,
	struct cp_config_gen *old_config_gen,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&new_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);

	// The accumulation is checked against the documented bound, which
	// also keeps the sum from wrapping.
	uint64_t weight_sum = 0;
	for (uint64_t idx = 0; idx < cp_device_entry->pipeline_count; ++idx) {
		uint64_t weight = cp_device_entry->pipelines[idx].weight;
		if (weight > YANET_MAX_WEIGHT_SUM - weight_sum) {
			yanet_error_add(
				err,
				"pipeline weight sum of device '%s' exceeds "
				"the maximum of %lu",
				cp_device->name,
				(uint64_t)YANET_MAX_WEIGHT_SUM
			);
			return NULL;
		}
		weight_sum += weight;
	}

	// The product and the header addition stay checked even with the
	// bound in place, as pure arithmetic defense.
	if (weight_sum > (SIZE_MAX - sizeof(struct device_entry_ectx)) /
				 sizeof(struct pipeline_ectx *)) {
		yanet_error_add(
			err,
			"execution context size of device '%s' overflows",
			cp_device->name
		);
		return NULL;
	}

	size_t ectx_size = sizeof(struct device_entry_ectx) +
			   sizeof(struct pipeline_ectx *) * weight_sum;

	struct device_entry_ectx *device_entry_ectx =
		(struct device_entry_ectx *)memory_balloc(
			memory_context, ectx_size
		);
	if (device_entry_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for device "
			"entry execution context"
		);
		return NULL;
	}

	memset(device_entry_ectx, 0, ectx_size);
	device_entry_ectx->handler = handler;
	// The map size lands before the arrays, so a failed array frees the
	// entry at the size it was allocated with.
	device_entry_ectx->pipeline_map_size = weight_sum;

	device_entry_ectx->pipeline_count = cp_device_entry->pipeline_count;

	if (!device_entry_ectx->pipeline_count) {
		return device_entry_ectx;
	}

	// The pointer arrays exist for a real hash demux only: an entry of
	// one pipeline keeps the pipeline in the context itself.
	if (cp_device_entry->pipeline_count > 1) {
		struct pipeline_ectx **pipelines =
			(struct pipeline_ectx **)memory_balloc(
				memory_context,
				sizeof(struct pipeline_ectx *) *
					cp_device_entry->pipeline_count
			);
		if (pipelines == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for pipelines "
				"array in device entry"
			);
			goto error;
		}
		memset(pipelines,
		       0,
		       sizeof(struct pipeline_ectx *) *
			       cp_device_entry->pipeline_count);
		SET_OFFSET_OF(&device_entry_ectx->pipeline_ptrs, pipelines);

		struct pipeline_ectx **abs_pipelines =
			(struct pipeline_ectx **)memory_balloc(
				memory_context,
				sizeof(struct pipeline_ectx *) *
					cp_device_entry->pipeline_count
			);
		if (abs_pipelines == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for the pipeline "
				"addresses in device entry"
			);
			goto error;
		}
		memset(abs_pipelines,
		       0,
		       sizeof(struct pipeline_ectx *) *
			       cp_device_entry->pipeline_count);
		SET_OFFSET_OF(&device_entry_ectx->pipelines, abs_pipelines);
	}

	uint64_t pos = 0;
	for (uint64_t idx = 0; idx < cp_device_entry->pipeline_count; ++idx) {
		struct cp_pipeline *cp_pipeline = cp_config_gen_lookup_pipeline(
			new_config_gen, cp_device_entry->pipelines[idx].name
		);
		if (cp_pipeline == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"pipeline '%s' not found in device entry",
				cp_device_entry->pipelines[idx].name
			);
			goto error;
		}
		struct pipeline_ectx *pipeline_ectx = pipeline_ectx_create(
			new_config_gen,
			cp_pipeline,
			old_config_gen,
			config_gen_ectx,
			device_ectx,
			worker_idx,
			err
		);
		if (pipeline_ectx == NULL) {
			goto error;
		}

		SET_OFFSET_OF(
			device_entry_ectx_pipeline_slots(device_entry_ectx) +
				idx,
			pipeline_ectx
		);

		for (uint64_t weight_idx = 0;
		     weight_idx < cp_device_entry->pipelines[idx].weight;
		     ++weight_idx) {
			SET_OFFSET_OF(
				device_entry_ectx->pipeline_map + pos,
				pipeline_ectx
			);
			++pos;
		}
	}

	return device_entry_ectx;

error:
	device_entry_ectx_free(new_config_gen, device_entry_ectx);
	return NULL;
}

static void
device_ectx_free(
	struct cp_config_gen *cp_config_gen, struct device_ectx *device_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct device_entry_ectx *input =
		ADDR_OF(&device_ectx->input_pipelines);
	if (input) {
		device_entry_ectx_free(cp_config_gen, input);
	}
	struct device_entry_ectx *output =
		ADDR_OF(&device_ectx->output_pipelines);
	if (output) {
		device_entry_ectx_free(cp_config_gen, output);
	}

	struct counter_storage *counter_storage =
		ADDR_OF(&device_ectx->counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}

	size_t ectx_size = sizeof(struct device_ectx);
	memory_bfree(memory_context, device_ectx, ectx_size);
}

static struct device_ectx *
device_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_device *cp_device,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen *old_config_gen,
	uint64_t device_idx,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct dp_config *dp_config = ADDR_OF(&cp_config->dp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	size_t ectx_size = sizeof(struct device_ectx);

	struct device_ectx *device_ectx =
		(struct device_ectx *)memory_balloc(memory_context, ectx_size);
	if (device_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for device execution context"
		);
		return NULL;
	}

	memset(device_ectx, 0, ectx_size);
	// The ids land before any nested context is created: the module
	// contexts stamp their registry device from here, and the entries
	// need theirs before their own pipelines are built.
	device_ectx->device_id = (uint16_t)device_idx;
	SET_OFFSET_OF(&device_ectx->cp_device, cp_device);
	SET_OFFSET_OF(&device_ectx->config_gen_ectx, config_gen_ectx);

	struct counter_storage *old_counter_storage = NULL;
	struct config_gen_ectx *old_ectx =
		cp_config_gen_worker_ectx(old_config_gen, worker_idx);
	if (old_ectx != NULL) {
		old_counter_storage =
			cp_config_counter_storage_registry_lookup_device(
				ADDR_OF(&old_ectx->counter_storage_registry),
				cp_device->name
			);
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&cp_config->counter_storage_memory_context,
		old_counter_storage,
		&cp_device->counter_registry
	);
	if (counter_storage == NULL) {
		yanet_error_add(
			err,
			"failed to spawn counter storage for device '%s'",
			cp_device->name
		);
		goto error;
	}

	SET_OFFSET_OF(&device_ectx->counter_storage, counter_storage);

	if (cp_config_counter_storage_registry_insert_device(
		    ADDR_OF(&config_gen_ectx->counter_storage_registry),
		    cp_device->name,
		    counter_storage,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to insert counter storage for device '%s'",
			cp_device->name
		);
		goto error;
	}

	struct dp_device *dp_device =
		ADDR_OF(&dp_config->dp_devices) + cp_device->dp_device_idx;

	struct device_entry_ectx *input = device_entry_ectx_create(
		cp_config_gen,
		config_gen_ectx,
		device_ectx,
		dp_device->input_handler,
		ADDR_OF(&cp_device->input_pipelines),
		old_config_gen,
		worker_idx,
		err
	);
	if (input == NULL) {
		goto error;
	}
	SET_OFFSET_OF(&device_ectx->input_pipelines, input);
	SET_OFFSET_OF(&input->device_ectx, device_ectx);
	input->direction = device_entry_direction_input;

	struct device_entry_ectx *output = device_entry_ectx_create(
		cp_config_gen,
		config_gen_ectx,
		device_ectx,
		dp_device->output_handler,
		ADDR_OF(&cp_device->output_pipelines),
		old_config_gen,
		worker_idx,
		err
	);
	if (output == NULL) {
		goto error;
	}
	SET_OFFSET_OF(&device_ectx->output_pipelines, output);
	SET_OFFSET_OF(&output->device_ectx, device_ectx);
	output->direction = device_entry_direction_output;

	return device_ectx;

error:
	device_ectx_free(cp_config_gen, device_ectx);

	return NULL;
}

static void
object_ectx_free(
	struct cp_config_gen *cp_config_gen, struct object_ectx *object_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct counter_storage *counter_storage =
		ADDR_OF(&object_ectx->counter_storage);
	if (counter_storage != NULL) {
		counter_storage_free(counter_storage);
	}

	// The buffer is opaque here: only its size, read back from the
	// object's dataplane slot, and its lifetime are known.
	struct cp_object *cp_object = ADDR_OF(&object_ectx->cp_object);
	struct dp_config *dp_config = ADDR_OF(&cp_config->dp_config);
	struct dp_object *dp_objects = ADDR_OF(&dp_config->dp_objects);
	struct dp_object *dp_object = dp_objects + cp_object->dp_object_idx;
	void *object_prepared = ADDR_OF(&object_ectx->object_prepared);
	if (object_prepared != NULL) {
		memory_bfree(
			memory_context,
			object_prepared,
			dp_object->prepared_size
		);
	}

	memory_bfree(memory_context, object_ectx, sizeof(struct object_ectx));
}

// Spawn one object's per-worker counter storage and register it under its
// object_type/object_name tags so it is reachable through the config
// generation's counter storage registry.
//
// A storage of no counters is left out of the registry, as a link's is: it
// holds no values to query or to carry. The counter_storage field is set
// before the registry insert so the error path's object_ectx_free reaches and
// frees the spawned storage if the insert fails, mirroring device_ectx_create.
static struct object_ectx *
object_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_object *cp_object,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen *old_config_gen,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct object_ectx *object_ectx = (struct object_ectx *)memory_balloc(
		memory_context, sizeof(struct object_ectx)
	);
	if (object_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for object execution context"
		);
		return NULL;
	}
	memset(object_ectx, 0, sizeof(struct object_ectx));
	SET_OFFSET_OF(&object_ectx->cp_object, cp_object);
	object_ectx->worker_idx = worker_idx;

	struct dp_config *dp_config = ADDR_OF(&cp_config->dp_config);
	struct dp_object *dp_objects = ADDR_OF(&dp_config->dp_objects);
	struct dp_object *dp_object = dp_objects + cp_object->dp_object_idx;

	// The buffer is opaque to the control plane: the object fills it
	// in the dataplane during the absolutization pass.
	if (dp_object->prepared_size > 0) {
		void *object_prepared =
			memory_balloc(memory_context, dp_object->prepared_size);
		if (object_prepared == NULL) {
			yanet_error_add(
				err,
				"failed to allocate the prepared buffer of "
				"object '%s:%s'",
				cp_object->type,
				cp_object->name
			);
			goto error;
		}
		memset(object_prepared, 0, dp_object->prepared_size);
		SET_OFFSET_OF(&object_ectx->object_prepared, object_prepared);
	}

	struct counter_storage *old_counter_storage = NULL;
	struct config_gen_ectx *old_ectx =
		cp_config_gen_worker_ectx(old_config_gen, worker_idx);
	if (old_ectx != NULL) {
		old_counter_storage =
			cp_config_counter_storage_registry_lookup_object(
				ADDR_OF(&old_ectx->counter_storage_registry),
				cp_object->type,
				cp_object->name
			);
	}

	struct counter_storage *counter_storage = counter_storage_spawn(
		&cp_config->counter_storage_memory_context,
		old_counter_storage,
		&cp_object->counter_registry
	);
	if (counter_storage == NULL) {
		yanet_error_add(
			err,
			"failed to spawn counter storage for object '%s:%s'",
			cp_object->type,
			cp_object->name
		);
		goto error;
	}

	SET_OFFSET_OF(&object_ectx->counter_storage, counter_storage);

	if (cp_object->counter_registry.count > 0 &&
	    cp_config_counter_storage_registry_insert_object(
		    ADDR_OF(&config_gen_ectx->counter_storage_registry),
		    cp_object->type,
		    cp_object->name,
		    counter_storage,
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to insert counter storage for object '%s:%s'",
			cp_object->type,
			cp_object->name
		);
		goto error;
	}

	return object_ectx;

error:
	object_ectx_free(cp_config_gen, object_ectx);

	return NULL;
}

void
config_gen_ectx_free(
	struct cp_config_gen *cp_config_gen,
	struct config_gen_ectx *config_gen_ectx
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct device_ectx **device_ptrs =
		ADDR_OF(&config_gen_ectx->device_ptrs);
	if (device_ptrs != NULL) {
		for (uint64_t device_idx = 0;
		     device_idx < config_gen_ectx->device_count;
		     ++device_idx) {

			struct device_ectx *device_ectx =
				ADDR_OF(device_ptrs + device_idx);

			if (device_ectx != NULL) {
				device_ectx_free(cp_config_gen, device_ectx);
			}
		}
		memory_bfree(
			memory_context,
			device_ptrs,
			sizeof(struct device_ectx *) *
				config_gen_ectx->device_count
		);
	}

	uint16_t *egress_backing = ADDR_OF(&config_gen_ectx->egress_backing);
	if (egress_backing != NULL) {
		memory_bfree(
			memory_context,
			egress_backing,
			sizeof(uint16_t) * config_gen_ectx->device_count
		);
	}

	struct packet_list *tx_buckets = ADDR_OF(&config_gen_ectx->tx_buckets);
	if (tx_buckets != NULL) {
		memory_bfree(
			memory_context,
			tx_buckets,
			config_gen_ectx_tx_buckets_size(
				config_gen_ectx->tx_bucket_count
			)
		);
	}

	uint16_t *backing_registry =
		ADDR_OF(&config_gen_ectx->backing_registry);
	if (backing_registry != NULL) {
		memory_bfree(
			memory_context,
			backing_registry,
			sizeof(uint16_t) *
				config_gen_ectx->backing_registry_count
		);
	}

	struct object_ectx **objects = ADDR_OF(&config_gen_ectx->objects);
	if (objects != NULL) {
		for (uint64_t object_idx = 0;
		     object_idx < config_gen_ectx->object_count;
		     ++object_idx) {
			struct object_ectx *object_ectx =
				ADDR_OF(objects + object_idx);
			if (object_ectx != NULL) {
				object_ectx_free(cp_config_gen, object_ectx);
			}
		}
		memory_bfree(
			memory_context,
			objects,
			sizeof(struct object_ectx *) *
				config_gen_ectx->object_count
		);
	}

	struct cp_config_counter_storage_registry *registry =
		ADDR_OF(&config_gen_ectx->counter_storage_registry);
	if (registry != NULL) {
		cp_config_counter_storage_registry_fini(registry);
		memory_bfree(
			&cp_config->memory_context,
			registry,
			sizeof(struct cp_config_counter_storage_registry)
		);
	}

	size_t ectx_size =
		sizeof(struct config_gen_ectx) +
		sizeof(struct device_ectx *) * config_gen_ectx->device_count;

	memory_bfree(memory_context, config_gen_ectx, ectx_size);
}

static int
link_module_ectx(
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct pipeline_ectx *pipeline_ectx,
	struct function_ectx *function_ectx,
	struct chain_ectx *chain_ectx,
	struct module_ectx *module_ectx,
	yanet_error **err
) {
	(void)device_entry_ectx;
	(void)pipeline_ectx;
	(void)function_ectx;
	(void)chain_ectx;

	struct cp_config_gen *cp_config_gen =
		ADDR_OF(&config_gen_ectx->cp_config_gen);
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	struct cp_module *cp_module = ADDR_OF(&module_ectx->cp_module);

	// Every device context of the generation exists by the time the
	// link pass runs, so each module device resolves to the entries of
	// its named device directly; a device absent from the generation
	// keeps the invalid target. The owning device's id rides the
	// context for the classifiers.
	struct module_device_target *device_targets =
		(struct module_device_target *)memory_balloc(
			memory_context,
			sizeof(struct module_device_target) *
				cp_module->device_count
		);
	if (cp_module->device_count && device_targets == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for the device targets of "
			"module '%s:%s'",
			cp_module->type,
			cp_module->name
		);
		goto error;
	}
	for (uint64_t idx = 0; idx < cp_module->device_count; ++idx) {
		device_targets[idx].device_id = (uint16_t)-1;
		SET_OFFSET_OF(&device_targets[idx].input_entry, NULL);
		SET_OFFSET_OF(&device_targets[idx].output_entry, NULL);
	}
	SET_OFFSET_OF(&module_ectx->device_targets, device_targets);
	module_ectx->device_target_count = cp_module->device_count;

	struct cp_module_device *m_devices = ADDR_OF(&cp_module->devices);
	struct cp_device *owning_cp_device = ADDR_OF(&device_ectx->cp_device);
	struct device_ectx **device_ptrs =
		ADDR_OF(&config_gen_ectx->device_ptrs);

	for (uint64_t m_idx = 0; m_idx < cp_module->device_count; ++m_idx) {
		if (!strncmp(
			    owning_cp_device->name,
			    m_devices[m_idx].name,
			    CP_DEVICE_NAME_LEN
		    )) {
			module_ectx->module_device_id = m_idx;
		}

		for (uint64_t c_idx = 0; c_idx < config_gen_ectx->device_count;
		     ++c_idx) {
			struct device_ectx *target_device_ectx =
				ADDR_OF(device_ptrs + c_idx);
			if (target_device_ectx == NULL) {
				continue;
			}
			struct cp_device *cp_device =
				ADDR_OF(&target_device_ectx->cp_device);
			if (strncmp(m_devices[m_idx].name,
				    cp_device->name,
				    CP_DEVICE_NAME_LEN)) {
				continue;
			}

			device_targets[m_idx].device_id = c_idx;
			SET_OFFSET_OF(
				&device_targets[m_idx].input_entry,
				ADDR_OF(&target_device_ectx->input_pipelines)
			);
			SET_OFFSET_OF(
				&device_targets[m_idx].output_entry,
				ADDR_OF(&target_device_ectx->output_pipelines)
			);
		}
	}

	return 0;

error:
	return -1;
}

static int
link_chain_ectx(
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct pipeline_ectx *pipeline_ectx,
	struct function_ectx *function_ectx,
	struct chain_ectx *chain_ectx,
	yanet_error **err
) {
	struct module_ectx **module_slots = chain_ectx_module_slots(chain_ectx);
	for (uint64_t idx = 0; idx < chain_ectx->length; ++idx) {
		struct module_ectx *module_ectx = ADDR_OF(module_slots + idx);
		if (module_ectx == NULL) {
			continue;
		}
		if (link_module_ectx(
			    config_gen_ectx,
			    device_ectx,
			    device_entry_ectx,
			    pipeline_ectx,
			    function_ectx,
			    chain_ectx,
			    module_ectx,
			    err
		    )) {
			yanet_error_add(
				err, "failed to link module execution context"
			);
			goto error;
		}
	}

	return 0;

error:
	return -1;
}

static int
link_function_ectx(
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct pipeline_ectx *pipeline_ectx,
	struct function_ectx *function_ectx,
	yanet_error **err
) {
	struct chain_ectx **chain_ptrs =
		function_ectx_chain_slots(function_ectx);
	for (uint64_t idx = 0; idx < function_ectx->chain_count; ++idx) {
		struct chain_ectx *chain_ectx = ADDR_OF(chain_ptrs + idx);
		if (chain_ectx == NULL) {
			continue;
		}
		if (link_chain_ectx(
			    config_gen_ectx,
			    device_ectx,
			    device_entry_ectx,
			    pipeline_ectx,
			    function_ectx,
			    chain_ectx,
			    err
		    )) {
			yanet_error_add(
				err, "failed to link chain execution context"
			);
			goto error;
		}
	}

	return 0;

error:
	return -1;
}

static int
link_pipeline_ectx(
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct device_entry_ectx *device_entry_ectx,
	struct pipeline_ectx *pipeline_ectx,
	yanet_error **err
) {
	struct function_ectx **function_slots =
		pipeline_ectx_function_slots(pipeline_ectx);
	for (uint64_t idx = 0; idx < pipeline_ectx->length; ++idx) {
		struct function_ectx *function_ectx =
			ADDR_OF(function_slots + idx);
		if (function_ectx == NULL) {
			continue;
		}
		if (link_function_ectx(
			    config_gen_ectx,
			    device_ectx,
			    device_entry_ectx,
			    pipeline_ectx,
			    function_ectx,
			    err
		    )) {
			yanet_error_add(
				err, "failed to link function execution context"
			);
			goto error;
		}
	}

	return 0;

error:
	return -1;
}

static int
link_device_entry_ectx(
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	struct device_entry_ectx *device_entry_ectx,
	yanet_error **err
) {
	struct pipeline_ectx **pipeline_ptrs =
		device_entry_ectx_pipeline_slots(device_entry_ectx);
	for (uint64_t idx = 0; idx < device_entry_ectx->pipeline_count; ++idx) {
		struct pipeline_ectx *pipeline_ectx =
			ADDR_OF(pipeline_ptrs + idx);
		if (pipeline_ectx == NULL) {
			continue;
		}
		if (link_pipeline_ectx(
			    config_gen_ectx,
			    device_ectx,
			    device_entry_ectx,
			    pipeline_ectx,
			    err
		    )) {
			yanet_error_add(
				err, "failed to link pipeline execution context"
			);
			goto error;
		}
	}

	return 0;

error:
	return -1;
}

static int
link_device_ectx(
	struct config_gen_ectx *config_gen_ectx,
	struct device_ectx *device_ectx,
	yanet_error **err
) {
	if (link_device_entry_ectx(
		    config_gen_ectx,
		    device_ectx,
		    ADDR_OF(&device_ectx->input_pipelines),
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to link input device entry execution context"
		);
		goto error;
	}
	if (link_device_entry_ectx(
		    config_gen_ectx,
		    device_ectx,
		    ADDR_OF(&device_ectx->output_pipelines),
		    err
	    )) {
		yanet_error_add(
			err,
			"failed to link output device entry execution context"
		);
		goto error;
	}

	return 0;

error:
	return -1;
}

static int
link_config_gen_ectx(
	struct config_gen_ectx *config_gen_ectx, yanet_error **err
) {
	struct device_ectx **device_ptrs =
		ADDR_OF(&config_gen_ectx->device_ptrs);
	for (uint64_t idx = 0; idx < config_gen_ectx->device_count; ++idx) {
		struct device_ectx *device_ectx = ADDR_OF(device_ptrs + idx);
		if (device_ectx == NULL) {
			continue;
		}
		if (link_device_ectx(config_gen_ectx, device_ectx, err)) {
			yanet_error_add(
				err, "failed to link device execution context"
			);
			goto error;
		}
	}

	return 0;

error:
	return -1;
}

// Marks the objects the module configurations of the generation link.
//
// Each link is resolved to its object's slot in the object registry, as a
// module's context resolves it, so a link naming no published object marks
// nothing.
static void
config_gen_mark_linked_objects(
	struct cp_config_gen *cp_config_gen, uint8_t *linked
) {
	uint64_t module_count =
		cp_module_registry_size(&cp_config_gen->module_registry);
	for (uint64_t idx = 0; idx < module_count; ++idx) {
		struct cp_module *module =
			cp_config_gen_get_module(cp_config_gen, idx);
		if (module == NULL) {
			continue;
		}

		struct cp_module_object *links = ADDR_OF(&module->objects);
		for (uint64_t link_idx = 0; link_idx < module->object_count;
		     ++link_idx) {
			uint64_t object_idx;
			if (!cp_config_gen_lookup_object_index(
				    cp_config_gen,
				    links[link_idx].type,
				    links[link_idx].name,
				    &object_idx
			    )) {
				linked[object_idx] = 1;
			}
		}
	}
}

static struct config_gen_ectx *
config_gen_ectx_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_config_gen *old_config_gen,
	const uint8_t *linked_objects,
	uint64_t worker_idx,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	uint64_t device_count =
		cp_device_registry_capacity(&cp_config_gen->device_registry);

	size_t ectx_size = sizeof(struct config_gen_ectx) +
			   sizeof(struct device_ectx *) * device_count;

	struct config_gen_ectx *config_gen_ectx = (struct config_gen_ectx *)
		memory_balloc(memory_context, ectx_size);
	if (config_gen_ectx == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for config "
			"generation execution context"
		);
		return NULL;
	}
	memset(config_gen_ectx, 0, ectx_size);
	packet_front_init(&config_gen_ectx->packet_front);

	SET_OFFSET_OF(&config_gen_ectx->cp_config_gen, cp_config_gen);
	config_gen_ectx->gen = cp_config_gen->gen;

	config_gen_ectx->device_count = device_count;
	config_gen_ectx->object_count =
		cp_object_registry_capacity(&cp_config_gen->object_registry);

	struct device_ectx **device_ptrs = (struct device_ectx **)memory_balloc(
		memory_context, sizeof(struct device_ectx *) * device_count
	);
	if (device_ptrs == NULL && device_count > 0) {
		yanet_error_add(
			err,
			"failed to allocate memory for the device "
			"addresses of the config generation"
		);
		goto error;
	}
	if (device_count > 0) {
		memset(device_ptrs,
		       0,
		       sizeof(struct device_ectx *) * device_count);
	}
	SET_OFFSET_OF(&config_gen_ectx->device_ptrs, device_ptrs);

	// The no-port sentinel everywhere first: a slot with no device, or
	// one whose name matches no port, must read as port-less rather
	// than as whatever a zeroed byte pattern would decode to.
	uint16_t *egress_backing = (uint16_t *)memory_balloc(
		memory_context, sizeof(uint16_t) * device_count
	);
	if (egress_backing == NULL && device_count > 0) {
		yanet_error_add(
			err,
			"failed to allocate memory for the egress "
			"backing table of the config generation"
		);
		goto error;
	}
	if (device_count > 0) {
		memset(egress_backing, 0xFF, sizeof(uint16_t) * device_count);
	}
	SET_OFFSET_OF(&config_gen_ectx->egress_backing, egress_backing);

	// One transmit bucket per physical port: every egress the backing
	// table can name has a bucket to land in.
	//
	// The array takes whole cache lines whatever the port count, so no
	// worker's buckets share a line with what another worker writes.
	struct dp_config *dp_config = ADDR_OF(&cp_config->dp_config);
	uint32_t tx_bucket_count =
		(uint32_t)dp_config->dp_topology.device_count;
	config_gen_ectx->tx_bucket_count = tx_bucket_count;
	struct packet_list *tx_buckets = (struct packet_list *)memory_balloc(
		memory_context, config_gen_ectx_tx_buckets_size(tx_bucket_count)
	);
	if (tx_buckets == NULL && tx_bucket_count > 0) {
		yanet_error_add(
			err,
			"failed to allocate memory for the transmit "
			"buckets of the config generation"
		);
		goto error;
	}
	for (uint32_t idx = 0; idx < tx_bucket_count; ++idx) {
		packet_list_init(tx_buckets + idx);
	}
	SET_OFFSET_OF(&config_gen_ectx->tx_buckets, tx_buckets);

	struct cp_config_counter_storage_registry *registry =
		(struct cp_config_counter_storage_registry *)memory_balloc(
			&cp_config->memory_context,
			sizeof(struct cp_config_counter_storage_registry)
		);
	if (registry == NULL) {
		yanet_error_add(
			err, "failed to allocate counter storage registry"
		);
		goto error;
	}
	if (cp_config_counter_storage_registry_init(
		    &cp_config->memory_context, registry, err
	    )) {
		memory_bfree(
			&cp_config->memory_context,
			registry,
			sizeof(struct cp_config_counter_storage_registry)
		);
		yanet_error_add(err, "failed to init counter storage registry");
		goto error;
	}
	SET_OFFSET_OF(&config_gen_ectx->counter_storage_registry, registry);

	if (config_gen_ectx->object_count > 0) {
		struct object_ectx **objects =
			(struct object_ectx **)memory_balloc(
				memory_context,
				sizeof(struct object_ectx *) *
					config_gen_ectx->object_count
			);
		if (objects == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for object "
				"execution contexts"
			);
			goto error;
		}
		memset(objects,
		       0,
		       sizeof(struct object_ectx *) *
			       config_gen_ectx->object_count);
		SET_OFFSET_OF(&config_gen_ectx->objects, objects);

		// Objects are spawned before devices so that module execution
		// contexts, created during device build, find their linked
		// object's per-worker context already in place.
		//
		// An object no module configuration of the generation links
		// gets none: nothing below the devices reaches it.
		for (uint64_t object_idx = 0;
		     object_idx < config_gen_ectx->object_count;
		     ++object_idx) {
			struct cp_object *cp_object = cp_config_gen_get_object(
				cp_config_gen, object_idx
			);
			if (cp_object == NULL || !linked_objects[object_idx]) {
				continue;
			}

			struct object_ectx *object_ectx = object_ectx_create(
				cp_config_gen,
				cp_object,
				config_gen_ectx,
				old_config_gen,
				worker_idx,
				err
			);
			if (object_ectx == NULL) {
				goto error;
			}
			SET_OFFSET_OF(objects + object_idx, object_ectx);
		}
	}

	// FIXME: cp_config_gen_device_count
	for (uint64_t device_idx = 0; device_idx < device_count; ++device_idx) {

		struct cp_device *cp_device =
			cp_config_gen_get_device(cp_config_gen, device_idx);
		if (cp_device == NULL) {
			config_gen_ectx->devices[device_idx] = NULL;
			continue;
		}

		// The physical transmit device is the topology slot carrying
		// this device's name; a name no port answers to leaves the
		// no-port sentinel in place.
		struct dp_topology *topology = &dp_config->dp_topology;
		struct dp_port *ports = ADDR_OF(&topology->devices);
		for (uint64_t port_idx = 0; port_idx < topology->device_count;
		     ++port_idx) {
			if (strncmp(ports[port_idx].device_name,
				    cp_device->name,
				    sizeof(ports[port_idx].device_name)) == 0) {
				egress_backing[device_idx] = (uint16_t)port_idx;
				break;
			}
		}

		struct device_ectx *device_ectx = device_ectx_create(
			cp_config_gen,
			cp_device,
			config_gen_ectx,
			old_config_gen,
			device_idx,
			worker_idx,
			err
		);
		if (device_ectx == NULL) {
			goto error;
		}
		SET_OFFSET_OF(device_ptrs + device_idx, device_ectx);

		// Both entries name this device, the one at this table index.
		ADDR_OF(&device_ectx->input_pipelines)->device_id =
			(uint16_t)device_idx;
		ADDR_OF(&device_ectx->output_pipelines)->device_id =
			(uint16_t)device_idx;
	}

	// Reverse the backing table once: the receive stamp starts from a
	// worker assignment's physical device and needs the registry slot
	// behind it. The first registry entry wins when several share one
	// port, and a device nothing backs keeps the no-port sentinel, so
	// receive on it drops into the absent-device path.
	uint64_t backing_registry_count = dp_config->dp_topology.device_count;
	config_gen_ectx->backing_registry_count = backing_registry_count;
	uint16_t *backing_registry = (uint16_t *)memory_balloc(
		memory_context, sizeof(uint16_t) * backing_registry_count
	);
	if (backing_registry == NULL && backing_registry_count > 0) {
		yanet_error_add(
			err,
			"failed to allocate memory for the reverse backing "
			"table of the config generation"
		);
		goto error;
	}
	if (backing_registry_count > 0) {
		memset(backing_registry,
		       0xFF,
		       sizeof(uint16_t) * backing_registry_count);
	}
	for (uint64_t device_idx = 0; device_idx < device_count; ++device_idx) {
		uint16_t physical_device_id = egress_backing[device_idx];
		if (physical_device_id == UINT16_MAX ||
		    physical_device_id >= backing_registry_count) {
			continue;
		}
		if (backing_registry[physical_device_id] == UINT16_MAX) {
			backing_registry[physical_device_id] =
				(uint16_t)device_idx;
		}
	}
	SET_OFFSET_OF(&config_gen_ectx->backing_registry, backing_registry);

	if (link_config_gen_ectx(config_gen_ectx, err)) {
		yanet_error_add(
			err,
			"failed to link config generation execution context"
		);
		goto error;
	}

	return config_gen_ectx;

error:
	config_gen_ectx_free(cp_config_gen, config_gen_ectx);

	return NULL;
}

static inline struct cp_config_counter_storage_registry *
worker_storages(struct config_gen_ectx **roots, uint64_t worker) {
	struct config_gen_ectx *root = ADDR_OF(roots + worker);
	return ADDR_OF(&root->counter_storage_registry);
}

// The module's seven tags are normalized in key order. All workers build
// positions in the same order, so only worker zero needs a reverse index.
static void
finish_positions(
	struct config_gen_ectx **roots,
	uint64_t workers,
	struct cp_config_gen *gen,
	struct cp_config_gen *old
) {
	struct cp_config_counter_storage_registry *first =
		worker_storages(roots, 0);
	struct cp_counter_storage *items = ADDR_OF(&first->items);
	for (size_t idx = 0; idx < first->count; ++idx) {
		struct cp_counter_storage *item = items + idx;
		if (item->tag_count != 7 ||
		    strcmp(item->tags[3].value, "module") != 0) {
			continue;
		}
		uint64_t hash = registry_hash_name_pair(
			item->tags[4].value,
			COUNTER_TAG_VALUE_LEN,
			item->tags[5].value,
			COUNTER_TAG_VALUE_LEN
		);
		struct cp_counter_storage *bucket = items + hash % first->count;
		item->position_next = bucket->position_bucket;
		bucket->position_bucket = idx + 1;
	}
	for (size_t idx = 0; idx < first->count; ++idx) {
		for (uint32_t head = items[idx].position_bucket; head != 0;
		     head = items[head - 1].position_next) {
			struct cp_counter_storage *leader = items + head - 1;
			if (leader->position_count != 0) {
				continue;
			}
			struct counter_storage *storage =
				ADDR_OF(&leader->storage);
			struct counter_registry *registry =
				ADDR_OF(&storage->registry);
			uint64_t count = 0, prior_count = 0, epoch = 0;
			bool continuous = old != NULL &&
					  old->config_gen_ectx_count == workers;
			for (uint32_t link = head; link != 0;
			     link = items[link - 1].position_next) {
				struct cp_counter_storage *item =
					items + link - 1;
				storage = ADDR_OF(&item->storage);
				if (ADDR_OF(&storage->registry) != registry) {
					continue;
				}
				++count;
				for (uint64_t worker = 0;
				     continuous && worker < workers;
				     ++worker) {
					struct config_gen_ectx *root =
						cp_config_gen_worker_ectx(
							old, worker
						);
					struct cp_counter_storage *prior =
						root == NULL
							? NULL
							: cp_counter_storage_previous(
								  ADDR_OF(&root->counter_storage_registry
								  ),
								  item
							  );
					if (prior == NULL ||
					    prior->position_epoch == 0 ||
					    (!old->counter_epochs_exhausted &&
					     prior->position_epoch > old->gen
					    )) {
						continuous = false;
					} else if (epoch == 0) {
						epoch = prior->position_epoch;
						prior_count =
							prior->position_count;
					} else if (prior->position_epoch !=
							   epoch ||
						   prior->position_count !=
							   prior_count) {
						continuous = false;
					}
				}
			}
			if (!continuous || count != prior_count) {
				epoch = gen->counter_epochs_exhausted
						? 0
						: gen->gen;
			}
			for (uint32_t link = head; link != 0;
			     link = items[link - 1].position_next) {
				storage = ADDR_OF(&items[link - 1].storage);
				if (ADDR_OF(&storage->registry) != registry) {
					continue;
				}
				for (uint64_t worker = 0; worker < workers;
				     ++worker) {
					struct cp_config_counter_storage_registry
						*all = worker_storages(
							roots, worker
						);
					struct cp_counter_storage *item =
						ADDR_OF(&all->items) +
						(link - 1);
					item->position_count = count;
					item->position_epoch = epoch;
				}
			}
		}
	}
}

struct config_gen_ectx **
config_gen_ectxs_create(
	struct cp_config_gen *cp_config_gen,
	struct cp_config_gen *old_config_gen,
	uint64_t worker_count,
	yanet_error **err
) {
	struct cp_config *cp_config = ADDR_OF(&cp_config_gen->cp_config);
	struct memory_context *memory_context = &cp_config->ectx_memory_context;

	if (worker_count == 0) {
		yanet_error_add(
			err, "cannot build execution context for zero workers"
		);
		return NULL;
	}

	// Only the objects a module configuration links get a context. Their
	// marks are made once, for every worker's tree.
	uint64_t object_count =
		cp_object_registry_capacity(&cp_config_gen->object_registry);
	uint8_t *linked_objects = NULL;
	if (object_count > 0) {
		linked_objects = calloc(object_count, 1);
		if (linked_objects == NULL) {
			yanet_error_add(
				err,
				"failed to allocate the marks of the linked "
				"objects"
			);
			return NULL;
		}
		config_gen_mark_linked_objects(cp_config_gen, linked_objects);
	}

	struct config_gen_ectx **ectxs =
		(struct config_gen_ectx **)memory_balloc(
			memory_context,
			sizeof(struct config_gen_ectx *) * worker_count
		);
	if (ectxs == NULL) {
		free(linked_objects);
		yanet_error_add(
			err,
			"failed to allocate per-worker execution context array"
		);
		return NULL;
	}
	memset(ectxs, 0, sizeof(struct config_gen_ectx *) * worker_count);

	for (uint64_t worker_idx = 0; worker_idx < worker_count; ++worker_idx) {
		struct config_gen_ectx *config_gen_ectx =
			config_gen_ectx_create(
				cp_config_gen,
				old_config_gen,
				linked_objects,
				worker_idx,
				err
			);
		if (config_gen_ectx == NULL) {
			yanet_error_add(
				err,
				"failed to build execution context for "
				"worker %lu",
				worker_idx
			);
			goto error;
		}
		SET_OFFSET_OF(ectxs + worker_idx, config_gen_ectx);
	}

	free(linked_objects);
	finish_positions(ectxs, worker_count, cp_config_gen, old_config_gen);
	return ectxs;

error:
	for (uint64_t worker_idx = 0; worker_idx < worker_count; ++worker_idx) {
		struct config_gen_ectx *config_gen_ectx =
			ADDR_OF(ectxs + worker_idx);
		if (config_gen_ectx != NULL) {
			config_gen_ectx_free(cp_config_gen, config_gen_ectx);
		}
	}
	free(linked_objects);
	memory_bfree(
		memory_context,
		ectxs,
		sizeof(struct config_gen_ectx *) * worker_count
	);
	return NULL;
}
