#include "zone.h"

#include <errno.h>
#include <inttypes.h>
#include <sched.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#include "common/cpu_pause.h"

#include "lib/controlplane/config/econtext.h"

#include "cp_device.h"
#include "cp_function.h"
#include "cp_module.h"
#include "cp_object.h"
#include "cp_pipeline.h"

#include "lib/dataplane/config/zone.h"

#include "lib/controlplane/config/reclaim.h"

__thread struct cp_config *cp_config_locked_by_thread = NULL;

bool
cp_config_try_lock(struct cp_config *cp_config) {
	// A thread locks at most one configuration at a time; acquiring a
	// second one, or the same one again, is a discipline violation.
	assert(cp_config_locked_by_thread == NULL);

	pid_t pid = getpid();
	pid_t zero = 0;
	if (__atomic_compare_exchange_n(
		    &cp_config->config_lock,
		    &zero,
		    pid,
		    false,
		    __ATOMIC_ACQUIRE,
		    __ATOMIC_RELAXED
	    )) {
		cp_config_locked_by_thread = cp_config;
		return true;
	}

	return false;
}

void
cp_config_lock(struct cp_config *cp_config) {
	// A thread locks at most one configuration at a time; acquiring a
	// second one, or the same one again, is a discipline violation.
	assert(cp_config_locked_by_thread == NULL);

	pid_t pid = getpid();
	int spins = 0;
	for (;;) {
		pid_t zero = 0;
		if (__atomic_compare_exchange_n(
			    &cp_config->config_lock,
			    &zero,
			    pid,
			    false,
			    __ATOMIC_ACQUIRE,
			    __ATOMIC_RELAXED
		    )) {
			cp_config_locked_by_thread = cp_config;
			return;
		}

		while (__atomic_load_n(
			       &cp_config->config_lock, __ATOMIC_RELAXED
		       ) != 0) {
			cpu_pause();
			if (++spins >= 1024) {
				sched_yield();
				spins = 0;
			}
		}
	}
}

void
cp_config_unlock(struct cp_config *cp_config) {
	// Abort in debug builds when the calling thread does not own the
	// acquisition: releasing on another thread's behalf would leave
	// that thread's record stale, letting a later unlocked mutation
	// pass the debug assert.
	assert(cp_config_locked_by_thread == cp_config);

	pid_t pid = getpid();
	pid_t zero = 0;
	__atomic_compare_exchange_n(
		&cp_config->config_lock,
		&pid,
		zero,
		false,
		__ATOMIC_RELEASE,
		__ATOMIC_RELAXED
	);
	cp_config_locked_by_thread = NULL;
}

static inline void
cp_config_gen_free(
	struct cp_config *cp_config, struct cp_config_gen *config_gen
);

static inline struct cp_config_gen *
cp_config_gen_new_from(
	struct cp_config *cp_config,
	struct cp_config_gen *old_config_gen,
	yanet_error **err
) {
	cp_config_assert_locked(cp_config);

	if (old_config_gen->gen == UINT64_MAX &&
	    old_config_gen->counter_epochs_exhausted == UINT64_MAX) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_RESOURCE_EXHAUSTED,
			"publication number exhausted"
		);
		return NULL;
	}

	struct cp_config_gen *new_config_gen =
		(struct cp_config_gen *)memory_balloc(
			&cp_config->memory_context, sizeof(struct cp_config_gen)
		);
	if (new_config_gen == NULL) {
		yanet_error_add(
			err,
			"failed to allocate memory for new config generation"
		);
		return NULL;
	}

	// Zero the struct so every registry starts in a fini-safe state, which
	// lets the error path reclaim any partially copied registries. The
	// allocator recycles freed blocks with stale content, so untracked
	// fields would otherwise hold garbage offset pointers.
	memset(new_config_gen, 0, sizeof(*new_config_gen));

	new_config_gen->gen = old_config_gen->gen + 1;
	new_config_gen->counter_epochs_exhausted =
		old_config_gen->counter_epochs_exhausted +
		(new_config_gen->gen == 0);
	new_config_gen->config_gen_ectx_count = 0;
	new_config_gen->config_gen_ectxs = NULL;
	// Starts pinned by its own eventual current-published status, the
	// same pin the publish later spends rather than adds to. Only one
	// writer builds at a time, so the plain store needs no ordering.
	new_config_gen->refcnt = 1;

	SET_OFFSET_OF(
		&new_config_gen->dp_config, ADDR_OF(&old_config_gen->dp_config)
	);
	SET_OFFSET_OF(
		&new_config_gen->cp_config, ADDR_OF(&old_config_gen->cp_config)
	);

	if (cp_module_registry_copy(
		    &cp_config->memory_context,
		    &new_config_gen->module_registry,
		    &old_config_gen->module_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to copy module registry");
		goto error;
	}

	if (cp_function_registry_copy(
		    &cp_config->memory_context,
		    &new_config_gen->function_registry,
		    &old_config_gen->function_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to copy function registry");
		goto error;
	}

	if (cp_pipeline_registry_copy(
		    &cp_config->memory_context,
		    &new_config_gen->pipeline_registry,
		    &old_config_gen->pipeline_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to copy pipeline registry");
		goto error;
	}

	if (cp_device_registry_copy(
		    &cp_config->memory_context,
		    &new_config_gen->device_registry,
		    &old_config_gen->device_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to copy device registry");
		goto error;
	}

	if (cp_object_registry_copy(
		    &cp_config->memory_context,
		    &new_config_gen->object_registry,
		    &old_config_gen->object_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to copy object registry");
		goto error;
	}

	return new_config_gen;

error:
	cp_config_gen_free(cp_config, new_config_gen);
	return NULL;
}

static inline void
cp_config_gen_free(
	struct cp_config *cp_config, struct cp_config_gen *config_gen
) {
	// Free per-worker ectx first, as their internals reference
	// module configs, chains, functions and pipelines
	struct config_gen_ectx **config_gen_ectxs =
		ADDR_OF(&config_gen->config_gen_ectxs);
	if (config_gen_ectxs != NULL) {
		for (uint64_t idx = 0; idx < config_gen->config_gen_ectx_count;
		     ++idx) {
			struct config_gen_ectx *config_gen_ectx =
				ADDR_OF(config_gen_ectxs + idx);
			if (config_gen_ectx != NULL) {
				config_gen_ectx_free(
					config_gen, config_gen_ectx
				);
			}
		}
		memory_bfree(
			&cp_config->ectx_memory_context,
			config_gen_ectxs,
			sizeof(struct config_gen_ectx *) *
				config_gen->config_gen_ectx_count
		);
	}

	// Then, free registries of module configs, chains,
	// functions and pipelines
	cp_module_registry_fini(&config_gen->module_registry);
	cp_function_registry_fini(&config_gen->function_registry);
	cp_pipeline_registry_fini(&config_gen->pipeline_registry);
	cp_device_registry_fini(&config_gen->device_registry);
	cp_object_registry_fini(&config_gen->object_registry);

	memory_bfree(
		&cp_config->memory_context,
		config_gen,
		sizeof(struct cp_config_gen)
	);
}

void
cp_config_gen_release(
	struct cp_config *cp_config, struct cp_config_gen *config_gen
) {
	// The release that observes the count reach zero is the sole owner
	// of the teardown: every earlier holder's walk is ordered before its
	// own decrement by the acquire-release exchange, and no new holder
	// can appear — a retired generation is no longer published, and
	// pinning goes through the publication lock.
	uint64_t remaining =
		__atomic_sub_fetch(&config_gen->refcnt, 1, __ATOMIC_ACQ_REL);
	if (remaining != 0) {
		return;
	}

	cp_config_gen_free(cp_config, config_gen);

	// The teardown may have left a superseded agent unreferenced, and
	// this release is the last event guaranteed to observe it, so the
	// release reclaims it itself rather than leaving the reclamation
	// to a later mutation. A thread already holding the configuration
	// lock is an install, whose update path sweeps before releasing
	// it.
	cp_config_reclaim_unused_agents(cp_config);
}

// Reports the dataplane's refusal of a proposed generation as the
// generation's verdict describes it.
static void
cp_config_gen_report_refusal(
	const struct cp_config_gen *config_gen, int rc, yanet_error **err
) {
	const struct cp_config_gen_verdict *verdict = &config_gen->verdict;
	if (verdict->kind == CP_CONFIG_GEN_VERDICT_GENERATION) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_FAILED_PRECONDITION,
			"dataplane refused generation %" PRIu64 ": %s",
			config_gen->gen,
			strerror(-rc)
		);
		return;
	}
	// A refusal before any worker's preparation names no worker.
	char worker[32] = "";
	if (verdict->worker >= 0) {
		snprintf(
			worker,
			sizeof(worker),
			" on worker %" PRId64,
			verdict->worker
		);
	}
	yanet_error_add_kind(
		err,
		YANET_ERROR_FAILED_PRECONDITION,
		"dataplane refused generation %" PRIu64
		": %s '%.*s:%.*s'%s: %s",
		config_gen->gen,
		verdict->kind == CP_CONFIG_GEN_VERDICT_MODULE	? "module"
		: verdict->kind == CP_CONFIG_GEN_VERDICT_DEVICE ? "device"
								: "object",
		(int)sizeof(verdict->type),
		verdict->type,
		(int)sizeof(verdict->name),
		verdict->name,
		worker,
		strerror(-rc)
	);
}

// Retire the old generation only after dataplane publication and cleanup.
//
// Failure is reported only by steps that run before publication, the
// dataplane's refusal included, which leaves the configuration in use
// untouched and the generation being installed unobserved by any worker,
// so the caller may reclaim it. Success is reported only once every worker
// has taken the new generation, so the replaced one is executed nowhere
// and its publication pin may be dropped here — freeing it at once unless
// an unlocked reader still holds a pin, in which case that reader's later
// release frees it. Superseded agents are reclaimed by the sweep below in
// either case.
static inline int
cp_config_gen_install(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	struct cp_config_gen *new_config_gen,
	yanet_error **err
) {
	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);

	uint64_t worker_count = dp_config->worker_count;

	struct config_gen_ectx **new_config_gen_ectxs = config_gen_ectxs_create(
		new_config_gen, old_config_gen, worker_count, err
	);
	if (new_config_gen_ectxs == NULL) {
		return -1;
	}

	SET_OFFSET_OF(&new_config_gen->config_gen_ectxs, new_config_gen_ectxs);
	new_config_gen->config_gen_ectx_count = worker_count;

	int rc = dp_config_propose_gen(dp_config, new_config_gen);
	if (rc != 0) {
		cp_config_gen_report_refusal(new_config_gen, rc, err);
		return -1;
	}

	cp_config_gen_release(cp_config, old_config_gen);
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);

	return 0;
}

