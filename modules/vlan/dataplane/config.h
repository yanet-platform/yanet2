#pragma once

#include "lib/controlplane/config/cp_module.h"
#include <stdint.h>

struct vlan_module_config {
	struct cp_module cp_module;
	// Zero removes the outer tag. Otherwise write the full tag control
	// field.
	uint16_t tci;
};
