#pragma once
#include "lib/controlplane/config/cp_module.h"
#include "lib/dataplane/packet/trafgen_replay.h"
struct trafgen_module_config {
	struct cp_module cp_module;
	struct trafgen_replay replay;
};
