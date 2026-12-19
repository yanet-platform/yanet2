#include "zone.h"

#include <inttypes.h>
#include <sched.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

#include "common/container_of.h"
#include "lib/controlplane/config/cp_device.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/controlplane/config/registry.h"
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/config/gen_resolve.h"
#include "lib/logging/log.h"

struct dp_config *
dp_config_nextk(struct dp_config *current, uint32_t k) {
	for (uint32_t i = 0; i < k; ++i) {
		current = (struct dp_config *)((uintptr_t)current +
					       current->storage_size);
	}
	return current;
}

// Number of sched_yield iterations tried before falling back to nanosleep.
#define DP_CONFIG_GEN_ACK_YIELD_ITERS 1024

// Fixed nanosleep interval used once the yield phase is exhausted.
#define DP_CONFIG_GEN_ACK_SLEEP_NS UINT64_C(1000000)

// Observes both the worker's context assignment and its acknowledged
// generation.
//
// The waiter needs the pair, not either alone: the assignment proves the
// worker switched away from the superseded context, the acknowledgement
// orders the round that last used it before this observation.
static bool
dp_worker_ectx_and_gen_observed(
	struct dp_worker *worker, struct config_gen_ectx *expected, uint64_t gen
) {
	return ATOMIC_ADDR_OF(&worker->config_gen_ectx) == expected &&
	       __atomic_load_n(&worker->gen, __ATOMIC_ACQUIRE) == gen;
}

// Fixed sleep of the waits once their yield phase is exhausted.
static const struct timespec dp_config_gen_ack_sleep_ts = {
	.tv_sec = (time_t)(DP_CONFIG_GEN_ACK_SLEEP_NS / 1000000000ULL),
	.tv_nsec = (long)(DP_CONFIG_GEN_ACK_SLEEP_NS % 1000000000ULL),
};

// Waits for a single worker to take the expected context and acknowledge
// gen.
//
// Backs off from sched_yield to a fixed-interval nanosleep, without ever
// giving up.
static void
dp_config_wait_for_worker_ectx(
	struct dp_worker *worker, struct config_gen_ectx *expected, uint64_t gen
) {
	for (unsigned iters = 0; iters < DP_CONFIG_GEN_ACK_YIELD_ITERS;
	     ++iters) {
		if (dp_worker_ectx_and_gen_observed(worker, expected, gen)) {
			return;
		}
		sched_yield();
	}
	for (;;) {
		if (dp_worker_ectx_and_gen_observed(worker, expected, gen)) {
			return;
		}
		nanosleep(&dp_config_gen_ack_sleep_ts, NULL);
	}
}

// Waits for the dataplane's verdict on a proposed generation and returns
// its state.
//
// Backs off as the worker wait does, without ever giving up.
static uint32_t
dp_config_wait_for_verdict(const struct cp_config_gen_verdict *verdict) {
	for (unsigned iters = 0;; ++iters) {
		uint32_t state =
			__atomic_load_n(&verdict->state, __ATOMIC_ACQUIRE);
		if (state != CP_CONFIG_GEN_VERDICT_PENDING) {
			return state;
		}
		if (iters < DP_CONFIG_GEN_ACK_YIELD_ITERS) {
			sched_yield();
		} else {
			nanosleep(&dp_config_gen_ack_sleep_ts, NULL);
		}
	}
}

// Serializes commit passes within one dataplane process.
//
// Every assigner thread of the process contends here before reading the
// commit bookkeeping, so exactly one thread runs the handlers for a
// shared config and generation while the others observe the recorded
// outcome and skip — the single-writer guarantee the handlers rely on.
static pthread_mutex_t commit_lock = PTHREAD_MUTEX_INITIALIZER;

