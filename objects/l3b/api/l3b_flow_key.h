#pragma once

#include <netinet/in.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

/*
 * The complete network identity inside a single ABI 2 VS incarnation.
 *
 * IPv4 addresses occupy the first four bytes, with a zero tail. Both port
 * arrays are zero when absent; presence distinguishes them from port zero.
 * Explicit byte arrays make whole-key equality independent of host byte
 * order and alignment. This is not the selector hash byte format.
 */
struct l3b_flow_key {
	uint8_t family;
	uint8_t transport;
	uint8_t port_present;
	uint8_t reserved;
	uint8_t client[16];
	uint8_t vip[16];
	uint8_t src_port_be[2];
	uint8_t dst_port_be[2];
};

_Static_assert(sizeof(struct l3b_flow_key) == 40, "l3b flow key size");
_Static_assert(_Alignof(struct l3b_flow_key) == 1, "l3b flow key alignment");
_Static_assert(offsetof(struct l3b_flow_key, client) == 4, "l3b client offset");
_Static_assert(offsetof(struct l3b_flow_key, vip) == 20, "l3b VIP offset");
_Static_assert(
	offsetof(struct l3b_flow_key, src_port_be) == 36,
	"l3b source port offset"
);
_Static_assert(
	offsetof(struct l3b_flow_key, dst_port_be) == 38,
	"l3b destination port offset"
);

/*
 * Encode a validated client-to-VIP tuple independently of selector hashing.
 *
 * The output and both address buffers must be valid. Addresses contain four
 * or sixteen network-order bytes according to family. The optional port bytes
 * contain the client port followed by the VIP port; NULL omits both ports.
 */
static inline bool
l3b_flow_key_set(
	struct l3b_flow_key *out,
	uint8_t family,
	uint8_t transport,
	const uint8_t *client,
	const uint8_t *vip,
	const uint8_t ports_be[4]
) {
	if (family != 4 && family != 6) {
		return false;
	}
	if (transport != IPPROTO_TCP && transport != IPPROTO_UDP) {
		return false;
	}
	struct l3b_flow_key key = {
		.family = family,
		.transport = transport,
		.port_present = ports_be != NULL,
	};
	size_t address_bytes = family == 4 ? 4 : 16;
	memcpy(key.client, client, address_bytes);
	memcpy(key.vip, vip, address_bytes);
	if (ports_be != NULL) {
		memcpy(key.src_port_be, ports_be, sizeof(key.src_port_be));
		memcpy(key.dst_port_be,
		       ports_be + sizeof(key.src_port_be),
		       sizeof(key.dst_port_be));
	}
	*out = key;
	return true;
}
