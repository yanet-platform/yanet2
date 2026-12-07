#include "dataplane_ut.h"

#include <dlfcn.h>
#include <errno.h>
#include <malloc.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#include "common/buildinfo.h"
#include "common/memory.h"
#include "common/memory_address.h"
#include "common/strutils.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/econtext.h"
#include "lib/controlplane/config/zone.h"
#include "lib/counters/counters.h"
#include "lib/dataplane/config/agent.h"
#include "lib/dataplane/config/bootstrap.h"
#include "lib/dataplane/config/counter_storage.h"
#include "lib/dataplane/config/module_loader.h"
#include "lib/dataplane/config/object_loader.h"
#include "lib/dataplane/config/plugin_loader.h"
#include "lib/dataplane/config/topology.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/data.h"
#include "lib/dataplane/pipeline/schedule.h"
#include "lib/dataplane/worker/counters.h"
#include "lib/dataplane/worker/pipeline_round.h"
#include "lib/dataplane/worker/round.h"
#include "lib/dataplane_ut/mempool.h"
#include "lib/errors/errors.h"
#include "lib/logging/log.h"
#include "lib/utils/packet.h"

#include "dataplane_ut.inc.h"

// A call a probe's hook logged, and the dataplane it came from.
struct dataplane_ut_probe_entry {
	struct dp_config *dp_config;
	enum dataplane_ut_probe_hook hook;
	struct module_ectx *module_ectx;
	struct cp_module *cp_module;
	void *buffer;
	struct device_entry_ectx *entry;
};

// The probes' log of their hooks' calls.
//
// The hooks get no harness, so the log is the process's: each call names
// the dataplane it came from, and a harness reads and drops only its own.
// A call the full log loses fails every read until the log empties.
static struct {
	pthread_mutex_t lock;
	struct dataplane_ut_probe_entry calls[DATAPLANE_UT_PROBE_LOG_SIZE];
	size_t count;
	bool lost;
} dataplane_ut_probe_log = {.lock = PTHREAD_MUTEX_INITIALIZER};

// Logs a call of a probe's hook in a module context.
static void
dataplane_ut_probe_record(struct dataplane_ut_probe_entry call) {
	pthread_mutex_lock(&dataplane_ut_probe_log.lock);
	size_t idx = dataplane_ut_probe_log.count;
	if (idx < DATAPLANE_UT_PROBE_LOG_SIZE) {
		dataplane_ut_probe_log.calls[idx] = call;
		dataplane_ut_probe_log.count = idx + 1;
	} else {
		dataplane_ut_probe_log.lost = true;
	}
	pthread_mutex_unlock(&dataplane_ut_probe_log.lock);
}

// Logs a call of the prepare pass: the context, its configuration and the
// buffer the pass derived for it.
static void
dataplane_ut_prepare_record(
	struct module_ectx *module_ectx, struct cp_module *cp_module
) {
	dataplane_ut_probe_record((struct dataplane_ut_probe_entry){
		.dp_config = module_ectx_dp_config(module_ectx),
		.hook = DATAPLANE_UT_PROBE_PREPARE,
		.module_ectx = module_ectx,
		.cp_module = cp_module,
		.buffer = module_ectx->abs_module_prepared,
	});
}

// Logs a call of the packet handler with the entry executing it.
static void
dataplane_ut_handler_log(
	struct dp_worker *dp_worker, struct module_ectx *module_ectx
) {
	(void)dp_worker;
	dataplane_ut_probe_record((struct dataplane_ut_probe_entry){
		.dp_config = module_ectx_dp_config(module_ectx),
		.hook = DATAPLANE_UT_PROBE_HANDLER,
		.module_ectx = module_ectx,
		.entry = module_ectx_current_entry(module_ectx),
	});
}

// The probe handler that passes the packets on.
static void
dataplane_ut_handler_record(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	dataplane_ut_handler_log(dp_worker, module_ectx);
	packet_front_pass(packet_front);
}

// The probe handler that leaves the packets where they are.
static void
dataplane_ut_handler_stall(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	(void)packet_front;
	dataplane_ut_handler_log(dp_worker, module_ectx);
}

// Drops the logged calls of a harness's dataplane, so a later harness
// at the same address starts without them, and forgets a lost call once
// no call is left.
static void
dataplane_ut_probe_log_drop(struct dp_config *dp_config) {
	pthread_mutex_lock(&dataplane_ut_probe_log.lock);
	size_t kept = 0;
	for (size_t idx = 0; idx < dataplane_ut_probe_log.count; ++idx) {
		if (dataplane_ut_probe_log.calls[idx].dp_config != dp_config) {
			dataplane_ut_probe_log.calls[kept++] =
				dataplane_ut_probe_log.calls[idx];
		}
	}
	dataplane_ut_probe_log.count = kept;
	if (kept == 0) {
		dataplane_ut_probe_log.lost = false;
	}
	pthread_mutex_unlock(&dataplane_ut_probe_log.lock);
}

