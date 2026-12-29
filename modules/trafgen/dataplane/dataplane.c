#include "dataplane.h"
#include "config.h"

#include <stdio.h>
#include <stdlib.h>

#include "common/container_of.h"
#include "lib/dataplane/packet/trafgen_process.h"
#include "lib/dataplane/pipeline/econtext.h"

static void
trafgen_handle_packets(
	struct dp_worker *worker,
	struct module_ectx *ctx,
	struct packet_front *front
) {
	struct trafgen_module_config *config = container_of(
		ctx->abs_cp_module, struct trafgen_module_config, cp_module
	);
	trafgen_run(
		worker,
		&config->replay,
		front,
		ctx->abs_config_gen_ectx,
		module_ectx_current_entry(ctx)
	);
}

struct module *
new_module_trafgen() {
	struct module *module = calloc(1, sizeof(*module));
	if (module == NULL) {
		return NULL;
	}
	snprintf(module->name, sizeof(module->name), "%s", "trafgen");
	module->handler = trafgen_handle_packets;
	return module;
}