// Runs the module commit handlers of a generation.
//
// Modules are visited in registry order; an item whose dataplane
// slot index falls outside the loaded array is skipped with an error
// logged. That path is unreachable in practice — the indices are
// validated when the config is built — so the skip is purely
// defensive. An item the previous generation carries at the same
// index was already committed and is skipped.
static void
dp_config_commit_gen_modules(
	struct dp_config *dp_config,
	struct cp_config_gen *config_gen,
	struct cp_config_gen *prev_gen
) {
	struct cp_module_registry *module_registry =
		&config_gen->module_registry;
	struct dp_module *dp_modules = ADDR_OF(&dp_config->dp_modules);

	for (uint64_t idx = 0;
	     idx < module_registry->entity_registry.registry.capacity;
	     ++idx) {
		struct registry_item *item = registry_get(
			&module_registry->entity_registry.registry, idx
		);
		if (item == NULL) {
			continue;
		}
		if (prev_gen != NULL &&
		    idx < prev_gen->module_registry.entity_registry.registry
				    .capacity &&
		    registry_get(
			    &prev_gen->module_registry.entity_registry.registry,
			    idx
		    ) == item) {
			continue;
		}
		struct cp_module *cp_module =
			container_of(item, struct cp_module, entity);
		if (cp_module->dp_module_idx >= dp_config->module_count) {
			LOG(ERROR,
			    "commit skipped for module '%s:%s': no dataplane "
			    "module",
			    cp_module->type,
			    cp_module->name);
			continue;
		}
		struct dp_module *dp_module =
			dp_modules + cp_module->dp_module_idx;
		if (dp_module->commit_handler != NULL) {
			dp_module->commit_handler(dp_config, cp_module);
		}
	}
}

// Runs the device commit handlers of a generation, after every module
// handler; devices are visited in registry order, with the same
// defensive skip of an out-of-range slot index and the same skip of an
// already committed item as the module pass.
static void
dp_config_commit_gen_devices(
	struct dp_config *dp_config,
	struct cp_config_gen *config_gen,
	struct cp_config_gen *prev_gen
) {
	struct cp_device_registry *device_registry =
		&config_gen->device_registry;
	struct dp_device *dp_devices = ADDR_OF(&dp_config->dp_devices);

	for (uint64_t idx = 0;
	     idx < device_registry->entity_registry.registry.capacity;
	     ++idx) {
		struct registry_item *item = registry_get(
			&device_registry->entity_registry.registry, idx
		);
		if (item == NULL) {
			continue;
		}
		if (prev_gen != NULL &&
		    idx < prev_gen->device_registry.entity_registry.registry
				    .capacity &&
		    registry_get(
			    &prev_gen->device_registry.entity_registry.registry,
			    idx
		    ) == item) {
			continue;
		}
		struct cp_device *cp_device =
			container_of(item, struct cp_device, entity);
		if (cp_device->dp_device_idx >= dp_config->device_count) {
			LOG(ERROR,
			    "commit skipped for device '%s:%s': no dataplane "
			    "device",
			    cp_device->type,
			    cp_device->name);
			continue;
		}
		struct dp_device *dp_device =
			dp_devices + cp_device->dp_device_idx;
		if (dp_device->commit_handler != NULL) {
			dp_device->commit_handler(dp_config, cp_device);
		}
	}
}

// Prepares every worker's context of a generation, stopping at the first
// refusal, whose worker the verdict names then.
static int
dp_config_prepare_workers(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	const uint64_t worker_count = dp_config->worker_count;
	for (uint64_t idx = 0; idx < worker_count; ++idx) {
		struct config_gen_ectx *ectx =
			cp_config_gen_worker_ectx(config_gen, idx);
		if (ectx == NULL) {
			continue;
		}
		int rc = config_gen_ectx_prepare(ectx, &config_gen->verdict);
		if (rc != 0) {
			config_gen->verdict.worker = (int64_t)idx;
			return rc;
		}
	}
	return 0;
}