struct dataplane_ut *
dataplane_ut_new(const struct dataplane_ut_config *cfg) {
	if (cfg == NULL) {
		LOG(ERROR, "dataplane_ut_new: cfg is NULL");
		return NULL;
	}
	if (cfg->cp_memory + cfg->dp_memory == 0) {
		LOG(ERROR, "dataplane_ut_new: total memory is zero");
		return NULL;
	}
	if (cfg->worker_count < 1) {
		LOG(ERROR, "dataplane_ut_new: worker_count must be at least 1");
		return NULL;
	}
	if (cfg->packet_recirc_limit != 0 &&
	    (cfg->packet_recirc_limit < PACKET_RECIRC_LIMIT_MIN ||
	     cfg->packet_recirc_limit > PACKET_RECIRC_LIMIT_MAX)) {
		LOG(ERROR,
		    "dataplane_ut_new: packet_recirc_limit must be zero or in "
		    "range %u..%u",
		    (unsigned)PACKET_RECIRC_LIMIT_MIN,
		    (unsigned)PACKET_RECIRC_LIMIT_MAX);
		return NULL;
	}

	struct dataplane_ut *ut = calloc(1, sizeof(*ut));
	if (ut == NULL) {
		LOG(ERROR,
		    "dataplane_ut_new: failed to allocate harness struct");
		return NULL;
	}

	// Allocate the shared arena unless the caller owns it. calloc zeros
	// the struct so every pointer field is NULL until explicitly set —
	// partial-init free is safe.
	ut->arena_size = cfg->cp_memory + cfg->dp_memory;
	if (cfg->storage != NULL) {
		ut->arena = cfg->storage;
	} else {
		// aligned_alloc takes only a multiple of the alignment, so odd
		// zone sizes round the allocation up; the arena keeps its own
		// size.
		ut->arena =
			aligned_alloc(64, (ut->arena_size + 63) & ~(size_t)63);
		if (ut->arena == NULL) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to allocate %zu-byte "
			    "arena",
			    ut->arena_size);
			dataplane_ut_free(ut);
			return NULL;
		}
		ut->owns_arena = true;
		memset(ut->arena, 0, ut->arena_size);
	}
	ut->shm.base = ut->arena;
	ut->shm.size = ut->arena_size;

	// Lay out dp_config and cp_config inside the arena.
	if (dp_storage_init(
		    0,
		    0,
		    ut->arena,
		    cfg->dp_memory,
		    cfg->cp_memory,
		    &ut->dp_config,
		    &ut->cp_config
	    ) == -1) {
		LOG(ERROR, "dataplane_ut_new: dp_storage_init failed");
		dataplane_ut_free(ut);
		return NULL;
	}

	// Set instance_count — dp_storage_init leaves it at zero.
	ut->dp_config->instance_count = 1;
	ut->dp_config->packet_recirc_limit =
		cfg->packet_recirc_limit == 0 ? PACKET_RECIRC_LIMIT_DEFAULT
					      : cfg->packet_recirc_limit;

	// The harness runs no worker threads of its own: rounds and
	// installs run on arbitrary caller threads, and the lock
	// serializes the synchronous deliveries against in-flight rounds.
	ut->dp_config->external_worker_rounds = true;
	pthread_mutex_init(dp_config_external_round_lock(ut->dp_config), NULL);

	// Open the current binary so dlsym can resolve module, device and
	// object type constructors.
	void *bin_hndl = dlopen(NULL, RTLD_NOW | RTLD_GLOBAL);
	if (bin_hndl == NULL) {
		LOG(ERROR,
		    "dataplane_ut_new: dlopen(NULL) failed: %s",
		    dlerror());
		dataplane_ut_free(ut);
		return NULL;
	}

	// Load .so plugins; their modules take priority over the built-ins.
	//
	// An object type resolves from the main binary first, so a plugin
	// adds new types without shadowing a built-in one.
	if (dp_load_plugins(cfg->plugin_dir, &ut->plugins) == -1) {
		LOG(ERROR,
		    "dataplane_ut_new: failed to load plugins from %s",
		    cfg->plugin_dir);
		dataplane_ut_free(ut);
		return NULL;
	}

	// Load requested packet-processing modules.
	for (size_t idx = 0; idx < cfg->module_count; ++idx) {
		if (dp_load_module(
			    ut->dp_config,
			    bin_hndl,
			    &ut->plugins,
			    cfg->modules[idx]
		    ) == -1) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to load module %s",
			    cfg->modules[idx]);
			dataplane_ut_free(ut);
			return NULL;
		}
	}

	// Load requested device adapters.
	for (size_t idx = 0; idx < cfg->devices_to_load_count; ++idx) {
		if (dp_load_device(
			    ut->dp_config, bin_hndl, cfg->devices_to_load[idx]
		    ) == -1) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to load device %s",
			    cfg->devices_to_load[idx]);
			dataplane_ut_free(ut);
			return NULL;
		}
	}

	// Load requested object types through their constructors.
	//
	// Each type keeps the commit hook and prepared size it declares; a
	// repeated name loads once, as in the dataplane.
	if (dp_load_objects(
		    ut->dp_config,
		    bin_hndl,
		    cfg->objects_to_load,
		    cfg->objects_to_load_count
	    ) == -1) {
		LOG(ERROR, "dataplane_ut_new: failed to load object types");
		dataplane_ut_free(ut);
		return NULL;
	}

	// Populate dp_topology with the logical port names from cfg.
	if (cfg->device_count > 0) {
		struct dp_port *ports = dp_topology_alloc_devices(
			ut->dp_config, cfg->device_count
		);
		if (ports == NULL) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to allocate dp_topology");
			dataplane_ut_free(ut);
			return NULL;
		}
		for (size_t idx = 0; idx < cfg->device_count; ++idx) {
			strtcpy(ports[idx].device_name,
				cfg->devices[idx],
				sizeof(ports[idx].device_name));
		}
	}

	// Allocate the system agent inside cp_config memory so that its
	// offset pointers remain valid across all processes that map the
	// same arena. A stack agent would mix shm-relative offsets with
	// process-local addresses and produce SIGBUS on cross-process
	// dereference.
	cp_config_lock(ut->cp_config);

	struct agent *agent = dp_system_agent_new(
		ut->cp_config, ut->dp_config, "dataplane_ut"
	);
	if (agent == NULL) {
		LOG(ERROR, "dataplane_ut_new: failed to allocate system agent");
		cp_config_unlock(ut->cp_config);
		dataplane_ut_free(ut);
		return NULL;
	}
	ut->agent = agent;

	// Create the initial cp_config_gen so agents can register modules
	// and pipelines.
	yanet_error *err = NULL;
	struct cp_config_gen *cp_config_gen = cp_config_gen_new(agent, &err);
	if (cp_config_gen == NULL) {
		LOG(ERROR,
		    "dataplane_ut_new: cp_config_gen_new failed: %s",
		    yanet_error_message(err));
		yanet_error_free(err);
		cp_config_unlock(ut->cp_config);
		dataplane_ut_free(ut);
		return NULL;
	}
	cp_config_publish_gen(ut->cp_config, cp_config_gen);
	cp_config_unlock(ut->cp_config);

	counter_registry_init(
		&ut->dp_config->worker_counters, &ut->dp_config->memory_context
	);
	struct worker_counter_ids counter_ids;
	if (worker_counters_register(
		    &ut->dp_config->worker_counters, &counter_ids
	    ) == -1) {
		LOG(ERROR,
		    "dataplane_ut_new: failed to register worker counters");
		dataplane_ut_free(ut);
		return NULL;
	}

	// Initialise counter storage allocators for both zones, link the
	// worker registry, and spawn the backing storage so address
	// pointers resolve. worker_count drives the per-instance layout.
	if (dp_counter_storage_init(
		    ut->dp_config, ut->cp_config, cfg->worker_count
	    ) != 0) {
		LOG(ERROR, "dataplane_ut_new: dp_counter_storage_init failed");
		dataplane_ut_free(ut);
		return NULL;
	}

	// Create the mock mempool now so step 2 can allocate mbufs.
	ut->mempool = test_mempool_create();
	if (ut->mempool == NULL) {
		LOG(ERROR,
		    "dataplane_ut_new: test_mempool_create returned NULL");
		dataplane_ut_free(ut);
		return NULL;
	}

	// Allocate dp_workers array inside dp_config memory.
	struct dp_worker **workers_array = (struct dp_worker **)memory_balloc(
		&ut->dp_config->memory_context,
		cfg->worker_count * sizeof(struct dp_worker *)
	);
	if (workers_array == NULL) {
		LOG(ERROR,
		    "dataplane_ut_new: failed to allocate workers pointer "
		    "array");
		dataplane_ut_free(ut);
		return NULL;
	}

	ut->stage_rounds = calloc(cfg->worker_count, sizeof(*ut->stage_rounds));
	if (ut->stage_rounds == NULL) {
		dataplane_ut_free(ut);
		return NULL;
	}
	ut->dp_config->worker_count = cfg->worker_count;
	SET_OFFSET_OF(&ut->dp_config->workers, workers_array);

	// Devices are optional: a harness with no explicit device_count still
	// exposes the implicit device 0, mirroring the Go side's semantics.
	size_t effective_device_count =
		cfg->device_count == 0 ? 1 : cfg->device_count;

	struct dp_worker **dp_workers = ADDR_OF(&ut->dp_config->workers);
	for (size_t idx = 0; idx < cfg->worker_count; ++idx) {
		if (cfg->workers != NULL &&
		    cfg->workers[idx].device_id >= effective_device_count) {
			LOG(ERROR,
			    "dataplane_ut_new: worker %zu binds out-of-range "
			    "device_id %u (device_count %zu)",
			    idx,
			    cfg->workers[idx].device_id,
			    effective_device_count);
			dataplane_ut_free(ut);
			return NULL;
		}

		struct dp_worker *dp_worker = (struct dp_worker *)memory_balloc(
			&ut->dp_config->memory_context, sizeof(struct dp_worker)
		);
		if (dp_worker == NULL) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to allocate dp_worker "
			    "%zu",
			    idx);
			dataplane_ut_free(ut);
			return NULL;
		}
		memset(dp_worker, 0, sizeof(struct dp_worker));
		dp_worker->idx = idx;
		dp_worker->rx_mempool = ut->mempool;
		dp_worker->core_id = (uint32_t)idx;
		dp_worker->rx_burst_size = WORKER_RX_BURST_SIZE;
		dp_worker->assignment_count = 1;

		// Harness workers poll exactly one queue, mirroring the
		// single-assignment shape the expanded configuration produces.
		struct dp_worker_assignment *assignment =
			(struct dp_worker_assignment *)memory_balloc(
				&ut->dp_config->memory_context,
				sizeof(struct dp_worker_assignment)
			);
		if (assignment == NULL) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to allocate dp_worker "
			    "%zu "
			    "assignment",
			    idx);
			dataplane_ut_free(ut);
			return NULL;
		}
		if (cfg->workers != NULL) {
			assignment->device_id = cfg->workers[idx].device_id;
			assignment->queue_id = cfg->workers[idx].queue_id;
			assignment->weight = 1;
		} else {
			assignment->device_id = 0;
			assignment->queue_id = (uint32_t)idx;
			assignment->weight = 1;
		}
		SET_OFFSET_OF(&dp_worker->assignments, assignment);

		SET_OFFSET_OF(dp_workers + idx, dp_worker);
	}

	// The harness instance starts with its clock already running.
	//
	// A test that never drives a packet still exercises control-plane
	// code that has to judge the deadlines in this instance, and an
	// instance whose workers have never published cannot be judged at
	// all. Real time is the same reading a started worker would take.
	struct timespec startup_ts;
	if (clock_gettime(CLOCK_REALTIME, &startup_ts) == 0) {
		dataplane_ut_set_time_ns(
			ut,
			(uint64_t)startup_ts.tv_sec * 1000000000ULL +
				(uint64_t)startup_ts.tv_nsec
		);
	}

	worker_counters_bind(ut->dp_config, &counter_ids);

	// Seed the rx pool gauges from the shared mock pool before the
	// instance becomes visible: the harness runs no worker rounds, so
	// without seeding a scrape would read the zero-filled storage and
	// fail the same pool validation the real control plane applies.
	for (size_t idx = 0; idx < cfg->worker_count; ++idx) {
		uint64_t *capacity = worker_counter_slot(
			ut->dp_config, idx, counter_ids.rx_mempool_capacity
		);
		uint64_t *available = worker_counter_slot(
			ut->dp_config, idx, counter_ids.rx_mempool_available
		);
		if (capacity == NULL || available == NULL) {
			LOG(ERROR,
			    "dataplane_ut_new: worker %zu has no rx pool "
			    "counter slot",
			    idx);
			dataplane_ut_free(ut);
			return NULL;
		}

		*capacity = ut->mempool->size;
		*available = rte_mempool_avail_count(ut->mempool);
	}

	// Skipped when device_count == 0: the implicit device 0 (see above)
	// has no dp_topology slot, so per-device worker counts stay
	// unavailable in that mode -- a known, deferred gap.
	if (cfg->device_count > 0) {
		uint64_t *device_worker_counts = (uint64_t *)calloc(
			effective_device_count, sizeof(uint64_t)
		);
		if (device_worker_counts == NULL) {
			LOG(ERROR,
			    "dataplane_ut_new: failed to allocate device "
			    "worker counts");
			dataplane_ut_free(ut);
			return NULL;
		}
		for (size_t idx = 0; idx < cfg->worker_count; ++idx) {
			struct dp_worker *dp_worker = ADDR_OF(dp_workers + idx);
			struct dp_worker_assignment *assignment =
				ADDR_OF(&dp_worker->assignments);
			++device_worker_counts[assignment->device_id];
		}
		for (size_t device_idx = 0; device_idx < effective_device_count;
		     ++device_idx) {
			if (dp_topology_set_device_queue_counts(
				    ut->dp_config,
				    device_idx,
				    device_worker_counts[device_idx],
				    device_worker_counts[device_idx]
			    ) != 0) {
				LOG(ERROR,
				    "dataplane_ut_new: failed to set "
				    "dp_topology queue counts for device "
				    "%zu",
				    device_idx);
				free(device_worker_counts);
				dataplane_ut_free(ut);
				return NULL;
			}
		}
		free(device_worker_counts);
	}

	// Last: every field a reader can walk must be live by now, so no
	// attach can observe a half-initialised instance.
	dp_config_mark_ready(ut->dp_config);

	return ut;
}

