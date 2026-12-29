#pragma once
#include "lib/controlplane/config/cp_module.h"
#include "lib/dataplane/packet/vxlan_tunnel.h"
struct vxlan_module_config {
	struct cp_module cp_module;
	struct vxlan_tunnel tunnel;
	uint8_t encapsulate;
};