/*
 * What the execution contexts of a generation reach: an entry of a device
 * of the generation runs a pipeline, the pipeline runs a function and the
 * function's chains run modules. A delete of an entity nothing reaches
 * removes it from the published generation itself, so the walks below
 * refuse what the contexts' build refuses. The names compare as their
 * fields keep them, as the contexts resolve the names they run.
 */

// The name of the first device of the generation with an entry that runs
// the pipeline of the name, or NULL.
static const char *
config_gen_device_running_pipeline(
	struct cp_config_gen *config_gen, const char *pipeline_name
) {
	char key[CP_PIPELINE_NAME_LEN];
	strtcpy(key, pipeline_name, sizeof(key));

	uint64_t device_count =
		cp_device_registry_capacity(&config_gen->device_registry);
	for (uint64_t device_idx = 0; device_idx < device_count; ++device_idx) {
		struct cp_device *device =
			cp_config_gen_get_device(config_gen, device_idx);
		if (device == NULL) {
			continue;
		}
		struct cp_device_entry *entries[] = {
			ADDR_OF(&device->input_pipelines),
			ADDR_OF(&device->output_pipelines)
		};
		for (size_t entry_idx = 0; entry_idx < 2; ++entry_idx) {
			struct cp_device_entry *entry = entries[entry_idx];
			if (entry == NULL) {
				continue;
			}
			for (uint64_t pipeline_idx = 0;
			     pipeline_idx < entry->pipeline_count;
			     ++pipeline_idx) {
				if (!strncmp(
					    entry->pipelines[pipeline_idx].name,
					    key,
					    CP_PIPELINE_NAME_LEN
				    )) {
					return device->name;
				}
			}
		}
	}
	return NULL;
}

// The name of the first pipeline of the generation that a device runs and
// that runs the function of the name, or NULL.
static const char *
config_gen_pipeline_running_function(
	struct cp_config_gen *config_gen, const char *function_name
) {
	char key[CP_FUNCTION_NAME_LEN];
	strtcpy(key, function_name, sizeof(key));

	uint64_t device_count =
		cp_device_registry_capacity(&config_gen->device_registry);
	for (uint64_t device_idx = 0; device_idx < device_count; ++device_idx) {
		struct cp_device *device =
			cp_config_gen_get_device(config_gen, device_idx);
		if (device == NULL) {
			continue;
		}
		struct cp_device_entry *entries[] = {
			ADDR_OF(&device->input_pipelines),
			ADDR_OF(&device->output_pipelines)
		};
		for (size_t entry_idx = 0; entry_idx < 2; ++entry_idx) {
			struct cp_device_entry *entry = entries[entry_idx];
			if (entry == NULL) {
				continue;
			}
			for (uint64_t pipeline_idx = 0;
			     pipeline_idx < entry->pipeline_count;
			     ++pipeline_idx) {
				struct cp_pipeline *pipeline =
					cp_config_gen_lookup_pipeline(
						config_gen,
						entry->pipelines[pipeline_idx]
							.name
					);
				if (pipeline == NULL) {
					continue;
				}
				for (uint64_t function_idx = 0;
				     function_idx < pipeline->length;
				     ++function_idx) {
					if (!strncmp(
						    pipeline->functions
							    [function_idx]
								    .name,
						    key,
						    CP_FUNCTION_NAME_LEN
					    )) {
						return pipeline->name;
					}
				}
			}
		}
	}
	return NULL;
}

