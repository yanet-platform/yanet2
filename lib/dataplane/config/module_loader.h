#pragma once

struct dp_config;
struct plugin_registry;

// Load a packet-processing module by looking up
// "new_module_<name>" -- first in the plugin registry (external .so
// modules loaded from plugin_dir), then in the main binary
// via bin_hndl.  Appends the loaded module to dp_config->dp_modules.
// Returns 0 on success, -1 on dlsym miss or out-of-memory.
int
dp_load_module(
	struct dp_config *dp_config,
	void *bin_hndl,
	const struct plugin_registry *plugins,
	const char *name
);