static int
prepare_generation(
	struct dp_config *dp_config,
	struct cp_config_gen *config_gen,
	bool commit
) {
	if (config_gen == NULL) {
		return 0;
	}

	// Generation sequence, encoded so zero still means "none".
	const uint64_t gen_seq = config_gen->gen + 1;

	pthread_mutex_lock(&commit_lock);
	if (dp_config->committed_gen_seq == gen_seq &&
	    ADDR_OF(&dp_config->committed_gen) == config_gen) {
		pthread_mutex_unlock(&commit_lock);
		return 0;
	}
	struct cp_config_gen_verdict *verdict = &config_gen->verdict;
	if (commit && __atomic_load_n(&verdict->state, __ATOMIC_ACQUIRE) ==
			      CP_CONFIG_GEN_VERDICT_ACCEPTED) {
		goto record;
	}

	// The previous generation is released only after every worker
	// acknowledged this one, which happens after this pass.
	struct cp_config_gen *prev_gen = ADDR_OF(&dp_config->committed_gen);

	// The state stays as the publisher set it: only the answer to a
	// proposal stores it.
	verdict->error = 0;
	verdict->worker = -1;
	verdict->kind = CP_CONFIG_GEN_VERDICT_GENERATION;
	memset(verdict->type, 0, sizeof(verdict->type));
	memset(verdict->name, 0, sizeof(verdict->name));

	dp_config_commit_gen_modules(dp_config, config_gen, prev_gen);
	dp_config_commit_gen_devices(dp_config, config_gen, prev_gen);
	int rc = dp_config_prepare_workers(dp_config, config_gen);
	if (rc != 0) {
		verdict->error = (uint32_t)(rc < 0 ? -rc : rc);
		pthread_mutex_unlock(&commit_lock);
		return -(int)verdict->error;
	}

	// A late control-plane check can still reject the prepared proposal.
	// Only assignment may retain its address beyond the verdict.
	if (!commit) {
		pthread_mutex_unlock(&commit_lock);
		return 0;
	}
record:
	// Plain store: the record is touched only under this lock, by
	// this process's assigner threads or harness round driver. No
	// reader in another process exists.
	SET_OFFSET_OF(&dp_config->committed_gen, config_gen);
	dp_config->committed_gen_seq = gen_seq;
	pthread_mutex_unlock(&commit_lock);
	return 0;
}

int
dp_config_prepare_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	return prepare_generation(dp_config, config_gen, true);
}

// Prepares a proposed generation and answers the proposal.
//
// The state goes last, with release ordering: once the publisher reads
// it, the dataplane keeps nothing of a refused generation.
static int
dp_config_answer(
	struct dp_config *dp_config,
	struct cp_config_gen *config_gen,
	bool commit
) {
	int rc = prepare_generation(dp_config, config_gen, commit);
	__atomic_store_n(
		&config_gen->verdict.state,
		rc == 0 ? CP_CONFIG_GEN_VERDICT_ACCEPTED
			: CP_CONFIG_GEN_VERDICT_REFUSED,
		__ATOMIC_RELEASE
	);
	return rc;
}

int
dp_config_propose_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	struct cp_config_gen_verdict *verdict = &config_gen->verdict;
	memset(verdict, 0, sizeof(*verdict));
	verdict->worker = -1;
	verdict->state = CP_CONFIG_GEN_VERDICT_PENDING;
	if (dp_config->external_worker_rounds) {
		return dp_config_deliver_gen(dp_config, config_gen);
	}

	// The release store publishes the pending verdict with the
	// generation to the assigner's exchange.
	struct cp_config *cp_config = ADDR_OF(&dp_config->cp_config);
	ATOMIC_SET_OFFSET_OF(&cp_config->proposal, config_gen);
	if (dp_config_wait_for_verdict(verdict) ==
	    CP_CONFIG_GEN_VERDICT_ACCEPTED) {
		return 0;
	}
	return -(int)verdict->error;
}