// Where a generation runs a module: the chain reaching it with the names
// of its function and its pipeline.
struct config_gen_module_site {
	struct cp_chain *chain;
	const char *function;
	const char *pipeline;
};

// The first place a device of the generation runs the module of the type
// and name through, or the all-zero site: an entry of the device runs
// the pipeline, the pipeline runs the function and the function's chain
// runs the module.
static struct config_gen_module_site
config_gen_chain_running_module(
	struct cp_config_gen *config_gen,
	const char *module_type,
	const char *module_name
) {
	char type_key[CP_MODULE_TYPE_LEN];
	strtcpy(type_key, module_type, sizeof(type_key));
	char name_key[CP_MODULE_NAME_LEN];
	strtcpy(name_key, module_name, sizeof(name_key));

	uint64_t device_count =
		cp_device_registry_capacity(&config_gen->device_registry);
	for (uint64_t device_idx = 0; device_idx < device_count; ++device_idx) {
		struct cp_device *device =
			cp_config_gen_get_device(config_gen, device_idx);
		if (device == NULL) {
			continue;
		}
		struct cp_device_entry *entries[] = {
			ADDR_OF(&device->input_pipelines),
			ADDR_OF(&device->output_pipelines)
		};
		for (size_t entry_idx = 0; entry_idx < 2; ++entry_idx) {
			struct cp_device_entry *entry = entries[entry_idx];
			if (entry == NULL) {
				continue;
			}
			for (uint64_t pipeline_idx = 0;
			     pipeline_idx < entry->pipeline_count;
			     ++pipeline_idx) {
				struct cp_pipeline *pipeline =
					cp_config_gen_lookup_pipeline(
						config_gen,
						entry->pipelines[pipeline_idx]
							.name
					);
				if (pipeline == NULL) {
					continue;
				}
				for (uint64_t function_idx = 0;
				     function_idx < pipeline->length;
				     ++function_idx) {
					struct cp_function *function =
						cp_config_gen_lookup_function(
							config_gen,
							pipeline->functions
								[function_idx]
									.name
						);
					if (function == NULL) {
						continue;
					}
					for (uint64_t chain_idx = 0;
					     chain_idx < function->chain_count;
					     ++chain_idx) {
						struct cp_chain *chain = ADDR_OF(
							&function->chains
								 [chain_idx]
									 .cp_chain
						);
						for (uint64_t module_idx = 0;
						     module_idx < chain->length;
						     ++module_idx) {
							if (!strncmp(
								    chain->modules[module_idx]
									    .type,
								    type_key,
								    CP_MODULE_TYPE_LEN
							    ) &&
							    !strncmp(
								    chain->modules[module_idx]
									    .name,
								    name_key,
								    CP_MODULE_NAME_LEN
							    )) {
								return (struct
									config_gen_module_site
								){
									.chain =
										chain,
									.function =
										function->name,
									.pipeline =
										pipeline->name,
								};
							}
						}
					}
				}
			}
		}
	}
	return (struct config_gen_module_site){0};
}

int
cp_config_delete_module(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *module_type,
	const char *module_name,
	yanet_error **err
) {
	cp_config_lock(cp_config);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);

	struct cp_module *module = cp_config_gen_lookup_module(
		old_config_gen, module_type, module_name
	);
	if (module == NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_NOT_FOUND,
			"module '%s:%s' not found",
			module_type,
			module_name
		);
		goto error_unlock;
	}

	struct config_gen_module_site site = config_gen_chain_running_module(
		old_config_gen, module_type, module_name
	);
	if (site.chain != NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_FAILED_PRECONDITION,
			"module '%s:%s' not found in chain '%s' of function "
			"'%s' in pipeline '%s'",
			module_type,
			module_name,
			site.chain->name,
			site.function,
			site.pipeline
		);
		goto error_unlock;
	}

	// A module no chain runs and that links no object leaves the workers'
	// contexts exact: its own it has none, and the objects of the
	// generation's registry keep the contexts its links would leave
	// behind in the trees of the generation its registry slot leaves,
	// built for whichever module links them, reached or not. Such a
	// linking module, and a reader pinning the generation, publish a
	// generation without it instead. The removal frees nothing: the
	// module stays allocated for its owner to free, which the registry's
	// reference going lets.
	//
	// A reader names the generation and takes its pin under the
	// publication lock, which is held from the observation on: a
	// generation holding only its publication's pin has no reader, and
	// none takes one before the lock is released, into a generation
	// without the module. The count is read acquiring, as a reader drops
	// its pin releasing: the one pin left orders every walk a reader
	// finished before the removal.
	spinlock_lock(&cp_config->gen_lock);
	if (module->object_count == 0 &&
	    __atomic_load_n(&old_config_gen->refcnt, __ATOMIC_ACQUIRE) == 1) {
		if (cp_module_registry_delete(
			    &old_config_gen->module_registry,
			    module_type,
			    module_name
		    )) {
			spinlock_unlock(&cp_config->gen_lock);
			yanet_error_add(
				err,
				"failed to delete module '%s:%s'",
				module_type,
				module_name
			);
			goto error_unlock;
		}
		spinlock_unlock(&cp_config->gen_lock);

		// Every completed hold of the configuration lock sweeps.
		spinlock_lock(&cp_config->agent_lock);
		cp_config_reclaim_unused_agents_locked(cp_config);
		spinlock_unlock(&cp_config->agent_lock);
		cp_config_unlock(cp_config);

		return 0;
	}
	spinlock_unlock(&cp_config->gen_lock);

	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	if (cp_module_registry_delete(
		    &new_config_gen->module_registry, module_type, module_name
	    )) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_NOT_FOUND,
			"failed to delete module '%s:%s' from registry",
			module_type,
			module_name
		);
		goto error_free;
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_assert_locked(cp_config);
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

// Orders pointers to modules by type, then by name.
static int
module_identity_compare(const void *left, const void *right) {
	const struct cp_module *a = *(const struct cp_module *const *)left;
	const struct cp_module *b = *(const struct cp_module *const *)right;
	int cmp = strncmp(a->type, b->type, CP_MODULE_TYPE_LEN);
	return cmp != 0 ? cmp : strncmp(a->name, b->name, CP_MODULE_NAME_LEN);
}

