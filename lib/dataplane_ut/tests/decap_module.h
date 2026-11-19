#pragma once

// A decap module for the harness tests that run one.
//
// The decap control plane has no C builder any more: a test builds the
// module itself, as the smoke test and the module-running entry's test do.

#include "common/lpm.h"
#include "common/memory.h"
#include "common/memory_address.h"
#include "lib/controlplane/agent/agent.h"
#include "lib/controlplane/config/cp_module.h"
#include "lib/errors/errors.h"
#include "modules/decap/dataplane/config.h"

// Builds a decap module in the agent's memory that decapsulates every IPv4
// destination, with an empty IPv6 prefix tree.
//
// A step that cannot be prepared undoes the steps before it.
static inline struct cp_module *
decap_module_of_every_ipv4_destination(
	struct agent *agent, const char *name, yanet_error **err
) {
	struct decap_module_config *config =
		(struct decap_module_config *)memory_balloc(
			&agent->memory_context,
			sizeof(struct decap_module_config)
		);
	if (config == NULL) {
		yanet_error_add(err, "failed to allocate module");
		return NULL;
	}
	if (cp_module_init(&config->cp_module, agent, "decap", name, err)) {
		goto error_config;
	}
	struct memory_context *memory_context =
		&config->cp_module.entity.memory_context;
	if (lpm_init(&config->prefixes4, memory_context, "prefixes4")) {
		goto error_module;
	}
	if (lpm_init(&config->prefixes6, memory_context, "prefixes6")) {
		goto error_prefixes4;
	}
	if (lpm_insert(
		    &config->prefixes4,
		    4,
		    (uint8_t[4]){0, 0, 0, 0},
		    (uint8_t[4]){255, 255, 255, 255},
		    1
	    )) {
		goto error_prefixes6;
	}
	return &config->cp_module;

error_prefixes6:
	lpm_free(&config->prefixes6);

error_prefixes4:
	lpm_free(&config->prefixes4);

error_module:
	cp_module_fini(&config->cp_module);

error_config:
	memory_bfree(
		&agent->memory_context,
		config,
		sizeof(struct decap_module_config)
	);
	yanet_error_add(err, "failed to build decap module");
	return NULL;
}