void
dataplane_ut_free(struct dataplane_ut *ut) {
	if (ut == NULL) {
		return;
	}

	free(ut->stage_rounds);

	if (ut->dp_config != NULL) {
		dataplane_ut_probe_log_drop(ut->dp_config);
	}

	if (ut->mempool != NULL) {
		test_mempool_free(ut->mempool);
		ut->mempool = NULL;
	}

	if (ut->cp_config != NULL) {
		memory_context_fini(&ut->cp_config->memory_context);
	}

	if (ut->dp_config != NULL) {
		memory_context_fini(&ut->dp_config->memory_context);
	}

	if (ut->owns_arena) {
		free(ut->arena);
	}
	ut->arena = NULL;

	dp_unload_plugins(&ut->plugins);

	free(ut);
}

struct yanet_shm *
dataplane_ut_shm(struct dataplane_ut *ut) {
	return &ut->shm;
}

// Publish a time on every worker of the harness instance.
//
// In a live instance each worker publishes the time at the head of its
// round, which is what tells an attached process what time the instance
// thinks it is. A harness runs a round only when a test drives packets
// through it, so without this an instance with idle workers would answer
// that it has no time at all.
static void
dataplane_ut_publish_time(struct dataplane_ut *ut, uint64_t ns) {
	struct dp_worker **workers = ADDR_OF(&ut->dp_config->workers);
	if (workers == NULL) {
		return;
	}

	for (uint64_t idx = 0; idx < ut->dp_config->worker_count; ++idx) {
		struct dp_worker *worker = ADDR_OF(workers + idx);
		if (worker == NULL) {
			continue;
		}

		__atomic_store_n(&worker->current_time, ns, __ATOMIC_RELAXED);
	}
}