void
dp_config_prepare_proposal(struct dp_config *dp_config) {
	struct cp_config *cp_config = ADDR_OF(&dp_config->cp_config);
	struct cp_config_gen **slot = &cp_config->proposal;
	// Taking the proposal out of the slot leaves the assigner no address
	// to read again once the publisher has freed a refused generation.
	struct cp_config_gen *offset =
		__atomic_exchange_n(slot, NULL, __ATOMIC_ACQ_REL);
	if (offset == NULL) {
		return;
	}
	struct cp_config_gen *proposal =
		(struct cp_config_gen *)((uintptr_t)offset + (uintptr_t)slot);
	if (__atomic_load_n(&proposal->verdict.state, __ATOMIC_ACQUIRE) !=
	    CP_CONFIG_GEN_VERDICT_PENDING) {
		return;
	}
	dp_config_answer(dp_config, proposal, false);
}

// Switches each worker to its context of a prepared generation.
static void
dp_config_switch_worker_ectxs(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	// The loop bound and the array it indexes come from one observation.
	struct dp_worker *const *workers = ADDR_OF(&dp_config->workers);
	const uint64_t worker_count = dp_config->worker_count;

	for (uint64_t idx = 0; idx < worker_count; ++idx) {
		struct dp_worker *worker = ADDR_OF(workers + idx);
		struct config_gen_ectx *expected =
			cp_config_gen_worker_ectx(config_gen, idx);
		// The release store pairs with the acquire load at the
		// worker's round start, so the prepared addresses are
		// complete before any stage runs. Workers already holding the
		// expected context are skipped: the store exists for the
		// switch, and re-issuing it on every assignment pass would
		// make the field flap for readers that are content.
		if (ADDR_OF(&worker->config_gen_ectx) != expected) {
			ATOMIC_SET_OFFSET_OF(
				&worker->config_gen_ectx, expected
			);
		}
	}
}

int
dp_config_deliver_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	pthread_mutex_t *round_lock = dp_config_external_round_lock(dp_config);
	pthread_mutex_lock(round_lock);
	int rc = dp_config_answer(dp_config, config_gen, true);
	if (rc == 0) {
		dp_config_switch_worker_ectxs(dp_config, config_gen);
	}
	pthread_mutex_unlock(round_lock);
	return rc;
}

void
dp_config_assign_worker_ectxs(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	// A proposed generation was prepared on acceptance, so this prepares
	// only one published without a proposal.
	if (dp_config_prepare_gen(dp_config, config_gen) != 0) {
		// Nothing receives the refusal of an unproposed generation, so
		// the abort reports the whole verdict.
		const struct cp_config_gen_verdict *verdict =
			&config_gen->verdict;
		const char *kind =
			verdict->kind == CP_CONFIG_GEN_VERDICT_MODULE ? "module"
			: verdict->kind == CP_CONFIG_GEN_VERDICT_OBJECT
				? "object"
				: "generation";
		LOG(ERROR,
		    "generation %" PRIu64
		    " published without a proposal was refused, aborting: "
		    "%s (errno=%d) kind=%s type='%.*s' name='%.*s' "
		    "worker=%" PRId64,
		    config_gen->gen,
		    strerror((int)verdict->error),
		    (int)verdict->error,
		    kind,
		    (int)strnlen(verdict->type, sizeof(verdict->type)),
		    verdict->type,
		    (int)strnlen(verdict->name, sizeof(verdict->name)),
		    verdict->name,
		    verdict->worker);
		abort();
	}
	dp_config_switch_worker_ectxs(dp_config, config_gen);
}

