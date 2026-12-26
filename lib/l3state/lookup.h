#pragma once

#include <stdint.h>

#include "l3state.h"
#include "lib/statemap/fwtable.h"

struct packet;

/*
 * Build a client-to-VIP key before encapsulation.
 *
 * The caller validates that the base IP and TCP or UDP headers fit in
 * the first segment. Both ports use host byte order.
 */
void
l3s_key_of_packet(
	struct packet *packet, bool ports_present, struct l3s_key *key
);