void
dataplane_ut_set_time_ns(struct dataplane_ut *ut, uint64_t ns) {
	ut->mock_time_ns = ns;
	dataplane_ut_publish_time(ut, ns);
}

uint64_t
dataplane_ut_get_time_ns(struct dataplane_ut *ut) {
	return ut->mock_time_ns;
}

struct rte_mbuf *
dataplane_ut_alloc_mbuf(struct dataplane_ut *ut) {
	return rte_pktmbuf_alloc(ut->mempool);
}

int
dataplane_ut_frame_packet(
	struct dataplane_ut *ut,
	const uint8_t *frame,
	size_t len,
	struct packet **packet
) {
	struct rte_mbuf *mbuf = dataplane_ut_alloc_mbuf(ut);
	if (mbuf == NULL) {
		return -ENOMEM;
	}
	if (len > rte_pktmbuf_tailroom(mbuf)) {
		rte_pktmbuf_free(mbuf);
		return -EMSGSIZE;
	}
	struct packet *built = mbuf_to_packet(mbuf);
	memset(built, 0, sizeof(*built));
	built->mbuf = mbuf;
	if (len != 0) {
		memcpy(rte_pktmbuf_append(mbuf, (uint16_t)len), frame, len);
	}
	if (parse_packet(built) != 0) {
		rte_pktmbuf_free(mbuf);
		return -EINVAL;
	}
	*packet = built;
	return 0;
}

size_t
dataplane_ut_packet_copy(
	const struct packet *packet, uint8_t *dst, size_t size
) {
	size_t total = 0;
	const struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	for (const struct rte_mbuf *segment = mbuf; segment != NULL;
	     segment = segment->next) {
		total += segment->data_len;
	}
	if (dst == NULL || total > size) {
		return total;
	}
	size_t done = 0;
	for (const struct rte_mbuf *segment = mbuf; segment != NULL;
	     segment = segment->next) {
		memcpy(dst + done,
		       rte_pktmbuf_mtod(segment, const void *),
		       segment->data_len);
		done += segment->data_len;
	}
	return total;
}

static void
dataplane_ut_packet_list_free(struct packet_list *list) {
	struct packet *packet;
	while ((packet = packet_list_pop(list)) != NULL) {
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		if (mbuf->pool != NULL) {
			rte_pktmbuf_free(mbuf);
		} else {
			free_packet(packet);
		}
	}
}

void
dataplane_ut_round_result_free(struct dataplane_ut_round_result *result) {
	dataplane_ut_packet_list_free(&result->output);
	dataplane_ut_packet_list_free(&result->drop);
}

size_t
dataplane_ut_mempool_outstanding(struct dataplane_ut *ut) {
	return test_mempool_outstanding(ut->mempool);
}

int
dataplane_ut_set_worker_counter(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const char *name,
	uint64_t value
) {
	if (ut == NULL || name == NULL) {
		return -1;
	}
	if (worker_idx >= ut->dp_config->worker_count) {
		return -1;
	}

	struct counter_registry *registry = &ut->dp_config->worker_counters;
	struct counter *counters = ADDR_OF(&registry->names);
	for (uint64_t idx = 0; idx < registry->count; ++idx) {
		if (strncmp(counters[idx].name, name, COUNTER_NAME_LEN) != 0) {
			continue;
		}

		// Only a single-value counter has a well-defined "the"
		// slot; a multi-value one is not this hook's contract.
		if (counters[idx].size != 1) {
			return -1;
		}

		uint64_t *slot =
			worker_counter_slot(ut->dp_config, worker_idx, idx);
		if (slot == NULL) {
			return -1;
		}

		*slot = value;
		return 0;
	}

	return -1;
}

int
dataplane_ut_module_prepare_probe(
	struct dataplane_ut *ut,
	const char *module,
	uint64_t prepared_size,
	int record
) {
	uint64_t idx;
	if (dp_config_lookup_module(ut->dp_config, module, &idx) != 0) {
		return -1;
	}
	struct dp_module *dp_modules = ADDR_OF(&ut->dp_config->dp_modules);
	dp_modules[idx].prepared_size = prepared_size;
	dp_modules[idx].commit_ectx_handler =
		record ? dataplane_ut_prepare_record : NULL;
	return 0;
}

int
dataplane_ut_module_handler_probe(struct dataplane_ut *ut, const char *module) {
	uint64_t idx;
	if (dp_config_lookup_module(ut->dp_config, module, &idx) != 0) {
		return -1;
	}
	struct dp_module *dp_modules = ADDR_OF(&ut->dp_config->dp_modules);
	dp_modules[idx].handler = dataplane_ut_handler_record;
	return 0;
}

