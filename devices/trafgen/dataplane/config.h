#pragma once
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/packet/trafgen_replay.h"
struct cp_device_trafgen {
	struct cp_device cp_device;
	struct trafgen_replay replay;
};
