#include "dataplane.h"
#include "config.h"

#include <stdio.h>
#include <stdlib.h>

#include "common/container_of.h"
#include "lib/dataplane/packet/vxlan_process.h"
#include "lib/dataplane/pipeline/econtext.h"

static void
vxlan_handle_packets(
	struct dp_worker *worker,
	struct module_ectx *ctx,
	struct packet_front *front
) {
	(void)worker;
	const struct vxlan_module_config *config = container_of(
		ctx->abs_cp_module, struct vxlan_module_config, cp_module
	);
	if (config->encapsulate) {
		vxlan_encap(&config->tunnel, front);
	} else {
		vxlan_decap(&config->tunnel, front);
	}
}

struct module *
new_module_vxlan() {
	struct module *module = calloc(1, sizeof(*module));
	if (module == NULL) {
		return NULL;
	}
	snprintf(module->name, sizeof(module->name), "%s", "vxlan");
	module->handler = vxlan_handle_packets;
	return module;
}