int
dataplane_ut_module_handler_stall_probe(
	struct dataplane_ut *ut, const char *module
) {
	uint64_t idx;
	if (dp_config_lookup_module(ut->dp_config, module, &idx) != 0) {
		return -1;
	}
	struct dp_module *dp_modules = ADDR_OF(&ut->dp_config->dp_modules);
	dp_modules[idx].handler = dataplane_ut_handler_stall;
	return 0;
}

// The offset of an address in the harness storage, zero for none.
static uint64_t
dataplane_ut_offset(struct dataplane_ut *ut, const void *address) {
	return address == NULL ? 0 : (uintptr_t)address - (uintptr_t)ut->arena;
}

int
dataplane_ut_probe_calls(
	struct dataplane_ut *ut,
	struct dataplane_ut_probe_call *calls,
	size_t capacity
) {
	int count = 0;
	pthread_mutex_lock(&dataplane_ut_probe_log.lock);
	if (dataplane_ut_probe_log.lost) {
		count = -1;
	}
	for (size_t idx = 0; count >= 0 && idx < dataplane_ut_probe_log.count;
	     ++idx) {
		struct dataplane_ut_probe_entry *entry =
			dataplane_ut_probe_log.calls + idx;
		if (entry->dp_config != ut->dp_config) {
			continue;
		}
		if ((size_t)count == capacity) {
			count = -1;
			break;
		}
		calls[count++] = (struct dataplane_ut_probe_call){
			.hook = entry->hook,
			.module_ectx =
				dataplane_ut_offset(ut, entry->module_ectx),
			.cp_module = dataplane_ut_offset(ut, entry->cp_module),
			.buffer = dataplane_ut_offset(ut, entry->buffer),
			.entry = dataplane_ut_offset(ut, entry->entry),
		};
	}
	pthread_mutex_unlock(&dataplane_ut_probe_log.lock);
	return count;
}

int
dataplane_ut_reassign(struct dataplane_ut *ut) {
	if (cp_config_current_gen(ut->cp_config) == NULL) {
		return -1;
	}
	// The pin keeps the generation alive should a publication retire it
	// during the pass.
	struct cp_config_gen *config_gen = cp_config_gen_acquire(ut->cp_config);
	dp_config_wait_for_gen(ut->dp_config, config_gen);
	cp_config_gen_release(ut->cp_config, config_gen);
	return 0;
}

void
dataplane_ut_run(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const uint16_t *device_ids,
	struct packet_list *input,
	struct dataplane_ut_round_result *result
) {
	if (worker_idx >= ut->dp_config->worker_count) {
		LOG(ERROR,
		    "dataplane_ut_run: worker_idx %zu is out of range "
		    "(worker_count %lu)",
		    worker_idx,
		    ut->dp_config->worker_count);

		// Even a rejected dispatch transfers every input packet to a
		// result list. The caller can reclaim or recycle it there.
		packet_list_init(&result->output);
		packet_list_init(&result->drop);

		struct packet *packet;
		while ((packet = packet_list_pop(input)) != NULL) {
			packet_list_add(&result->drop, packet);
		}
		return;
	}

	// The harness only manages one instance, so dp_workers lives in
	// dp_config->workers as a registry of size worker_count.
	struct dp_worker **workers = ADDR_OF(&ut->dp_config->workers);
	struct dp_worker *dp_worker = ADDR_OF(&workers[worker_idx]);

	// Held across the whole round: the synchronous delivery inside a
	// generation install waits on this lock, so a context the round
	// snapshotted cannot be retired underneath it.
	pthread_mutex_lock(dp_config_external_round_lock(ut->dp_config));

	struct worker_round round =
		worker_round_prepare(dp_worker, ut->mock_time_ns);
	struct cp_config_gen *cp_config_gen = round.cp_config_gen;
	struct config_gen_ectx *config_gen_ectx = round.config_gen_ectx;

	packet_list_init(&result->output);
	packet_list_init(&result->drop);

	if (config_gen_ectx == NULL) {
		// No active pipeline: drop everything.
		struct packet *packet;
		while ((packet = packet_list_pop(input)) != NULL) {
			packet_list_add(&result->drop, packet);
		}
		pthread_mutex_unlock(dp_config_external_round_lock(ut->dp_config
		));
		return;
	}

	// The round runs on the generation context's scratch front, exactly
	// like the worker loop: the finished chain drop lists are spliced
	// into its drop list directly, so the result must be drained out of
	// that front and the front reset for the next round.
	struct packet_front *packet_front = &config_gen_ectx->packet_front;

	// Feed each input packet onto its named device's input entry, the
	// same way the worker deposits its staged RX batch into the
	// pipeline; the array parallels the input list's order.
	size_t input_idx = 0;
	struct packet *packet;
	while ((packet = packet_list_pop(input)) != NULL) {
		struct device_ectx *device_ectx = config_gen_ectx_get_device(
			config_gen_ectx, device_ids[input_idx++]
		);
		if (device_ectx == NULL) {
			packet_front_drop(packet_front, packet);
			continue;
		}
		device_entry_ectx_schedule(
			config_gen_ectx,
			device_ectx->abs_input_pipelines,
			packet
		);
	}

	bool tx_buckets_filled = worker_pipeline_round(
		dp_worker, cp_config_gen, config_gen_ectx
	);

	packet_list_concat(&result->output, &packet_front->output);
	packet_list_concat(&result->drop, &packet_front->drop);
	packet_front_init(packet_front);

	// The write stage a real worker runs is absent here, so the
	// transmit buckets the output-entry terminals filled are the
	// egress set: every bucket's packets would be written out, and
	// they become the result's output in bucket order. Its walk is
	// mirrored the same way: only for a round whose terminals landed
	// a packet.
	if (tx_buckets_filled) {
		struct packet_list *buckets = config_gen_ectx->abs_tx_buckets;
		for (uint32_t bucket_idx = 0;
		     bucket_idx < config_gen_ectx->tx_bucket_count;
		     ++bucket_idx) {
			packet_list_concat(
				&result->output, buckets + bucket_idx
			);
		}
	}

	pthread_mutex_unlock(dp_config_external_round_lock(ut->dp_config));
}