int
cp_config_update_modules(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	uint64_t module_count,
	struct cp_module **cp_modules,
	yanet_error **err
) {
	cp_config_lock(cp_config);

	struct agent **owners = NULL;

	if (module_count > 0) {
		owners =
			(struct agent **)malloc(sizeof(*owners) * module_count);
		if (owners == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate owner holds"
			);
			goto error_unlock;
		}
	}

	// A copy of the modules to sort, so a repeat sits next to its first.
	struct cp_module **sorted = NULL;
	if (module_count > 1) {
		sorted = (struct cp_module **)malloc(
			sizeof(*sorted) * module_count
		);
		if (sorted == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate the repeat check"
			);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
		memcpy(sorted, cp_modules, sizeof(*sorted) * module_count);
	}

	// Refuse modules owned by a superseded agent: creating through a
	// superseded agent would raise a predecessor's loaded count from
	// zero and race the sweep's reclamation, and the superseding attach
	// already ended the owner's lifetime anyway. The owner and its name
	// live in the predecessor's arena, which the sweep may free under
	// the agent lock alone, so the reads take that lock too.
	//
	// Each validated owner also gains a registration hold on the spot:
	// the count gain for a first registration lands only when the
	// upserts run, and without the hold a same-name attach could
	// supersede and sweep the still-zero owner between this validation
	// and that gain, leaving the upserts to touch freed arenas. Every
	// exit of the update drops the holds again.
	spinlock_lock(&cp_config->agent_lock);
	for (uint64_t idx = 0; idx < module_count; ++idx) {
		struct agent *owner = ADDR_OF(&cp_modules[idx]->entity.agent);
		if (owner != NULL && !agent_is_current(cp_config, owner)) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"module '%s:%s' is owned by superseded agent "
				"'%s'",
				cp_modules[idx]->type,
				cp_modules[idx]->name,
				owner->name
			);
			agent_unload_references(owners, idx);
			spinlock_unlock(&cp_config->agent_lock);
			free(sorted);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
		owners[idx] = owner;
		if (owner != NULL) {
			__atomic_add_fetch(
				&owner->loaded_entity_count, 1, __ATOMIC_RELEASE
			);
		}
	}

	// A repeated identity would replace the item this same update just
	// installed, so the second item's counters link from the first without
	// a published generation between the two links. Counter value slots
	// are only reused once the generation that last counted into them has
	// been installed and retired, so the repetition is refused rather
	// than allowed to shorten that grace. The check reads the items
	// under the agent lock for the same reason the owner validation
	// above does.
	if (sorted != NULL) {
		qsort(sorted,
		      module_count,
		      sizeof(*sorted),
		      module_identity_compare);
	}
	for (uint64_t idx = 1; idx < module_count; ++idx) {
		if (!module_identity_compare(&sorted[idx - 1], &sorted[idx])) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"module '%s:%s' appears more than once in one "
				"update",
				sorted[idx]->type,
				sorted[idx]->name
			);
			agent_unload_references(owners, module_count);
			spinlock_unlock(&cp_config->agent_lock);
			free(sorted);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
	}
	spinlock_unlock(&cp_config->agent_lock);
	free(sorted);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);
	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	for (uint64_t idx = 0; idx < module_count; ++idx) {
		struct cp_module *new_cp_module = cp_modules[idx];

		if (cp_module_registry_upsert(
			    &new_config_gen->module_registry,
			    new_cp_module->type,
			    new_cp_module->name,
			    new_cp_module,
			    err
		    )) {
			yanet_error_add(
				err,
				"failed to upsert module '%s:%s' into registry",
				new_cp_module->type,
				new_cp_module->name
			);
			goto error_free;
		}
	}

	// Validate the incoming modules' declared object links against the
	// new generation's object registry before anything is published: a
	// module naming a missing object must fail the whole update, or the
	// later per-worker execution-context build would reject this
	// generation and wedge every subsequent config change. Only the
	// modules of this update are checked; carried-over modules were
	// validated by their own update.
	for (uint64_t idx = 0; idx < module_count; ++idx) {
		struct cp_module *new_cp_module = cp_modules[idx];

		struct cp_module_object *linked_objects =
			ADDR_OF(&new_cp_module->objects);
		for (uint64_t link_idx = 0;
		     link_idx < new_cp_module->object_count;
		     ++link_idx) {
			uint64_t object_idx;
			if (cp_config_gen_lookup_object_index(
				    new_config_gen,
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
					new_cp_module->type,
					new_cp_module->name
				);
				goto error_free;
			}
		}
	}

	// The holds outlive the upserts' own gains but not the install:
	// a displaced owner whose hold was the last reference drains here,
	// and the install's sweep reclaims it at once instead of leaving
	// the reclamation to an unrelated later mutation.
	agent_unload_references(owners, module_count);
	free(owners);
	owners = NULL;

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	if (owners != NULL) {
		agent_unload_references(owners, module_count);
		free(owners);
	}
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

/*
 * The routine updates functions configuration.
 */
