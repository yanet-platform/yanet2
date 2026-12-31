#include "gen_resolve.h"

#include <assert.h>
#include <errno.h>

#include "lib/dataplane/pipeline/econtext.h"

#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/vmap.h"
#include "lib/dataplane/config/zone.h"

struct dp_config *
module_ectx_dp_config(struct module_ectx *module_ectx) {
	struct config_gen_ectx *config_gen_ectx =
		module_ectx->abs_config_gen_ectx;
	if (config_gen_ectx == NULL) {
		return NULL;
	}

	struct cp_config_gen *cp_config_gen =
		ADDR_OF(&config_gen_ectx->cp_config_gen);
	if (cp_config_gen == NULL) {
		return NULL;
	}

	return ADDR_OF(&cp_config_gen->dp_config);
}

static void
module_put(
	struct dp_config *dp, struct dp_module *ops, struct cp_module *item
) {
	assert(item->entity.dp_refcnt != 0);
	if (--item->entity.dp_refcnt == 0) {
		if (ops->release_handler != NULL) {
			ops->release_handler(dp, item);
		}
		dp_vmap_release(&item->entity);
	}
}

static int
module_acquire(
	struct dp_config *dp,
	struct config_gen_ectx *root,
	struct module_ectx *ctx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_module *item = ctx->abs_cp_module;
	int rc = -EINVAL;
	if (dp == NULL || item->dp_module_idx >= dp->module_count) {
		goto refuse;
	}
	struct dp_module *ops = ADDR_OF(&dp->dp_modules) + item->dp_module_idx;
	if (item->entity.dp_refcnt == 0) {
		rc = dp_vmap_mount(dp, &item->entity);
		if (rc != 0) {
			goto refuse;
		}
		if (ops->commit_handler != NULL) {
			rc = ops->commit_handler(dp, item);
			if (rc != 0) {
				dp_vmap_release(&item->entity);
				goto refuse;
			}
		}
	}
	++item->entity.dp_refcnt;
	if (ops->commit_ectx_handler != NULL) {
		rc = ops->commit_ectx_handler(ctx, item);
		if (rc != 0) {
			module_put(dp, ops, item);
			goto refuse;
		}
	}
	ctx->previous_committed = root->committed_modules;
	root->committed_modules = ctx;
	return 0;
refuse:
	cp_config_gen_verdict_name(
		verdict, CP_CONFIG_GEN_VERDICT_MODULE, item->type, item->name
	);
	return rc;
}

static void
device_put(struct cp_device *item) {
	assert(item->entity.dp_refcnt != 0);
	if (--item->entity.dp_refcnt == 0) {
		dp_vmap_release(&item->entity);
	}
}

static int
device_acquire(
	struct dp_config *dp,
	struct config_gen_ectx *root,
	struct device_ectx *ctx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_device *item = ctx->abs_cp_device;
	int rc = -EINVAL;
	if (item->entity.dp_refcnt == 0) {
		rc = dp_vmap_mount(dp, &item->entity);
		if (rc != 0) {
			goto refuse;
		}
	}
	++item->entity.dp_refcnt;
	ctx->previous_committed = root->committed_devices;
	root->committed_devices = ctx;
	return 0;
refuse:
	cp_config_gen_verdict_name(
		verdict, CP_CONFIG_GEN_VERDICT_DEVICE, item->type, item->name
	);
	return rc;
}

static void
object_put(
	struct dp_config *dp, struct dp_object *ops, struct cp_object *item
) {
	assert(item->entity.dp_refcnt != 0);
	if (--item->entity.dp_refcnt == 0) {
		if (ops->release_handler != NULL) {
			ops->release_handler(dp, item);
		}
		dp_vmap_release(&item->entity);
	}
}

