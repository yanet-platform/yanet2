#pragma once

#include <stdint.h>

#include "lib/controlplane/config/zone.h"

/*
 * Shared-memory configuration of one vxlan device instance.
 *
 * The VNI and destination port use host byte order, IP addresses use
 * network byte order, and MAC addresses are raw wire bytes. Padding keeps
 * the shared-memory layout deterministic.
 */
struct cp_device_vxlan {
	struct cp_device cp_device;
	uint32_t vni;
	uint16_t dst_port;
	uint16_t pad;
	uint8_t src_mac[6];
	uint8_t dst_mac[6];
	uint32_t src_ip;
	uint32_t dst_ip;
};
