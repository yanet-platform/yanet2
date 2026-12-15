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

// Execution-context commit handler: a per-worker derivation hook, run
// once per object execution context of a generation, and its refusal.
//
// Runs inside the dataplane address space when the dataplane prepares the
// generation, before the module contexts linking the object and before
// any worker switches to it. Returns zero, or a negative errno that
// refuses the whole generation, as a module's hook does. Writes only the
// object's own private per-context buffer reached through the execution
// context. The shared object config and the context's authoritative
// fields are read-only here, and the context names its owning worker,
// so worker-indexed state is selected through it. Values that vary per
// worker belong in this hook, invariant ones in a commit handler on the
// linked module configs.
typedef int (*object_commit_ectx_handler)(
	struct object_ectx *object_ectx, struct cp_object *cp_object
);

struct object {
	char name[OBJECT_TYPE_LEN];
	object_request_handler request_handler;
	object_commit_ectx_handler commit_ectx_handler;
	// Size of the object's private per-context buffer, zero when the
	// object needs none. The control plane allocates a zeroed buffer
	// of this size for every object execution context it builds.
	uint64_t prepared_size;
};

typedef struct object *(*object_load_handler)();