int
cp_config_update_functions(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	uint64_t function_count,
	struct cp_function_config **cp_function_configs,
	yanet_error **err
) {
	cp_config_lock(cp_config);

	// A repeated identity would link the second function's chain counters
	// from the first without a published generation between the two
	// links, which counter value slot reuse cannot allow; see the module
	// update path.
	for (uint64_t idx = 0; idx < function_count; ++idx) {
		for (uint64_t prev = 0; prev < idx; ++prev) {
			if (!strncmp(
				    cp_function_configs[idx]->name,
				    cp_function_configs[prev]->name,
				    CP_FUNCTION_NAME_LEN
			    )) {
				yanet_error_add_kind(
					err,
					YANET_ERROR_FAILED_PRECONDITION,
					"function '%s' appears more than once "
					"in "
					"one update",
					cp_function_configs[idx]->name
				);
				goto error_unlock;
			}
		}
	}

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);
	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	for (uint64_t idx = 0; idx < function_count; ++idx) {
		struct cp_function *new_cp_function = cp_function_new(
			&cp_config->memory_context,
			cp_function_configs[idx]->chain_count
		);
		if (new_cp_function == NULL) {
			yanet_error_add(
				err,
				"failed to allocate function '%s'",
				cp_function_configs[idx]->name
			);
			goto error_free;
		}

		if (cp_function_init(
			    new_cp_function,
			    dp_config,
			    new_config_gen,
			    cp_function_configs[idx],
			    err
		    )) {
			cp_function_free(new_cp_function);
			yanet_error_add(
				err,
				"failed to initialize function '%s'",
				cp_function_configs[idx]->name
			);
			goto error_free;
		}

		if (cp_function_registry_upsert(
			    &new_config_gen->function_registry,
			    new_cp_function->name,
			    new_cp_function,
			    err
		    )) {
			yanet_error_add(
				err,
				"failed to upsert function '%s'",
				new_cp_function->name
			);
			cp_function_fini(new_cp_function);
			cp_function_free(new_cp_function);
			goto error_free;
		}
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

int
cp_config_delete_function(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *name,
	yanet_error **err
) {
	cp_config_lock(cp_config);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);

	uint64_t index;
	if (cp_config_gen_lookup_function_index(old_config_gen, name, &index)) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_NOT_FOUND,
			"function '%s' not found",
			name
		);
		goto error_unlock;
	}

	const char *pipeline_name =
		config_gen_pipeline_running_function(old_config_gen, name);
	if (pipeline_name != NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_FAILED_PRECONDITION,
			"function '%s' not found for pipeline '%s'",
			name,
			pipeline_name
		);
		goto error_unlock;
	}

	// A function no device runs — no entry of a device runs a pipeline
	// of the generation that runs it — has no execution context, so the
	// workers run nothing its delete changes. While no reader pins the
	// published generation its registry alone loses the function, and
	// nothing is built: the registry's reference was the function's and
	// its chains' last, and the pipelines that still name it hold names
	// alone.
	//
	// A reader names the generation and takes its pin under the
	// publication lock, which is held from the observation on: a
	// generation holding only its publication's pin has no reader, and
	// none takes one before the lock is released, into a generation
	// without the function. The count is read acquiring, as a reader
	// drops its pin releasing: the one pin left orders every walk a
	// reader finished before the removal.
	spinlock_lock(&cp_config->gen_lock);
	if (__atomic_load_n(&old_config_gen->refcnt, __ATOMIC_ACQUIRE) == 1) {
		if (cp_function_registry_delete(
			    &old_config_gen->function_registry, name
		    )) {
			spinlock_unlock(&cp_config->gen_lock);
			yanet_error_add(
				err, "failed to delete function from registry"
			);
			goto error_unlock;
		}
		spinlock_unlock(&cp_config->gen_lock);

		// Every completed hold of the configuration lock sweeps.
		spinlock_lock(&cp_config->agent_lock);
		cp_config_reclaim_unused_agents_locked(cp_config);
		spinlock_unlock(&cp_config->agent_lock);
		cp_config_unlock(cp_config);

		return 0;
	}
	spinlock_unlock(&cp_config->gen_lock);

	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	if (cp_function_registry_delete(
		    &new_config_gen->function_registry, name
	    )) {
		yanet_error_add(err, "failed to delete function from registry");
		goto error_free;
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

/*
 * The routine updates pipelines configuration.
 */
int
cp_config_update_pipelines(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	uint64_t pipeline_count,
	struct cp_pipeline_config **cp_pipeline_configs,
	yanet_error **err
) {
	cp_config_lock(cp_config);

	// A repeated identity would link the second pipeline's counters from
	// the first without a published generation between the two links,
	// which counter value slot reuse cannot allow; see the module update
	// path.
	for (uint64_t idx = 0; idx < pipeline_count; ++idx) {
		for (uint64_t prev = 0; prev < idx; ++prev) {
			if (!strncmp(
				    cp_pipeline_configs[idx]->name,
				    cp_pipeline_configs[prev]->name,
				    CP_PIPELINE_NAME_LEN
			    )) {
				yanet_error_add_kind(
					err,
					YANET_ERROR_FAILED_PRECONDITION,
					"pipeline '%s' appears more than once "
					"in one update",
					cp_pipeline_configs[idx]->name
				);
				goto error_unlock;
			}
		}
	}

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);
	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);

	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	for (uint64_t idx = 0; idx < pipeline_count; ++idx) {
		struct cp_pipeline *new_cp_pipeline = cp_pipeline_new(
			&cp_config->memory_context,
			cp_pipeline_configs[idx]->length
		);
		if (new_cp_pipeline == NULL) {
			yanet_error_add(
				err,
				"failed to allocate pipeline '%s'",
				cp_pipeline_configs[idx]->name
			);
			goto error_free;
		}

		if (cp_pipeline_init(
			    new_cp_pipeline,
			    new_config_gen,
			    cp_pipeline_configs[idx],
			    err
		    )) {
			cp_pipeline_free(new_cp_pipeline);
			yanet_error_add(
				err,
				"failed to initialize pipeline '%s'",
				cp_pipeline_configs[idx]->name
			);
			goto error_free;
		}

		if (cp_pipeline_registry_upsert(
			    &new_config_gen->pipeline_registry,
			    new_cp_pipeline->name,
			    new_cp_pipeline,
			    err
		    )) {
			yanet_error_add(
				err,
				"failed to upsert pipeline '%s'",
				new_cp_pipeline->name
			);
			cp_pipeline_fini(new_cp_pipeline);
			cp_pipeline_free(new_cp_pipeline);
			goto error_free;
		}
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

int
cp_config_delete_pipeline(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *name,
	yanet_error **err
) {
	cp_config_lock(cp_config);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);

	uint64_t index;
	if (cp_config_gen_lookup_pipeline_index(old_config_gen, name, &index)) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_NOT_FOUND,
			"pipeline '%s' not found",
			name
		);
		goto error_unlock;
	}

	const char *device_name =
		config_gen_device_running_pipeline(old_config_gen, name);
	if (device_name != NULL) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_FAILED_PRECONDITION,
			"pipeline '%s' not found in device entry '%s'",
			name,
			device_name
		);
		goto error_unlock;
	}

	// A pipeline no device runs has no execution context, so the workers
	// run nothing its delete changes. While no reader pins the published
	// generation its registry alone loses the pipeline, and nothing is
	// built. The removal frees the pipeline whose last reference goes,
	// which is the published registry's while no reader pins the
	// generation.
	//
	// A reader names the generation and takes its pin under the
	// publication lock, which is held from the observation on: a
	// generation holding only its publication's pin has no reader, and
	// none takes one before the lock is released, into a generation
	// without the pipeline. The count is read acquiring, as a reader
	// drops its pin releasing: the one pin left orders every walk a
	// reader finished before the removal.
	spinlock_lock(&cp_config->gen_lock);
	if (__atomic_load_n(&old_config_gen->refcnt, __ATOMIC_ACQUIRE) == 1) {
		if (cp_pipeline_registry_delete(
			    &old_config_gen->pipeline_registry, name
		    )) {
			spinlock_unlock(&cp_config->gen_lock);
			yanet_error_add(err, "failed to delete pipeline");
			goto error_unlock;
		}
		spinlock_unlock(&cp_config->gen_lock);

		// Every completed hold of the configuration lock sweeps.
		spinlock_lock(&cp_config->agent_lock);
		cp_config_reclaim_unused_agents_locked(cp_config);
		spinlock_unlock(&cp_config->agent_lock);
		cp_config_unlock(cp_config);

		return 0;
	}
	spinlock_unlock(&cp_config->gen_lock);

	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	if (cp_pipeline_registry_delete(
		    &new_config_gen->pipeline_registry, name
	    )) {
		yanet_error_add(err, "failed to delete pipeline");
		goto error_free;
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

struct cp_module *
cp_config_gen_lookup_module(
	struct cp_config_gen *config_gen, const char *type, const char *name
) {
	return cp_module_registry_lookup(
		&config_gen->module_registry, type, name
	);
}

struct cp_function *
cp_config_gen_lookup_function(
	struct cp_config_gen *config_gen, const char *name
) {
	return cp_function_registry_lookup(
		&config_gen->function_registry, name
	);
}

struct cp_pipeline *
cp_config_gen_lookup_pipeline(
	struct cp_config_gen *config_gen, const char *name
) {
	return cp_pipeline_registry_lookup(
		&config_gen->pipeline_registry, name
	);
}

int
cp_config_gen_lookup_function_index(
	struct cp_config_gen *config_gen, const char *name, uint64_t *index
) {
	return cp_function_registry_lookup_index(
		&config_gen->function_registry, name, index
	);
}

int
cp_config_gen_lookup_pipeline_index(
	struct cp_config_gen *config_gen, const char *name, uint64_t *index
) {
	return cp_pipeline_registry_lookup_index(
		&config_gen->pipeline_registry, name, index
	);
}

struct cp_object *
cp_config_gen_lookup_object(
	struct cp_config_gen *config_gen,
	const char *object_type,
	const char *object_name
) {
	return cp_object_registry_lookup(
		&config_gen->object_registry, object_type, object_name
	);
}

int
cp_config_gen_lookup_object_index(
	struct cp_config_gen *config_gen,
	const char *object_type,
	const char *object_name,
	uint64_t *index
) {
	return cp_object_registry_lookup_index(
		&config_gen->object_registry, object_type, object_name, index
	);
}

int
cp_config_update_devices(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	uint64_t device_count,
	struct cp_device *devices[],
	yanet_error **err
) {
	cp_config_lock(cp_config);

	struct agent **owners = NULL;

	if (device_count > 0) {
		owners =
			(struct agent **)malloc(sizeof(*owners) * device_count);
		if (owners == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate owner holds"
			);
			goto error_unlock;
		}
	}

	// Refuse devices owned by a superseded agent; see the module update
	// path for why creation through a predecessor is refused and why
	// the owner reads take the agent lock.
	//
	// Each validated owner also gains a registration hold on the spot:
	// the count gain for a first registration lands only when the
	// upserts run, and without the hold a same-name attach could
	// supersede and sweep the still-zero owner between this validation
	// and that gain, leaving the upserts to touch freed arenas. Every
	// exit of the update drops the holds again.
	spinlock_lock(&cp_config->agent_lock);
	for (uint64_t idx = 0; idx < device_count; ++idx) {
		struct agent *owner = ADDR_OF(&devices[idx]->entity.agent);
		if (owner != NULL && !agent_is_current(cp_config, owner)) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"device '%s' is owned by superseded agent '%s'",
				devices[idx]->name,
				owner->name
			);
			agent_unload_references(owners, idx);
			spinlock_unlock(&cp_config->agent_lock);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
		owners[idx] = owner;
		if (owner != NULL) {
			__atomic_add_fetch(
				&owner->loaded_entity_count, 1, __ATOMIC_RELEASE
			);
		}
	}

	// A repeated identity would link the second device's counters from
	// the first without a published generation between the two links,
	// which counter value slot reuse cannot allow; the check reads the
	// items under the agent lock for the same reason the owner
	// validation above does.
	for (uint64_t idx = 0; idx < device_count; ++idx) {
		for (uint64_t prev = 0; prev < idx; ++prev) {
			if (!strncmp(
				    devices[idx]->name,
				    devices[prev]->name,
				    CP_DEVICE_NAME_LEN
			    )) {
				yanet_error_add_kind(
					err,
					YANET_ERROR_FAILED_PRECONDITION,
					"device '%s' appears more than once in "
					"one update",
					devices[idx]->name
				);
				agent_unload_references(owners, device_count);
				spinlock_unlock(&cp_config->agent_lock);
				free(owners);
				owners = NULL;
				goto error_unlock;
			}
		}
	}
	spinlock_unlock(&cp_config->agent_lock);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);
	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	for (uint64_t idx = 0; idx < device_count; ++idx) {
		if (cp_device_registry_upsert(
			    &new_config_gen->device_registry,
			    devices[idx]->type,
			    devices[idx]->name,
			    devices[idx],
			    err
		    )) {
			yanet_error_add(
				err,
				"failed to upsert device '%s'",
				devices[idx]->name
			);
			goto error_free;
		}
	}

	// The holds outlive the upserts' own gains but not the install:
	// a displaced owner whose hold was the last reference drains here,
	// and the install's sweep reclaims it at once instead of leaving
	// the reclamation to an unrelated later mutation.
	agent_unload_references(owners, device_count);
	free(owners);
	owners = NULL;

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	if (owners != NULL) {
		agent_unload_references(owners, device_count);
		free(owners);
	}
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