static int
object_acquire(
	struct dp_config *dp,
	struct config_gen_ectx *root,
	struct object_ectx *ctx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_object *item = ctx->abs_cp_object;
	int rc = -EINVAL;
	if (item->dp_object_idx >= dp->object_count) {
		goto refuse;
	}
	struct dp_object *ops = ADDR_OF(&dp->dp_objects) + item->dp_object_idx;
	if (item->entity.dp_refcnt == 0) {
		rc = dp_vmap_mount(dp, &item->entity);
		if (rc != 0) {
			goto refuse;
		}
		if (ops->commit_handler != NULL) {
			rc = ops->commit_handler(dp, item);
			if (rc != 0) {
				dp_vmap_release(&item->entity);
				goto refuse;
			}
		}
	}
	++item->entity.dp_refcnt;
	if (ops->commit_ectx_handler != NULL) {
		rc = ops->commit_ectx_handler(ctx, item);
		if (rc != 0) {
			object_put(dp, ops, item);
			goto refuse;
		}
	}
	ctx->previous_committed = root->committed_objects;
	root->committed_objects = ctx;
	return 0;
refuse:
	cp_config_gen_verdict_name(
		verdict, CP_CONFIG_GEN_VERDICT_OBJECT, item->type, item->name
	);
	return rc;
}

// The three lists also describe the exact prefix to unwind on refusal.
void
config_gen_ectx_release(struct dp_config *dp, struct config_gen_ectx *root) {

	while (root->committed_modules != NULL) {
		struct module_ectx *ctx = root->committed_modules;
		root->committed_modules = ctx->previous_committed;
		struct cp_module *item = ctx->abs_cp_module;
		struct dp_module *ops =
			ADDR_OF(&dp->dp_modules) + item->dp_module_idx;
		if (ops->release_ectx_handler != NULL) {
			ops->release_ectx_handler(ctx, item);
		}
		module_put(dp, ops, item);
	}

	while (root->committed_devices != NULL) {
		struct device_ectx *ctx = root->committed_devices;
		root->committed_devices = ctx->previous_committed;
		struct cp_device *item = ctx->abs_cp_device;
		device_put(item);
	}

	while (root->committed_objects != NULL) {
		struct object_ectx *ctx = root->committed_objects;
		root->committed_objects = ctx->previous_committed;
		struct cp_object *item = ctx->abs_cp_object;
		struct dp_object *ops =
			ADDR_OF(&dp->dp_objects) + item->dp_object_idx;
		if (ops->release_ectx_handler != NULL) {
			ops->release_ectx_handler(ctx, item);
		}
		object_put(dp, ops, item);
	}
}

