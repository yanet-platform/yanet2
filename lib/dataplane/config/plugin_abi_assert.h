#pragma once

// Size tripwires for the structs a module .so exchanges with the dataplane
// binary across the plugin boundary.
//
// Both the dataplane binary and every plugin .so compile these assertions,
// so a layout change on either side of the boundary fails the build unless
// YANET_MODULE_ABI_VERSION in module.h is bumped to match.
//
// This is a size check only: it catches a struct that grew or shrank, not a
// same-size field reshuffle, so a reviewer must still bump the version on any
// layout change that keeps the size constant. When one of these fires, update
// the literal here and bump YANET_MODULE_ABI_VERSION in the same change.

#include "lib/controlplane/config/cp_module.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane/module/module.h"
#include "lib/dataplane/module/packet_front.h"
#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/pipeline/econtext.h"

_Static_assert(
	sizeof(struct module) == 112,
	"struct module size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct device) == 104,
	"struct device size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct dp_config) == 1432,
	"struct dp_config size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct packet) == 48,
	"struct packet size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct packet_front) == 112,
	"struct packet_front size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct cp_module) == 720,
	"struct cp_module size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct module_ectx) == 192,
	"struct module_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct module_object_link_ectx) == 32,
	"struct module_object_link_ectx size changed, bump "
	"YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct object_ectx) == 56,
	"struct object_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct pipeline_ectx) == 128,
	"struct pipeline_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
// What the worker reads of a pipeline ends within two cache lines; what
// follows is the control plane's.
_Static_assert(
	offsetof(struct pipeline_ectx, cp_pipeline) <=
		2 * YANET_CACHE_LINE_SIZE,
	"the worker's part of struct pipeline_ectx grew past two cache lines"
);
_Static_assert(
	sizeof(struct function_ectx) == 104,
	"struct function_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct chain_ectx) == 112,
	"struct chain_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
// What the worker reads of a chain of one module ends within one cache
// line.
_Static_assert(
	offsetof(struct chain_ectx, abs_modules) <= YANET_CACHE_LINE_SIZE,
	"the only module of struct chain_ectx no longer ends within one cache "
	"line"
);
_Static_assert(
	sizeof(struct device_entry_ectx) == 152,
	"struct device_entry_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
// What the worker reads of a device entry of one pipeline ends within
// two cache lines; what follows is the control plane's. An entry of
// several pipelines reads its hash map behind them.
_Static_assert(
	offsetof(struct device_entry_ectx, device_ectx) <=
		2 * YANET_CACHE_LINE_SIZE,
	"the worker's part of struct device_entry_ectx grew past two cache "
	"lines"
);
_Static_assert(
	sizeof(struct device_ectx) == 80,
	"struct device_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct config_gen_ectx) == 296,
	"struct config_gen_ectx size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct dp_worker) == 184,
	"struct dp_worker size changed, bump YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct dp_worker_assignment) == 12,
	"struct dp_worker_assignment size changed, bump "
	"YANET_MODULE_ABI_VERSION"
);
_Static_assert(
	sizeof(struct dp_port) == 128,
	"struct dp_port size changed, bump YANET_MODULE_ABI_VERSION"
);