int
cp_config_delete_device(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *name,
	yanet_error **err
) {
	// A topology device is stored under its port's name cut to the device
	// name field, as a delete resolves the name it is given: both are
	// matched cut.
	char key[CP_DEVICE_NAME_LEN];
	strtcpy(key, name, sizeof(key));

	// Reject deletion of predefined topology devices.
	for (uint64_t idx = 0; idx < dp_config->dp_topology.device_count;
	     ++idx) {
		struct dp_port *port =
			&ADDR_OF(&dp_config->dp_topology.devices)[idx];
		char port_name[CP_DEVICE_NAME_LEN];
		strtcpy(port_name, port->device_name, sizeof(port_name));
		if (strncmp(port_name, key, CP_DEVICE_NAME_LEN) == 0) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"device '%s' is a predefined topology device "
				"and cannot be deleted",
				name
			);
			return -1;
		}
	}

	cp_config_lock(cp_config);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);

	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	if (cp_device_registry_delete(&new_config_gen->device_registry, name)) {
		yanet_error_add_kind(
			err,
			YANET_ERROR_NOT_FOUND,
			"device '%s' not found",
			name
		);
		goto error_free;
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

// Orders pointers to objects by type, then by name.
static int
object_identity_compare(const void *left, const void *right) {
	const struct cp_object *a = *(const struct cp_object *const *)left;
	const struct cp_object *b = *(const struct cp_object *const *)right;
	int cmp = strncmp(a->type, b->type, CP_OBJECT_TYPE_LEN);
	return cmp != 0 ? cmp : strncmp(a->name, b->name, CP_OBJECT_NAME_LEN);
}

int
cp_config_update_objects(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	uint64_t object_count,
	struct cp_object *objects[],
	yanet_error **err
) {
	cp_config_lock(cp_config);

	struct agent **owners = NULL;

	if (object_count > 0) {
		owners =
			(struct agent **)malloc(sizeof(*owners) * object_count);
		if (owners == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate owner holds"
			);
			goto error_unlock;
		}
	}

	// A copy of the objects to sort, so a repeat sits next to its first.
	struct cp_object **sorted = NULL;
	if (object_count > 1) {
		sorted = (struct cp_object **)malloc(
			sizeof(*sorted) * object_count
		);
		if (sorted == NULL) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_RESOURCE_EXHAUSTED,
				"failed to allocate the repeat check"
			);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
		memcpy(sorted, objects, sizeof(*sorted) * object_count);
	}

	// Refuse objects owned by a superseded agent; see the module update
	// path for why creation through a predecessor is refused and why
	// the owner reads take the agent lock.
	//
	// Each validated owner also gains a registration hold on the spot:
	// the count gain for a first registration lands only when the
	// upserts run, and without the hold a same-name attach could
	// supersede and sweep the still-zero owner between this validation
	// and that gain, leaving the upserts to touch freed arenas. Every
	// exit of the update drops the holds again.
	spinlock_lock(&cp_config->agent_lock);
	for (uint64_t idx = 0; idx < object_count; ++idx) {
		struct agent *owner = ADDR_OF(&objects[idx]->entity.agent);
		if (owner != NULL && !agent_is_current(cp_config, owner)) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"object '%s:%s' is owned by superseded agent "
				"'%s'",
				objects[idx]->type,
				objects[idx]->name,
				owner->name
			);
			agent_unload_references(owners, idx);
			spinlock_unlock(&cp_config->agent_lock);
			free(sorted);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
		owners[idx] = owner;
		if (owner != NULL) {
			__atomic_add_fetch(
				&owner->loaded_entity_count, 1, __ATOMIC_RELEASE
			);
		}
	}

	// A repeated identity would link the second item's counters from the
	// first without a published generation between the two links, which
	// counter value slot reuse cannot allow; the check reads the items
	// under the agent lock for the same reason the owner validation
	// above does.
	if (sorted != NULL) {
		qsort(sorted,
		      object_count,
		      sizeof(*sorted),
		      object_identity_compare);
	}
	for (uint64_t idx = 1; idx < object_count; ++idx) {
		if (!object_identity_compare(&sorted[idx - 1], &sorted[idx])) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"object '%s:%s' appears more than once in one "
				"update",
				sorted[idx]->type,
				sorted[idx]->name
			);
			agent_unload_references(owners, object_count);
			spinlock_unlock(&cp_config->agent_lock);
			free(sorted);
			free(owners);
			owners = NULL;
			goto error_unlock;
		}
	}
	spinlock_unlock(&cp_config->agent_lock);
	free(sorted);

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);
	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	for (uint64_t idx = 0; idx < object_count; ++idx) {
		if (cp_object_registry_upsert(
			    &new_config_gen->object_registry,
			    objects[idx]->type,
			    objects[idx]->name,
			    objects[idx],
			    err
		    )) {
			yanet_error_add(
				err,
				"failed to upsert object '%s:%s'",
				objects[idx]->type,
				objects[idx]->name
			);
			goto error_free;
		}
	}

	// The holds outlive the upserts' own gains but not the install:
	// a displaced owner whose hold was the last reference drains here,
	// and the install's sweep reclaims it at once instead of leaving
	// the reclamation to an unrelated later mutation.
	agent_unload_references(owners, object_count);
	free(owners);
	owners = NULL;

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	if (owners != NULL) {
		agent_unload_references(owners, object_count);
		free(owners);
	}
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	return -1;
}