// Derives a module context's absolute addresses and fills its private
// per-context buffer through the module type's registered hook.
//
// Returns 0, or the negative errno of the hook's refusal, which names the
// module in the verdict.
static int
module_ectx_resolve_absolutes(
	struct module_ectx *module_ectx, struct cp_config_gen_verdict *verdict
) {
	struct cp_module *cp_module = ADDR_OF(&module_ectx->cp_module);
	struct counter_storage *counter_storage =
		ADDR_OF(&module_ectx->counter_storage);

	module_ectx->abs_cp_module = cp_module;

	module_ectx->rx_counter = counter_get_value_handle(
		cp_module->rx_counter_id, counter_storage
	);
	module_ectx->tx_counter = counter_get_value_handle(
		cp_module->tx_counter_id, counter_storage
	);
	module_ectx->drop_counter = counter_get_value_handle(
		cp_module->drop_counter_id, counter_storage
	);
	module_ectx->reschedule_counter = counter_get_value_handle(
		cp_module->reschedule_counter_id, counter_storage
	);

	struct module_device_target *device_targets =
		ADDR_OF(&module_ectx->device_targets);
	module_ectx->abs_device_targets = device_targets;
	if (device_targets != NULL) {
		for (uint64_t idx = 0; idx < module_ectx->device_target_count;
		     ++idx) {
			device_targets[idx].abs_input_entry =
				ADDR_OF(&device_targets[idx].input_entry);
			device_targets[idx].abs_output_entry =
				ADDR_OF(&device_targets[idx].output_entry);
		}
	}

	module_ectx->abs_counter_storage =
		ADDR_OF(&module_ectx->counter_storage);
	module_ectx->abs_config_gen_ectx =
		ADDR_OF(&module_ectx->config_gen_ectx);

	struct counter_storage **abs_runtime =
		ADDR_OF(&module_ectx->abs_runtime_counter_storages);
	module_ectx->abs_runtime_counter_storages_base = abs_runtime;
	if (abs_runtime != NULL) {
		struct counter_storage **runtime =
			ADDR_OF(&module_ectx->runtime_counter_storages);
		for (uint64_t idx = 0;
		     idx < module_ectx->runtime_counter_storage_count;
		     ++idx) {
			abs_runtime[idx] = ADDR_OF(runtime + idx);
		}
	}

	struct module_object_link_ectx *object_links =
		ADDR_OF(&module_ectx->object_links);
	module_ectx->abs_object_links = object_links;
	for (uint64_t idx = 0; idx < module_ectx->object_link_count; ++idx) {
		object_links[idx].abs_object_ectx =
			ADDR_OF(&object_links[idx].object_ectx);
		object_links[idx].abs_counter_storage =
			ADDR_OF(&object_links[idx].counter_storage);
	}

	module_ectx->abs_module_prepared =
		ADDR_OF(&module_ectx->module_prepared);
	return module_acquire(
		module_ectx_dp_config(module_ectx),
		module_ectx->abs_config_gen_ectx,
		module_ectx,
		verdict
	);
}

// Derive an object context's absolute addresses and fill its private
// per-context buffer through the object type's registered hook, the
// object twin of the module pass above.
//
// The dataplane config is reached through the owning generation instead
// of a back reference: unlike a module context, an object context is
// never dereferenced from the packet hot path to find its config. Returns
// 0, or the negative errno of the hook's refusal, which names the object
// in the verdict.
static int
object_ectx_resolve_absolutes(
	struct dp_config *dp,
	struct object_ectx *object_ectx,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_object *cp_object = ADDR_OF(&object_ectx->cp_object);
	object_ectx->abs_cp_object = cp_object;
	object_ectx->abs_counter_storage =
		ADDR_OF(&object_ectx->counter_storage);

	object_ectx->abs_object_prepared =
		ADDR_OF(&object_ectx->object_prepared);
	return object_acquire(dp, config_gen_ectx, object_ectx, verdict);
}

static int
chain_ectx_resolve_absolutes(
	struct chain_ectx *chain_ectx,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
) {
	// Finished chain drop lists bypass the per-stage merges and land
	// directly in the final drop list of this worker's round.
	chain_ectx->abs_drop_sink = &config_gen_ectx->packet_front.drop;

	// The array of absolute addresses is the allocated one, or the
	// single pointer a chain of one module keeps in its context: a walk
	// over the modules by index reads the same either way.
	struct module_ectx **module_slots = chain_ectx_module_slots(chain_ectx);
	if (chain_ectx->length == 1) {
		chain_ectx->abs_modules = &chain_ectx->abs_module;
	} else {
		chain_ectx->abs_modules = ADDR_OF(&chain_ectx->modules);
	}
	for (uint64_t idx = 0; idx < chain_ectx->length; ++idx) {
		chain_ectx->abs_modules[idx] = ADDR_OF(module_slots + idx);
		int rc = module_ectx_resolve_absolutes(
			chain_ectx->abs_modules[idx], verdict
		);
		if (rc != 0) {
			return rc;
		}
	}
	return 0;
}

// Returns what the build divided the weights of a selection map by.
//
// The map's own size gives it, so the recode of a map writes as many
// entries as the build allocated. A map without entries has no positive
// weight, and any divisor leaves it empty.
static inline uint64_t
selection_map_divisor(uint64_t weight_sum, uint64_t map_size) {
	return map_size != 0 ? weight_sum / map_size : 1;
}