// The context of a published module in a worker's context and the entry
// carrying it.
//
// The first hit wins: devices in their order, each one's entries with the
// input before the output, then the pipelines, functions and chains as
// they are laid out.
static struct module_ectx *
config_gen_ectx_find_module(
	struct config_gen_ectx *generation,
	const struct cp_module *cp_module,
	struct device_entry_ectx **found_in
) {
	if (cp_module == NULL) {
		return NULL;
	}
	for (uint64_t device_idx = 0; device_idx < generation->device_count;
	     ++device_idx) {
		struct device_ectx *device =
			config_gen_ectx_get_device(generation, device_idx);
		if (device == NULL) {
			continue;
		}
		struct device_entry_ectx *entries[] = {
			device->abs_input_pipelines,
			device->abs_output_pipelines,
		};
		for (size_t entry_idx = 0; entry_idx < 2; ++entry_idx) {
			struct device_entry_ectx *entry = entries[entry_idx];
			if (entry == NULL) {
				continue;
			}
			for (uint64_t pipeline_idx = 0;
			     pipeline_idx < entry->pipeline_count;
			     ++pipeline_idx) {
				const struct pipeline_ectx *pipeline =
					entry->abs_pipelines[pipeline_idx];
				for (uint64_t function_idx = 0;
				     function_idx < pipeline->length;
				     ++function_idx) {
					const struct function_ectx *function =
						pipeline->functions
							[function_idx];
					for (uint64_t chain_idx = 0;
					     chain_idx < function->chain_count;
					     ++chain_idx) {
						const struct chain_ectx *chain =
							function->abs_chains
								[chain_idx];
						for (uint64_t module_idx = 0;
						     module_idx < chain->length;
						     ++module_idx) {
							struct module_ectx *module =
								chain->modules
									[module_idx];
							if (module->abs_cp_module ==
							    cp_module) {
								*found_in =
									entry;
								return module;
							}
						}
					}
				}
			}
		}
	}
	return NULL;
}

// Move every packet waiting on a device entry of the generation to the
// given list, leaving each emptied entry holding nothing.
//
// The routing that queued the entry also tallied the packets on its
// schedule, and neither may outlive the call: the next round would run
// the entry over nothing. An entry whose deadline has arrived stays
// queued, as a sweep would queue it again.
static void
config_gen_ectx_take_scheduled(
	struct config_gen_ectx *generation,
	uint64_t current_time,
	struct packet_list *list
) {
	for (uint64_t device_idx = 0; device_idx < generation->device_count;
	     ++device_idx) {
		struct device_ectx *device =
			config_gen_ectx_get_device(generation, device_idx);
		if (device == NULL) {
			continue;
		}
		struct device_entry_ectx *entries[] = {
			device->abs_input_pipelines,
			device->abs_output_pipelines,
		};
		for (size_t entry_idx = 0; entry_idx < 2; ++entry_idx) {
			struct device_entry_ectx *entry = entries[entry_idx];
			if (entry == NULL ||
			    packet_list_first(&entry->schedule.input) == NULL) {
				continue;
			}
			packet_list_concat(list, &entry->schedule.input);
			packet_front_init(&entry->schedule);
			if (entry->schedule_list ==
				    device_entry_schedule_ready &&
			    entry->deadline_ns > current_time) {
				rlist_remove(&entry->schedule_node);
				rlist_add(
					&generation->entry_list,
					&entry->schedule_node
				);
				entry->schedule_list =
					device_entry_schedule_home;
			}
		}
	}
}

int
dataplane_ut_run_module(
	struct dataplane_ut *ut,
	size_t worker_idx,
	const struct cp_module *cp_module,
	struct packet_list *input,
	struct dataplane_ut_round_result *result
) {
	packet_list_init(&result->output);
	packet_list_init(&result->drop);
	if (worker_idx >= ut->dp_config->worker_count) {
		packet_list_concat(&result->drop, input);
		return -EINVAL;
	}
	struct dp_worker **workers = ADDR_OF(&ut->dp_config->workers);
	struct dp_worker *dp_worker = ADDR_OF(&workers[worker_idx]);

	// Held across the call, as a round holds it: the context the module
	// was looked up in cannot be retired underneath the handler.
	pthread_mutex_lock(dp_config_external_round_lock(ut->dp_config));
	// One reading of the time, for the round and for the drain below.
	uint64_t current_time = ut->mock_time_ns;
	struct worker_round round =
		worker_round_prepare(dp_worker, current_time);
	struct device_entry_ectx *entry = NULL;
	struct module_ectx *module_ectx =
		round.config_gen_ectx == NULL
			? NULL
			: config_gen_ectx_find_module(
				  round.config_gen_ectx, cp_module, &entry
			  );
	if (module_ectx == NULL) {
		packet_list_concat(&result->drop, input);
		pthread_mutex_unlock(dp_config_external_round_lock(ut->dp_config
		));
		return -ENOENT;
	}

	// The handler runs on a front of its own and exactly once: what it
	// leaves unconsumed counts as refused and is returned among the drops.
	struct packet_front front;
	packet_front_init(&front);
	struct packet *packet;
	while ((packet = packet_list_pop(input)) != NULL) {
		packet_front_input(&front, packet);
	}
	// The handler sees the entry carrying it, as a chain's call lets it.
	struct device_entry_ectx *previous_entry =
		round.config_gen_ectx->current_entry;
	round.config_gen_ectx->current_entry = entry;
	module_ectx->handler(dp_worker, module_ectx, &front);
	round.config_gen_ectx->current_entry = previous_entry;
	packet_list_concat(&result->output, &front.output);
	packet_list_concat(&result->drop, &front.drop);
	packet_list_concat(&result->drop, &front.input);

	// No entry runs after the handler to carry a packet it routed on, so
	// the round returns every one of them and leaves no entry waiting.
	config_gen_ectx_take_scheduled(
		round.config_gen_ectx, current_time, &result->output
	);

	pthread_mutex_unlock(dp_config_external_round_lock(ut->dp_config));
	return 0;
}

// Metadata to restore after dispatch, with optional storage for payload reset.
struct saved_packet {
	struct packet *pkt;
	struct packet state;
	uint8_t *data;
	uint32_t data_len;
	uint16_t segment_count;
	uint16_t first_data_off;
	uint16_t first_data_len;
};

struct dataplane_ut_batch {
	struct packet_list original;
	size_t count;
	size_t registered;
	int reset;
	bool failed;
	struct saved_packet saved[];
};

struct dataplane_ut_batch *
dataplane_ut_batch_new(size_t count, int reset) {
	if (count > (SIZE_MAX - sizeof(struct dataplane_ut_batch)) /
			    sizeof(struct saved_packet)) {
		return NULL;
	}
	struct dataplane_ut_batch *batch =
		calloc(1, sizeof(*batch) + count * sizeof(*batch->saved));
	if (batch != NULL) {
		batch->count = count;
		batch->reset = reset;
	}
	return batch;
}

