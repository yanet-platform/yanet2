#pragma once
#include "lib/controlplane/config/zone.h"
#include "lib/dataplane/packet/vxlan_tunnel.h"
struct cp_device_vxlan {
	struct cp_device cp_device;
	struct vxlan_tunnel tunnel;
};
