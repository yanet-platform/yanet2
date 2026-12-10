#pragma once

#include "lib/dataplane/config/zone.h"

struct packet *
worker_packet_alloc(struct dp_worker *worker);

// Deep-copy a packet and partition its remaining recirculation credits.
//
// The source keeps the odd credit so best-effort mirroring cannot consume it.
// Allocation failure leaves the source packet unchanged.
struct packet *
worker_clone_packet(
	struct dp_worker *dp_worker,
	struct packet *packet,
	uint16_t packet_recirc_limit
);

// Deep-copy up to the requested frame prefix with the same credit split.
//
// A length past the end of the packet gives the whole packet: the copy
// never fails on a length, it only runs out of packet. A caller that
// needs an exact prefix bounds the length itself.
struct packet *
worker_clone_packet_prefix(
	struct dp_worker *dp_worker,
	struct packet *packet,
	uint16_t packet_recirc_limit,
	uint32_t length
);

void
worker_packet_free(struct packet *packet);