static int
function_ectx_resolve_absolutes(
	struct function_ectx *function_ectx,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_function *cp_function = ADDR_OF(&function_ectx->cp_function);
	struct counter_storage *counter_storage =
		ADDR_OF(&function_ectx->counter_storage);

	function_ectx->abs_counter_packet_in = counter_get_value_handle(
		cp_function->counter_packet_in, counter_storage
	);
	function_ectx->abs_counter_packet_out = counter_get_value_handle(
		cp_function->counter_packet_out, counter_storage
	);
	function_ectx->abs_counter_packet_drop = counter_get_value_handle(
		cp_function->counter_packet_drop, counter_storage
	);

	// The array of absolute addresses is the allocated one, or the
	// single pointer a function of one chain keeps in its context: a
	// walk over the chains by index reads the same either way.
	struct chain_ectx **chain_slots =
		function_ectx_chain_slots(function_ectx);
	if (function_ectx->chain_count == 1) {
		function_ectx->abs_chains = &function_ectx->abs_chain;
	} else {
		function_ectx->abs_chains = ADDR_OF(&function_ectx->chains);
	}
	for (uint64_t idx = 0; idx < function_ectx->chain_count; ++idx) {
		function_ectx->abs_chains[idx] = ADDR_OF(chain_slots + idx);
		int rc = chain_ectx_resolve_absolutes(
			function_ectx->abs_chains[idx], config_gen_ectx, verdict
		);
		if (rc != 0) {
			return rc;
		}
	}

	// Recode the chain map to absolute addresses in place.
	//
	// The recode re-derives the runs from the relative chain addresses,
	// the controlplane weights and the map's size, in the order creation
	// used, so a repeated pass never transforms an already-absolute
	// entry.
	uint64_t weight_sum = 0;
	for (uint64_t idx = 0; idx < function_ectx->chain_count; ++idx) {
		weight_sum += cp_function->chains[idx].weight;
	}
	uint64_t divisor = selection_map_divisor(
		weight_sum, function_ectx->chain_map_size
	);
	uint64_t pos = 0;
	for (uint64_t idx = 0; idx < function_ectx->chain_count; ++idx) {
		uint64_t run = cp_function->chains[idx].weight / divisor;
		for (uint64_t run_idx = 0; run_idx < run; ++run_idx) {
			function_ectx->chain_map[pos] =
				ADDR_OF(chain_slots + idx);
			++pos;
		}
	}
	return 0;
}

static int
pipeline_ectx_resolve_absolutes(
	struct pipeline_ectx *pipeline_ectx,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_pipeline *cp_pipeline = ADDR_OF(&pipeline_ectx->cp_pipeline);
	struct counter_storage *counter_storage =
		ADDR_OF(&pipeline_ectx->counter_storage);

	pipeline_ectx->abs_counter_packet_in = counter_get_value_handle(
		cp_pipeline->counter_packet_in, counter_storage
	);
	pipeline_ectx->abs_counter_packet_out = counter_get_value_handle(
		cp_pipeline->counter_packet_out, counter_storage
	);

	// The array of absolute addresses is the allocated one, or the
	// single pointer a pipeline of one function keeps in its context: a
	// walk over the functions by index reads the same either way.
	struct function_ectx **function_slots =
		pipeline_ectx_function_slots(pipeline_ectx);
	if (pipeline_ectx->length == 1) {
		pipeline_ectx->abs_functions = &pipeline_ectx->abs_function;
	} else {
		pipeline_ectx->abs_functions =
			ADDR_OF(&pipeline_ectx->functions);
	}
	for (uint64_t idx = 0; idx < pipeline_ectx->length; ++idx) {
		pipeline_ectx->abs_functions[idx] =
			ADDR_OF(function_slots + idx);
		int rc = function_ectx_resolve_absolutes(
			pipeline_ectx->abs_functions[idx],
			config_gen_ectx,
			verdict
		);
		if (rc != 0) {
			return rc;
		}
	}
	return 0;
}

