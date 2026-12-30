#include "dataplane.h"
#include "config.h"

#include <stdio.h>
#include <stdlib.h>

#include "common/container_of.h"
#include "lib/dataplane/packet/vlan_rewrite.h"
#include "lib/dataplane/pipeline/econtext.h"

static void
vlan_handle_packets(
	struct dp_worker *worker,
	struct module_ectx *ctx,
	struct packet_front *front
) {
	(void)worker;
	const struct vlan_module_config *config = container_of(
		ctx->abs_cp_module, struct vlan_module_config, cp_module
	);
	const uint32_t id = ctx->module_device_id;
	if (id != 0 && id < config->cp_module.device_count) {
		const uint16_t *tags = (const uint16_t *)(config + 1);
		vlan_rewrite(front, tags[id - 1]);
	} else if (config->passthrough) {
		packet_front_pass(front);
	} else {
		vlan_rewrite(front, config->tci);
	}
}

struct module *
new_module_vlan() {
	struct module *module = calloc(1, sizeof(*module));
	if (module == NULL) {
		return NULL;
	}
	snprintf(module->name, sizeof(module->name), "%s", "vlan");
	module->handler = vlan_handle_packets;
	return module;
}
