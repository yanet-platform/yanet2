#pragma once

// Bare modules of loaded types for the control-plane lifetime tests.
//
// A bare module is the module header alone, as a typed builder starts its
// configuration. The tests publish and free it without running packets,
// so the module's own configuration is never read.

#include "common/memory.h"
#include "common/memory_address.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/errors/errors.h"

// Builds a bare module of a loaded type in the agent's memory.
//
// A header that cannot be prepared returns the block.
static inline struct cp_module *
bare_module_new(
	struct agent *agent,
	const char *type,
	const char *name,
	yanet_error **err
) {
	struct cp_module *module = (struct cp_module *)memory_balloc(
		&agent->memory_context, sizeof(struct cp_module)
	);
	if (module == NULL) {
		yanet_error_add(err, "failed to allocate module");
		return NULL;
	}
	if (cp_module_init(module, agent, type, name, err)) {
		memory_bfree(
			&agent->memory_context, module, sizeof(struct cp_module)
		);
		return NULL;
	}
	return module;
}

// Frees a bare module once it dangles, as a typed owner's free does.
//
// Returns -1 with errno EAGAIN while a live generation still references
// the module.
static inline int
bare_module_free(struct cp_module *module, yanet_error **err) {
	if (cp_module_try_destroy(module, err)) {
		return -1;
	}
	struct agent *owner = ADDR_OF(&module->entity.agent);
	cp_module_fini(module);
	memory_bfree(&owner->memory_context, module, sizeof(struct cp_module));
	agent_destroy_released(owner);
	return 0;
}