void
dataplane_ut_batch_free(struct dataplane_ut_batch *batch) {
	for (size_t idx = 0; idx < batch->registered; ++idx) {
		free(batch->saved[idx].data);
	}
	free(batch);
}

static void
saved_packet_capture(struct saved_packet *saved, struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	*saved = (struct saved_packet){
		.pkt = packet,
		.state = *packet,
		.data_len = rte_pktmbuf_pkt_len(mbuf),
		.segment_count = mbuf->nb_segs,
		.first_data_off = mbuf->data_off,
		.first_data_len = mbuf->data_len,
	};
}

static int
segment_lengths_match(const struct rte_mbuf *mbuf, uint32_t length) {
	for (const struct rte_mbuf *segment = mbuf; segment != NULL;
	     segment = segment->next) {
		if (segment->data_len > length) {
			return 0;
		}
		length -= segment->data_len;
	}
	return length == 0;
}

static int
batch_capture(struct dataplane_ut_batch *batch, struct packet *packet) {
	size_t idx = batch->registered;
	if (batch->failed || idx >= batch->count || packet == NULL) {
		return -EINVAL;
	}
	struct saved_packet *saved = &batch->saved[idx];
	saved_packet_capture(saved, packet);
	if ((batch->reset & DATAPLANE_UT_RESET_GEOMETRY) &&
	    !segment_lengths_match(packet_to_mbuf(packet), saved->data_len)) {
		return -EINVAL;
	}
	if (batch->reset & DATAPLANE_UT_RESET_PAYLOAD) {
		saved->data = malloc(saved->data_len);
		if (saved->data == NULL) {
			return -ENOMEM;
		}
	}
	++batch->registered;
	return 0;
}

int
dataplane_ut_batch_add(
	struct dataplane_ut_batch *batch, struct packet *packet
) {
	size_t idx = batch->registered;
	int rc = batch_capture(batch, packet);
	if (rc != 0) {
		return rc;
	}
	packet_list_add(&batch->original, packet);
	// Restoration must rebuild the registered order, including links
	// established after the preceding packet was captured.
	batch->saved[idx].state.next = NULL;
	if (idx != 0) {
		batch->saved[idx - 1].state.next = packet;
	}
	return 0;
}

int
dataplane_ut_batch_add_list(
	struct dataplane_ut_batch *batch, const struct packet_list *input
) {
	if (batch->registered != 0 || batch->failed) {
		return -EINVAL;
	}
	// Borrow the complete list as-is. A failed capture must leave every
	// link intact for the caller's cleanup.
	for (struct packet *packet = input->first; packet != NULL;
	     packet = packet->next) {
		int rc = batch_capture(batch, packet);
		if (rc != 0) {
			batch->failed = true;
			return rc;
		}
	}
	if (batch->registered != batch->count) {
		batch->failed = true;
		return -EINVAL;
	}
	batch->original = *input;
	return 0;
}

static void
saved_packet_list_free_extra(struct packet_list *list) {
	struct packet *packet;
	while ((packet = packet_list_pop(list)) != NULL) {
		if (packet->mbuf == NULL) {
			continue;
		}

		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		if (mbuf->pool != NULL) {
			rte_pktmbuf_free(mbuf);
		} else {
			free_packet(packet);
		}
	}
}

static int
saved_packet_restore(struct saved_packet *saved, int reset) {
	*saved->pkt = saved->state;

	struct rte_mbuf *mbuf = packet_to_mbuf(saved->pkt);
	if (reset & DATAPLANE_UT_RESET_GEOMETRY) {
		mbuf->data_off = saved->first_data_off;
		mbuf->data_len = saved->first_data_len;
		mbuf->pkt_len = saved->data_len;

		// Only the first segment is put back, so the chain must still
		// add up to the captured length.
		if (!segment_lengths_match(mbuf, saved->data_len)) {
			return -EINVAL;
		}
	}
	if (rte_pktmbuf_pkt_len(mbuf) != saved->data_len ||
	    mbuf->nb_segs != saved->segment_count ||
	    mbuf->data_off != saved->first_data_off ||
	    mbuf->data_len != saved->first_data_len) {
		return -EINVAL;
	}
	if (saved->data == NULL) {
		return 0;
	}

	uint32_t offset = 0;
	for (struct rte_mbuf *segment = mbuf; segment != NULL;
	     segment = segment->next) {
		if (segment->data_len > saved->data_len - offset) {
			return -EINVAL;
		}
		memcpy(rte_pktmbuf_mtod(segment, void *),
		       saved->data + offset,
		       segment->data_len);
		offset += segment->data_len;
	}
	return offset == saved->data_len ? 0 : -EINVAL;
}

static void
dispose_benchmark_result(
	struct dataplane_ut_round_result *result,
	struct saved_packet *saved,
	size_t count
) {
	// Mark the original descriptors only while disposing of emitted
	// packets. Their snapshots restore both the buffer and the original
	// list links.
	for (size_t idx = 0; idx < count; ++idx) {
		saved[idx].pkt->mbuf = NULL;
	}
	saved_packet_list_free_extra(&result->output);
	saved_packet_list_free_extra(&result->drop);
}

static int
snapshot_payload(struct saved_packet *saved) {
	uint32_t offset = 0;
	for (const struct rte_mbuf *segment = packet_to_mbuf(saved->pkt);
	     segment != NULL;
	     segment = segment->next) {
		if (segment->data_len > saved->data_len - offset) {
			return -EINVAL;
		}
		memcpy(saved->data + offset,
		       rte_pktmbuf_mtod(segment, const void *),
		       segment->data_len);
		offset += segment->data_len;
	}
	return offset == saved->data_len ? 0 : -EINVAL;
}

int
dataplane_ut_batch_run(
	struct dataplane_ut *ut,
	struct dataplane_ut_batch *batch,
	size_t worker,
	const uint16_t *device_ids,
	uint64_t rounds
) {
	if (batch->failed || batch->registered != batch->count) {
		return -EINVAL;
	}
	if (rounds == 0) {
		return 0;
	}
	if (batch->reset & DATAPLANE_UT_RESET_PAYLOAD) {
		for (size_t idx = 0; idx < batch->count; ++idx) {
			int rc = snapshot_payload(&batch->saved[idx]);
			if (rc != 0) {
				batch->failed = true;
				return rc;
			}
		}
	}
	int result = 0;
	for (uint64_t round = 0; round < rounds && result == 0; ++round) {
		struct packet_list input = batch->original;
		struct dataplane_ut_round_result output;
		dataplane_ut_run(ut, worker, device_ids, &input, &output);
		dispose_benchmark_result(&output, batch->saved, batch->count);
		for (size_t idx = 0; idx < batch->count; ++idx) {
			int rc = saved_packet_restore(
				&batch->saved[idx], batch->reset
			);
			if (result == 0) {
				result = rc;
			}
		}
	}
	batch->failed = result != 0;
	return result;
}