_Static_assert(
	DEVICE_ENTRY_CALLS_MAX <= 16,
	"a device entry marks the ends of its functions in 16 bits"
);

// Prepares the calls of an entry every batch takes the same way through.
//
// The contexts below the entry must hold their absolute addresses. A
// repeated pass writes the same calls again.
static void
device_entry_ectx_prepare_calls(struct device_entry_ectx *entry_ectx) {
	entry_ectx->call_ends = 0;
	if (entry_ectx->pipeline_count != 1 ||
	    entry_ectx->pipeline_map_size == 0) {
		return;
	}

	struct pipeline_ectx *pipeline_ectx = entry_ectx->abs_pipeline;
	uint64_t count = 0;
	uint16_t ends = 0;
	for (uint64_t idx = 0; idx < pipeline_ectx->length; ++idx) {
		struct function_ectx *function_ectx =
			pipeline_ectx->abs_functions[idx];
		struct chain_ectx *chain_ectx = function_ectx->abs_chain;
		if (function_ectx->chain_count != 1 ||
		    function_ectx->chain_map_size == 0 ||
		    chain_ectx->length == 0 ||
		    chain_ectx->length > DEVICE_ENTRY_CALLS_MAX - count) {
			return;
		}
		for (uint64_t pos = 0; pos < chain_ectx->length; ++pos) {
			entry_ectx->calls[count++].abs_module_ectx =
				chain_ectx->abs_modules[pos];
		}
		ends |= (uint16_t)(1u << (count - 1));
	}
	entry_ectx->call_ends = ends;
}

static int
device_entry_ectx_resolve_absolutes(
	struct device_entry_ectx *entry_ectx,
	struct cp_device_entry *cp_device_entry,
	struct counter_storage *counter_storage,
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
) {
	// The other five stand behind the first on one page, two values
	// apart: the control plane keeps them so and refused the device
	// otherwise.
	entry_ectx->counter_packet = counter_get_value_handle(
		cp_device_entry->counter_packet_rx, counter_storage
	);

	// The array of absolute addresses is the allocated one, or the
	// single pointer an entry of one pipeline keeps in its context: a
	// walk over the pipelines by index reads the same either way.
	struct pipeline_ectx **pipeline_slots =
		device_entry_ectx_pipeline_slots(entry_ectx);
	if (entry_ectx->pipeline_count == 1) {
		entry_ectx->abs_pipelines = &entry_ectx->abs_pipeline;
	} else {
		entry_ectx->abs_pipelines = ADDR_OF(&entry_ectx->pipelines);
	}
	for (uint64_t idx = 0; idx < entry_ectx->pipeline_count; ++idx) {
		entry_ectx->abs_pipelines[idx] = ADDR_OF(pipeline_slots + idx);
		int rc = pipeline_ectx_resolve_absolutes(
			entry_ectx->abs_pipelines[idx], config_gen_ectx, verdict
		);
		if (rc != 0) {
			return rc;
		}
	}

	// Recode the pipeline map to absolute addresses in place.
	//
	// The recode re-derives the runs from the relative pipeline
	// addresses, the controlplane weights and the map's size, in the
	// order creation used, so a repeated pass never transforms an
	// already-absolute entry.
	uint64_t weight_sum = 0;
	for (uint64_t idx = 0; idx < entry_ectx->pipeline_count; ++idx) {
		weight_sum += cp_device_entry->pipelines[idx].weight;
	}
	uint64_t divisor = selection_map_divisor(
		weight_sum, entry_ectx->pipeline_map_size
	);
	uint64_t pos = 0;
	for (uint64_t idx = 0; idx < entry_ectx->pipeline_count; ++idx) {
		uint64_t run = cp_device_entry->pipelines[idx].weight / divisor;
		for (uint64_t run_idx = 0; run_idx < run; ++run_idx) {
			entry_ectx->pipeline_map[pos] =
				ADDR_OF(pipeline_slots + idx);
			++pos;
		}
	}
	device_entry_ectx_prepare_calls(entry_ectx);
	return 0;
}