int
cp_config_delete_object(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *object_type,
	const char *object_name,
	yanet_error **err
) {
	const char *const object_names[] = {object_name};
	return cp_config_delete_objects(
		dp_config, cp_config, object_type, 1, object_names, err
	);
}

// Orders pointers to object names by the bytes a name field keeps of them.
static int
object_name_compare(const void *left, const void *right) {
	return strncmp(
		*(const char *const *)left,
		*(const char *const *)right,
		CP_OBJECT_NAME_LEN - 1
	);
}

int
cp_config_delete_objects(
	struct dp_config *dp_config,
	struct cp_config *cp_config,
	const char *object_type,
	uint64_t name_count,
	const char *const object_names[],
	yanet_error **err
) {
	if (name_count == 0) {
		return 0;
	}

	// The names sorted as their fields keep them, so a repeat sits next
	// to its first and a link finds its name by a binary search. One name
	// is sorted as it is given, so a single delete allocates nothing.
	const char **copy = NULL;
	const char *const *sorted = object_names;
	if (name_count > 1) {
		copy = calloc(name_count, sizeof(*copy));
		if (copy == NULL) {
			yanet_error_add(
				err, "failed to allocate the deleted names"
			);
			return -1;
		}
		memcpy(copy, object_names, name_count * sizeof(*copy));
		qsort(copy, name_count, sizeof(*copy), object_name_compare);
		sorted = copy;
	}

	cp_config_lock(cp_config);

	for (uint64_t idx = 1; idx < name_count; ++idx) {
		if (!object_name_compare(&sorted[idx - 1], &sorted[idx])) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_FAILED_PRECONDITION,
				"object '%s:%s' appears more than once in one "
				"delete",
				object_type,
				sorted[idx]
			);
			goto error_unlock;
		}
	}

	struct cp_config_gen *old_config_gen = cp_config_current_gen(cp_config);

	for (uint64_t idx = 0; idx < name_count; ++idx) {
		uint64_t index;
		if (cp_config_gen_lookup_object_index(
			    old_config_gen,
			    object_type,
			    object_names[idx],
			    &index
		    )) {
			yanet_error_add_kind(
				err,
				YANET_ERROR_NOT_FOUND,
				"object '%s:%s' not found",
				object_type,
				object_names[idx]
			);
			goto error_unlock;
		}
	}

	// A link stores the type cut to its field, so the scan below matches
	// it cut the same way.
	char type[CP_OBJECT_TYPE_LEN];
	strtcpy(type, object_type, sizeof(type));

	// Refuse to delete an object a module of the published generation
	// still links: with the object gone, the per-worker
	// execution-context build for that module would fail and wedge every
	// subsequent config change. The linking module must be updated or
	// deleted first.
	uint64_t module_count =
		cp_module_registry_size(&old_config_gen->module_registry);
	for (uint64_t idx = 0; idx < module_count; ++idx) {
		struct cp_module *module =
			cp_config_gen_get_module(old_config_gen, idx);
		if (module == NULL) {
			continue;
		}

		struct cp_module_object *linked_objects =
			ADDR_OF(&module->objects);
		for (uint64_t link_idx = 0; link_idx < module->object_count;
		     ++link_idx) {
			if (strncmp(linked_objects[link_idx].type,
				    type,
				    CP_OBJECT_TYPE_LEN)) {
				continue;
			}
			const char *linked = linked_objects[link_idx].name;
			const char *const *found =
				bsearch(&linked,
					sorted,
					name_count,
					sizeof(*sorted),
					object_name_compare);
			if (found != NULL) {
				yanet_error_add_kind(
					err,
					YANET_ERROR_BUSY,
					"object '%s:%s' is linked by module "
					"'%s:%s'",
					object_type,
					*found,
					module->type,
					module->name
				);
				goto error_unlock;
			}
		}
	}

	// An object no module links has no execution context, so the workers
	// run nothing its delete changes. While no reader pins the published
	// generation its registry alone loses the objects, and nothing is
	// built.
	//
	// A reader names the generation and takes its pin under the
	// publication lock, which is held from the observation on: a
	// generation holding only its publication's pin has no reader, and
	// none takes one before the lock is released, into a generation
	// without the objects. The count is read acquiring, as a reader
	// drops its pin releasing: the one pin left orders every walk a
	// reader finished before the removals.
	spinlock_lock(&cp_config->gen_lock);
	if (__atomic_load_n(&old_config_gen->refcnt, __ATOMIC_ACQUIRE) == 1) {
		// A release build's removals allocate and free nothing, as the
		// publication lock's contract asks; a debug build's registry
		// checks alone hold the lock longer. Every name was found
		// above, under this same hold of the configuration lock: none
		// is missing.
		int failed = 0;
		for (uint64_t idx = 0; idx < name_count; ++idx) {
			if (cp_object_registry_delete(
				    &old_config_gen->object_registry,
				    object_type,
				    object_names[idx]
			    )) {
				failed = 1;
				break;
			}
		}
		spinlock_unlock(&cp_config->gen_lock);
		if (failed) {
			yanet_error_add(err, "failed to delete object");
			goto error_unlock;
		}

		// Every completed hold of the configuration lock sweeps.
		spinlock_lock(&cp_config->agent_lock);
		cp_config_reclaim_unused_agents_locked(cp_config);
		spinlock_unlock(&cp_config->agent_lock);
		cp_config_unlock(cp_config);
		free(copy);

		return 0;
	}
	spinlock_unlock(&cp_config->gen_lock);

	struct cp_config_gen *new_config_gen =
		cp_config_gen_new_from(cp_config, old_config_gen, err);
	if (new_config_gen == NULL) {
		goto error_unlock;
	}

	for (uint64_t idx = 0; idx < name_count; ++idx) {
		if (cp_object_registry_delete(
			    &new_config_gen->object_registry,
			    object_type,
			    object_names[idx]
		    )) {
			yanet_error_add(err, "failed to delete object");
			goto error_free;
		}
	}

	if (cp_config_gen_install(dp_config, cp_config, new_config_gen, err)) {
		goto error_free;
	}
	cp_config_unlock(cp_config);
	free(copy);

	return 0;