int
dataplane_ut_run_rounds(
	struct dataplane_ut *ut,
	size_t worker,
	const uint16_t *device_ids,
	struct packet_list *input,
	uint64_t rounds,
	int reset
) {
	size_t count = packet_list_count(input);
	if (rounds == 0 || count == 0) {
		return 0;
	}
	struct dataplane_ut_batch *batch = dataplane_ut_batch_new(count, reset);
	if (batch == NULL) {
		return -ENOMEM;
	}
	int result = dataplane_ut_batch_add_list(batch, input);
	if (result == 0) {
		result = dataplane_ut_batch_run(
			ut, batch, worker, device_ids, rounds
		);
	}
	dataplane_ut_batch_free(batch);
	return result;
}

uint16_t
dataplane_ut_headroom(const struct packet *packet) {
	uint16_t headroom = rte_pktmbuf_headroom(packet_to_mbuf(packet));
	// The packet descriptor's share of the headroom is never a header's.
	if (headroom < sizeof(struct packet)) {
		return 0;
	}
	return headroom - sizeof(struct packet);
}

int
dataplane_ut_copy_frame(const struct packet *packet, void *dst, uint32_t len) {
	const struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	if (len != rte_pktmbuf_pkt_len(mbuf)) {
		return -EINVAL;
	}
	const void *data = rte_pktmbuf_read(mbuf, 0, len, dst);
	if (data == NULL) {
		return -EINVAL;
	}
	if (data != dst) {
		memcpy(dst, data, len);
	}
	return 0;
}

uint32_t
dataplane_ut_frame_len(const struct packet *packet) {
	return rte_pktmbuf_pkt_len(packet_to_mbuf(packet));
}

int
dataplane_ut_limit_headroom(
	struct packet_list *list, const uint16_t *headroom, size_t count
) {
	struct packet *packet = packet_list_first(list);
	for (size_t idx = 0; idx < count; ++idx) {
		if (packet == NULL ||
		    dataplane_ut_headroom(packet) < headroom[idx]) {
			return -EINVAL;
		}
		packet = packet->next;
	}

	packet = packet_list_first(list);
	for (size_t idx = 0; idx < count; ++idx) {
		struct rte_mbuf *mbuf = packet_to_mbuf(packet);
		uint16_t data_off = sizeof(struct packet) + headroom[idx];
		memmove((char *)mbuf->buf_addr + data_off,
			rte_pktmbuf_mtod(mbuf, char *),
			mbuf->data_len);
		mbuf->data_off = data_off;
		packet = packet->next;
	}
	return 0;
}

uint16_t
dataplane_ut_tailroom(const struct packet *packet) {
	return rte_pktmbuf_tailroom(packet_to_mbuf(packet));
}

uint16_t
dataplane_ut_buffer_slack(const struct packet *packet) {
	struct rte_mbuf *mbuf = packet_to_mbuf(packet);
	// The mbuf starts the allocation, and the buffer ends where its
	// length says.
	size_t used =
		(uintptr_t)mbuf->buf_addr + mbuf->buf_len - (uintptr_t)mbuf;

	return (uint16_t)(malloc_usable_size(mbuf) - used);
}

void
dataplane_ut_round_lock_acquire(struct dataplane_ut *ut) {
	pthread_mutex_lock(dp_config_external_round_lock(ut->dp_config));
}

void
dataplane_ut_round_lock_release(struct dataplane_ut *ut) {
	pthread_mutex_unlock(dp_config_external_round_lock(ut->dp_config));
}

int
dataplane_ut_build_optimized(void) {
	return build_is_optimized();
}

int
dataplane_ut_install_empty_pipeline(struct dataplane_ut *ut, const char *name) {
	struct cp_pipeline_config *config = cp_pipeline_config_create(name, 0);
	if (config == NULL) {
		LOG(ERROR,
		    "dataplane_ut_install_empty_pipeline: failed to allocate "
		    "pipeline config");
		return -1;
	}

	yanet_error *err = NULL;
	struct cp_pipeline_config *configs[] = {config};
	int rc = cp_config_update_pipelines(
		ut->dp_config, ut->cp_config, 1, configs, &err
	);
	if (rc != 0) {
		LOG(ERROR,
		    "dataplane_ut_install_empty_pipeline: update failed: %s",
		    yanet_error_message(err) ? yanet_error_message(err) : "?");
	}
	yanet_error_free(err);
	cp_pipeline_config_free(config);
	return rc;
}

static struct dp_worker *
dataplane_ut_worker(struct dataplane_ut *ut, size_t worker_idx) {
	if (worker_idx >= ut->dp_config->worker_count) {
		return NULL;
	}
	// An observation read: a caller inspecting while rounds or
	// installs run on other threads must order the read itself.
	struct dp_worker **workers = ADDR_OF(&ut->dp_config->workers);
	return ADDR_OF(workers + worker_idx);
}

uintptr_t
dataplane_ut_worker_ectx(struct dataplane_ut *ut, size_t worker_idx) {
	struct dp_worker *worker = dataplane_ut_worker(ut, worker_idx);
	if (worker == NULL) {
		return 0;
	}
	return (uintptr_t)ADDR_OF(&worker->config_gen_ectx);
}

uintptr_t
dataplane_ut_published_ectx(struct dataplane_ut *ut, size_t worker_idx) {
	struct cp_config_gen *config_gen = cp_config_current_gen(ut->cp_config);
	if (config_gen == NULL) {
		return 0;
	}
	return (uintptr_t)cp_config_gen_worker_ectx(config_gen, worker_idx);
}

uint64_t
dataplane_ut_worker_gen(struct dataplane_ut *ut, size_t worker_idx) {
	struct dp_worker *worker = dataplane_ut_worker(ut, worker_idx);
	if (worker == NULL) {
		return 0;
	}
	return worker->gen;
}

uint64_t
dataplane_ut_published_gen(struct dataplane_ut *ut) {
	struct cp_config_gen *config_gen = cp_config_current_gen(ut->cp_config);
	if (config_gen == NULL) {
		return 0;
	}
	return config_gen->gen;
}
