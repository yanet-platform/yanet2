#pragma once

#include <stdint.h>

/*
 * Dataplane-side descriptor for an object type.
 *
 * Objects take no per-packet action, so unlike modules and devices they
 * carry no packet handler; a loaded object type exists so the
 * controlplane can resolve an object configuration's type name to a
 * stable dataplane index at init time, mirroring modules and devices,
 * and so it can declare the per-context preparation below.
 *
 * A type is loaded through its exported new_object_<name> constructor,
 * which the main binary or a plugin may provide.
 */
#define OBJECT_TYPE_LEN 80

struct object_ectx;
struct cp_object;

// Run an explicit request on the owning worker, including idle rounds.
typedef void (*object_request_handler)(
	struct object_ectx *context, uint64_t generation
);

struct dp_config;

// The first context acquires the item. The last releases it after its
// context cleanup, including during refusal and shutdown.
//
// A commit returns zero or a negative errno and cleans up its own failure.
// Item state must be independent of the generation and worker. Hooks run
// on the dataplane side and must never acquire the configuration lock.
typedef int (*object_commit_handler)(struct dp_config *, struct cp_object *);
typedef void (*object_release_handler)(struct dp_config *, struct cp_object *);

// Each successful context commit is paired with cleanup before the item
// reference is dropped. A failing hook cleans up its own partial work.
typedef int (*object_commit_ectx_handler)(struct object_ectx *, struct cp_object *);
typedef void (*object_release_ectx_handler)(struct object_ectx *, struct cp_object *);

struct object {
	char name[OBJECT_TYPE_LEN];
	object_commit_handler commit_handler;
	object_release_handler release_handler;
	object_request_handler request_handler;
	object_commit_ectx_handler commit_ectx_handler;
	object_release_ectx_handler release_ectx_handler;
	// Size of the object's private per-context buffer, zero when the
	// object needs none. The control plane allocates a zeroed buffer
	// of this size for every object execution context it builds.
	uint64_t prepared_size;
};

typedef struct object *(*object_load_handler)();