error_free:
	cp_config_gen_free(cp_config, new_config_gen);
error_unlock:
	// Every completed hold of the configuration lock sweeps, failed
	// builds included.
	spinlock_lock(&cp_config->agent_lock);
	cp_config_reclaim_unused_agents_locked(cp_config);
	spinlock_unlock(&cp_config->agent_lock);
	cp_config_unlock(cp_config);
	free(copy);
	return -1;
}

struct cp_config_gen *
cp_config_gen_new(struct agent *agent, yanet_error **err) {
	struct dp_config *dp_config = ADDR_OF(&agent->dp_config);
	struct cp_config *cp_config = ADDR_OF(&agent->cp_config);
	struct cp_config_gen *cp_config_gen =
		(struct cp_config_gen *)memory_balloc(
			&cp_config->memory_context, sizeof(struct cp_config_gen)
		);

	if (cp_config_gen == NULL) {
		yanet_error_add(
			err, "failed to allocate memory for cp_config_gen"
		);
		return NULL;
	}

	// Zero the struct so every registry starts in a fini-safe state, which
	// lets the error path reclaim any partially initialized registries. The
	// allocator recycles freed blocks with stale content, so untracked
	// fields would otherwise hold garbage offset pointers.
	memset(cp_config_gen, 0, sizeof(*cp_config_gen));

	cp_config_gen->gen = 0;
	cp_config_gen->config_gen_ectx_count = 0;
	cp_config_gen->config_gen_ectxs = NULL;
	SET_OFFSET_OF(
		&cp_config_gen->dp_config, ADDR_OF(&cp_config->dp_config)
	);
	SET_OFFSET_OF(&cp_config_gen->cp_config, cp_config);

	if (cp_module_registry_init(
		    &cp_config->memory_context,
		    cp_config,
		    &cp_config_gen->module_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to init module registry");
		goto error;
	}

	if (cp_function_registry_init(
		    &cp_config->memory_context,
		    cp_config,
		    &cp_config_gen->function_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to init function registry");
		goto error;
	}

	if (cp_pipeline_registry_init(
		    &cp_config->memory_context,
		    cp_config,
		    &cp_config_gen->pipeline_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to init pipeline registry");
		goto error;
	}

	if (cp_device_registry_init(
		    &cp_config->memory_context,
		    cp_config,
		    &cp_config_gen->device_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to init device registry");
		goto error;
	}

	if (cp_object_registry_init(
		    &cp_config->memory_context,
		    cp_config,
		    &cp_config_gen->object_registry,
		    err
	    )) {
		yanet_error_add(err, "failed to init object registry");
		goto error;
	}

	// Create phy devices
	for (uint64_t idx = 0; idx < dp_config->dp_topology.device_count;
	     ++idx) {

		struct cp_device_config device_config;
		memset(&device_config, 0, sizeof(struct cp_device_config));
		strtcpy(device_config.name,
			ADDR_OF(&dp_config->dp_topology.devices)[idx]
				.device_name,
			CP_DEVICE_NAME_LEN);
		strtcpy(device_config.type, "plain", sizeof(device_config.type)
		);
		struct cp_device_entry_config pipe_cfg;
		pipe_cfg.count = 0;
		device_config.input_pipelines = &pipe_cfg;
		device_config.output_pipelines = &pipe_cfg;
		struct cp_device *cp_device =
			cp_device_new(&agent->memory_context);
		if (cp_device == NULL) {
			yanet_error_add(
				err,
				"failed to allocate memory for device '%s'",
				device_config.name
			);
			goto error;
		}
		if (cp_device_init(cp_device, agent, &device_config, err)) {
			memory_bfree(
				&agent->memory_context,
				cp_device,
				sizeof(struct cp_device)
			);
			yanet_error_add(
				err,
				"failed to initialize device '%s'",
				device_config.name
			);
			goto error;
		}
		if (cp_device_registry_upsert(
			    &cp_config_gen->device_registry,
			    device_config.type,
			    device_config.name,
			    cp_device,
			    err
		    )) {
			yanet_error_add(
				err,
				"failed to upsert device '%s'",
				device_config.name
			);
			// The upsert failed, so the device was never
			// registered: it is dangling at a zero reference count
			// and nobody else knows it exists. Destroy it here.
			cp_device_fini(cp_device);
			memory_bfree(
				&agent->memory_context,
				cp_device,
				sizeof(struct cp_device)
			);
			goto error;
		}
	}

	// The bootstrap generation is installed directly by its caller
	// rather than through the publish path, before any unlocked reader
	// exists, so it starts pinned by its own current-published status
	// just like every later generation.
	cp_config_gen->refcnt = 1;

	return cp_config_gen;

error:
	cp_config_gen_free(cp_config, cp_config_gen);
	return NULL;
}
