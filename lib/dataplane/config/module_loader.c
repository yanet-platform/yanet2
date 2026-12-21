#include "module_loader.h"

#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>

#include "common/exp_array.h"
#include "common/memory_address.h"
#include "common/strutils.h"
// Included purely for its compile-time ABI-size tripwire assertions.
#include "lib/dataplane/config/plugin_abi_assert.h" // IWYU pragma: keep
#include "lib/dataplane/config/plugin_loader.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/device/device.h"
#include "lib/dataplane/module/module.h"
#include "lib/logging/log.h"

int
dp_load_module(
	struct dp_config *dp_config,
	void *bin_hndl,
	const struct plugin_registry *plugins,
	const char *name
) {
	LOG(INFO, "load module %s", name);
	char loader_name[128];
	snprintf(loader_name, sizeof(loader_name), "%s%s", "new_module_", name);

	// Try plugin handles first (external .so modules).
	module_load_handler loader = NULL;
	if (plugins != NULL) {
		for (uint64_t i = 0; i < plugins->count; i++) {
			loader = (module_load_handler
			)dlsym(plugins->plugins[i].dl_handle, loader_name);
			if (loader != NULL) {
				LOG(INFO,
				    "module %s found in plugin %s",
				    name,
				    plugins->plugins[i].name);
				break;
			}
		}
	}

	// Fallback to built-in (main binary).
	if (loader == NULL) {
		loader = (module_load_handler)dlsym(bin_hndl, loader_name);
	}

	if (loader == NULL) {
		LOG(ERROR, "failed to load dyn symbol %s", loader_name);
		return -1;
	}
	struct module *module = loader();
	if (module == NULL) {
		LOG(ERROR, "module constructor %s returned NULL", loader_name);
		return -1;
	}

	struct dp_module *dp_modules = ADDR_OF(&dp_config->dp_modules);
	if (mem_array_expand_exp(
		    &dp_config->memory_context,
		    (void **)&dp_modules,
		    sizeof(*dp_modules),
		    &dp_config->module_count
	    )) {
		LOG(ERROR, "failed to allocate memory for module %s", name);
		free(module);
		return -1;
	}

	struct dp_module *dp_module = dp_modules + dp_config->module_count - 1;

	strtcpy(dp_module->name, module->name, sizeof(dp_module->name));
	dp_module->handler = module->handler;
	dp_module->commit_handler = module->commit_handler;
	dp_module->release_handler = module->release_handler;
	dp_module->release_ectx_handler = module->release_ectx_handler;
	dp_module->commit_ectx_handler = module->commit_ectx_handler;
	dp_module->prepared_size = module->prepared_size;

	SET_OFFSET_OF(&dp_config->dp_modules, dp_modules);

	free(module);

	return 0;
}

int
dp_load_device(struct dp_config *dp_config, void *bin_hndl, const char *name) {
	LOG(INFO, "load device %s", name);
	char loader_name[128];
	snprintf(loader_name, sizeof(loader_name), "%s%s", "new_device_", name);
	device_load_handler loader =
		(device_load_handler)dlsym(bin_hndl, loader_name);
	if (loader == NULL) {
		LOG(ERROR, "failed to load dyn symbol %s", loader_name);
		return -1;
	}
	struct device *device = loader();
	if (device == NULL) {
		LOG(ERROR, "device constructor %s returned NULL", loader_name);
		return -1;
	}

	struct dp_device *dp_devices = ADDR_OF(&dp_config->dp_devices);
	if (mem_array_expand_exp(
		    &dp_config->memory_context,
		    (void **)&dp_devices,
		    sizeof(*dp_devices),
		    &dp_config->device_count
	    )) {
		LOG(ERROR, "failed to allocate memory for device %s", name);
		free(device);
		return -1;
	}

	struct dp_device *dp_device = dp_devices + dp_config->device_count - 1;

	strtcpy(dp_device->name, device->name, sizeof(dp_device->name));
	dp_device->input_handler = device->input_handler;
	dp_device->output_handler = device->output_handler;
	dp_device->commit_handler = device->commit_handler;
	dp_device->release_handler = device->release_handler;
	dp_device->commit_ectx_handler = device->commit_ectx_handler;
	dp_device->release_ectx_handler = device->release_ectx_handler;

	SET_OFFSET_OF(&dp_config->dp_devices, dp_devices);

	free(device);

	return 0;
}