void
dp_config_wait_for_gen(
	struct dp_config *dp_config, struct cp_config_gen *config_gen
) {
	// The harness round driver holds external_round_lock across every
	// dereference of a worker context, and rounds are the only users
	// of the contexts in this mode.
	//
	// Waiting for the lock therefore spans any in-flight round: once
	// it is held, no round can still be dereferencing the retired
	// contexts, so delivering the new ones in place completes the
	// switch with no further acknowledgement to wait for.
	if (dp_config->external_worker_rounds) {
		pthread_mutex_t *round_lock =
			dp_config_external_round_lock(dp_config);
		pthread_mutex_lock(round_lock);
		dp_config_assign_worker_ectxs(dp_config, config_gen);
		pthread_mutex_unlock(round_lock);
		return;
	}

	// The loop bound and the array it indexes come from one observation.
	struct dp_worker *const *workers = ADDR_OF(&dp_config->workers);
	const uint64_t worker_count = dp_config->worker_count;

	for (uint64_t idx = 0; idx < worker_count; ++idx) {
		struct dp_worker *worker = ADDR_OF(workers + idx);
		struct config_gen_ectx *expected =
			cp_config_gen_worker_ectx(config_gen, idx);
		dp_config_wait_for_worker_ectx(
			worker, expected, config_gen->gen
		);
	}
}

bool
dp_config_try_lock(struct dp_config *dp_config) {
	pid_t pid = getpid();
	pid_t zero = 0;
	return __atomic_compare_exchange_n(
		&dp_config->config_lock,
		&zero,
		pid,
		false,
		__ATOMIC_ACQUIRE,
		__ATOMIC_RELAXED
	);
}

void
dp_config_lock(struct dp_config *dp_config) {
	pid_t pid = getpid();
	pid_t zero = 0;
	while (!__atomic_compare_exchange_n(
		&dp_config->config_lock,
		&zero,
		pid,
		false,
		__ATOMIC_ACQUIRE,
		__ATOMIC_RELAXED
	)) {
		zero = 0;
	};
}

bool
dp_config_unlock(struct dp_config *dp_config) {
	pid_t pid = getpid();
	pid_t zero = 0;
	return __atomic_compare_exchange_n(
		&dp_config->config_lock,
		&pid,
		zero,
		false,
		__ATOMIC_RELEASE,
		__ATOMIC_RELAXED
	);
}

int
dp_config_lookup_module(
	struct dp_config *dp_config, const char *name, uint64_t *index
) {
	struct dp_module *modules = ADDR_OF(&dp_config->dp_modules);
	for (uint64_t idx = 0; idx < dp_config->module_count; ++idx) {
		if (!strncmp(
			    modules[idx].name, name, sizeof(modules[idx].name)
		    )) {
			*index = idx;
			return 0;
		}
	}
	return -1;
}

int
dp_config_lookup_device(
	struct dp_config *dp_config, const char *name, uint64_t *index
) {
	struct dp_device *devices = ADDR_OF(&dp_config->dp_devices);
	for (uint64_t idx = 0; idx < dp_config->device_count; ++idx) {
		if (!strncmp(
			    devices[idx].name, name, sizeof(devices[idx].name)
		    )) {
			*index = idx;
			return 0;
		}
	}
	return -1;
}

int
dp_config_lookup_object(
	struct dp_config *dp_config, const char *name, uint64_t *index
) {
	struct dp_object *objects = ADDR_OF(&dp_config->dp_objects);
	for (uint64_t idx = 0; idx < dp_config->object_count; ++idx) {
		if (!strncmp(
			    objects[idx].name, name, sizeof(objects[idx].name)
		    )) {
			*index = idx;
			return 0;
		}
	}
	return -1;
}

uint64_t
dp_config_device_worker_count(struct dp_config *dp_config, uint32_t device_id) {
	if (device_id >= dp_config->dp_topology.device_count) {
		return 0;
	}
	struct dp_port *devices = ADDR_OF(&dp_config->dp_topology.devices);
	return devices[device_id].worker_count;
}

uint64_t
dp_config_device_rss_queue_count(
	struct dp_config *dp_config, uint32_t device_id
) {
	if (device_id >= dp_config->dp_topology.device_count) {
		return 0;
	}
	struct dp_port *devices = ADDR_OF(&dp_config->dp_topology.devices);
	return devices[device_id].rss_queue_count;
}
