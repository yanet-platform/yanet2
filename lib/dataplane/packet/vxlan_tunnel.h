#pragma once
#include <stdint.h>

// VNI and port use host order. IPv4 and MAC addresses hold wire bytes.
struct vxlan_tunnel {
	uint32_t vni;
	uint16_t dst_port;
	uint16_t pad;
	uint8_t src_mac[6];
	uint8_t dst_mac[6];
	uint32_t src_ip;
	uint32_t dst_ip;
};
