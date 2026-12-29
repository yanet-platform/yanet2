#pragma once

#include "common/memory.h"

#include "lib/counters/counters.h"

#include "lib/controlplane/config/cp_entity.h"
#include "lib/controlplane/config/defines.h"

#include "lib/controlplane/config/registry.h"

#include "lib/errors/errors.h"

struct agent;
struct cp_device;

struct cp_device_pipeline {
	char name[CP_PIPELINE_NAME_LEN];
	uint64_t weight;
};

struct cp_device_entry {
	uint64_t counter_packet_rx;
	uint64_t counter_packet_entry;
	uint64_t counter_packet_tx;
	uint64_t counter_packet_drop;
	uint64_t counter_packet_recirc_drop;
	uint64_t counter_packet_reschedule;
	// When set, the first pipeline runs once before the weighted split.
	uint64_t before_selection;
	uint64_t pipeline_count;
	struct cp_device_pipeline pipelines[];
};

struct cp_device {
	struct cp_entity entity;
	char type[CP_DEVICE_TYPE_LEN];
	char name[CP_DEVICE_NAME_LEN];

	uint64_t dp_device_idx;

	struct counter_registry counter_registry;

	struct cp_device_entry *input_pipelines;
	struct cp_device_entry *output_pipelines;
};
// The entity base must sit at offset zero: registry items hand out bare
// pointers into it.
_Static_assert(
	offsetof(struct cp_device, entity) == 0,
	"struct cp_device must embed the entity base at offset zero"
);

struct dp_config;
struct cp_config_gen;

struct cp_pipeline_weight_config {
	char name[CP_PIPELINE_NAME_LEN];
	uint64_t weight;
};

struct cp_device_entry_config {
	uint64_t count;
	struct cp_pipeline_weight_config pipelines[];
};

struct cp_device_config {
	char name[CP_DEVICE_NAME_LEN];
	char type[80];
	struct cp_device_entry_config *input_pipelines;
	struct cp_device_entry_config *output_pipelines;
};

int
cp_device_config_init(
	struct cp_device_config *cp_device_config,
	const char *type,
	const char *name,
	uint64_t input_pipeline_count,
	uint64_t output_pipeline_count,
	yanet_error **err
);

// Release the input/output pipeline arrays embedded in config.
//
// Leaves the config struct itself untouched: the caller decides whether to
// free it or hand it back to its enclosing storage.
void
cp_device_config_fini(struct cp_device_config *config);

// Allocate a new cp_device from mctx.
//
// Returns NULL on allocation failure; caller is responsible for reporting the
// error.
struct cp_device *
cp_device_new(struct memory_context *mctx);

// Initialize device resources: sub-context, pipelines, counter registry.
//
// The device starts with a zero reference count: it is dangling, known
// only to its creator, and invisible to every generation until an upsert
// registers it. On failure, internally calls cp_device_fini and returns
// -1.
int
cp_device_init(
	struct cp_device *self,
	struct agent *agent,
	const struct cp_device_config *cfg,
	yanet_error **err
);

// Tear down the base resources acquired by cp_device_init.
//
// Base only: a subclass frees its own allocations in its own typed free
// routine before calling this. Safe to call from an init-failure rollback.
// Idempotent on zero-init.
void
cp_device_fini(struct cp_device *self);

// Try to take a dangling device out of circulation for destruction.
//
// A device's reference count is the number of live configuration
// generations that registered it; construction never takes a reference of
// its own. Zero therefore means dangling: the device is registered
// nowhere, no reader can reach it, and only its owner — the device code
// that knows its subclass and destructor — still knows it exists.
//
// Returns 0 when the count is zero, granting the caller the exclusive
// right to run the device's typed destroy routine immediately. Returns -1
// with errno EAGAIN while a live generation still holds the device; the
// caller must keep its handle and retry once the generations drain.
//
// A successful call also takes one destruction hold of the owning
// agent: the caller must run the device's typed destructor and then
// return that hold with agent_destroy_released, on storage only the hold
// keeps alive.
//
// Gains and registry mutations run under the configuration lock; the
// final release of a retired generation drops references without it, so
// a racing drop can lower the count after the read — which can only
// postpone a destroy attempt, never free an item a registry still
// holds.
int
cp_device_try_destroy(struct cp_device *self, yanet_error **err);

/*
 * Pipeline registry contains all existing devices.
 * After reading a packet a dataplane worker evaluates index of a
 * device assigned to process the packet and fetchs device descriptor
 * from the device registry insdide active configuration generation.
 */

struct cp_device_registry {
	struct cp_entity_registry entity_registry;
};

int
cp_device_registry_init(
	struct memory_context *memory_context,
	struct cp_config *owner,
	struct cp_device_registry *registry,
	yanet_error **err
);

int
cp_device_registry_copy(
	struct memory_context *memory_context,
	struct cp_device_registry *new_device_registry,
	struct cp_device_registry *old_device_registry,
	yanet_error **err
);

void
cp_device_registry_fini(struct cp_device_registry *device_registry);

struct cp_device *
cp_device_registry_get(
	struct cp_device_registry *device_registry, uint64_t idx
);

struct cp_device *
cp_device_registry_lookup(
	struct cp_device_registry *device_registry,
	const char *type,
	const char *name
);

int
cp_device_registry_upsert(
	struct cp_device_registry *device_registry,
	const char *type,
	const char *name,
	struct cp_device *device,
	yanet_error **err
);

int
cp_device_registry_delete(
	struct cp_device_registry *device_registry, const char *name
);

static inline uint64_t
cp_device_registry_capacity(struct cp_device_registry *device_registry) {
	return device_registry->entity_registry.registry.capacity;
}