int
config_gen_ectx_prepare(
	struct config_gen_ectx *config_gen_ectx,
	struct cp_config_gen_verdict *verdict
) {
	struct cp_config_gen *gen = ADDR_OF(&config_gen_ectx->cp_config_gen);
	config_gen_ectx->committed_modules = NULL;
	config_gen_ectx->committed_devices = NULL;
	config_gen_ectx->committed_objects = NULL;
	if (gen == NULL || ADDR_OF(&gen->dp_config) == NULL) {
		return -EINVAL;
	}
	struct dp_config *dp = ADDR_OF(&gen->dp_config);
	struct object_ectx **objects = ADDR_OF(&config_gen_ectx->objects);
	for (uint64_t idx = 0; idx < config_gen_ectx->object_count; ++idx) {
		struct object_ectx *object_ectx = ADDR_OF(objects + idx);
		if (object_ectx == NULL) {
			continue;
		}
		int rc = object_ectx_resolve_absolutes(
			dp, object_ectx, config_gen_ectx, verdict
		);
		if (rc != 0) {
			return rc;
		}
	}

	struct device_ectx **device_ptrs =
		ADDR_OF(&config_gen_ectx->device_ptrs);
	config_gen_ectx->abs_egress_backing =
		ADDR_OF(&config_gen_ectx->egress_backing);
	config_gen_ectx->abs_tx_buckets = ADDR_OF(&config_gen_ectx->tx_buckets);
	config_gen_ectx->abs_backing_registry =
		ADDR_OF(&config_gen_ectx->backing_registry);
	for (uint64_t idx = 0; idx < config_gen_ectx->device_count; ++idx) {
		config_gen_ectx->devices[idx] = ADDR_OF(device_ptrs + idx);
		struct device_ectx *device_ectx = config_gen_ectx->devices[idx];
		if (device_ectx == NULL) {
			continue;
		}

		struct cp_device *cp_device = ADDR_OF(&device_ectx->cp_device);
		device_ectx->abs_cp_device = cp_device;

		device_ectx->abs_input_pipelines =
			ADDR_OF(&device_ectx->input_pipelines);
		device_ectx->abs_output_pipelines =
			ADDR_OF(&device_ectx->output_pipelines);
		int rc = device_acquire(
			dp, config_gen_ectx, device_ectx, verdict
		);
		if (rc != 0) {
			return rc;
		}
	}
	// A module can target a device later in the table.
	for (uint64_t idx = 0; idx < config_gen_ectx->device_count; ++idx) {
		struct device_ectx *device_ectx = config_gen_ectx->devices[idx];
		if (device_ectx == NULL) {
			continue;
		}
		struct cp_device *cp_device = device_ectx->abs_cp_device;
		struct counter_storage *counter_storage =
			ADDR_OF(&device_ectx->counter_storage);

		struct device_entry_ectx *input =
			ADDR_OF(&device_ectx->input_pipelines);
		if (input != NULL) {
			int rc = device_entry_ectx_resolve_absolutes(
				input,
				ADDR_OF(&cp_device->input_pipelines),
				counter_storage,
				config_gen_ectx,
				verdict
			);
			if (rc != 0) {
				return rc;
			}
		}

		struct device_entry_ectx *output =
			ADDR_OF(&device_ectx->output_pipelines);
		if (output != NULL) {
			int rc = device_entry_ectx_resolve_absolutes(
				output,
				ADDR_OF(&cp_device->output_pipelines),
				counter_storage,
				config_gen_ectx,
				verdict
			);
			if (rc != 0) {
				return rc;
			}
		}
	}
	return 0;
}
