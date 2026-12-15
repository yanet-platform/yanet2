#pragma once

#include "lib/dataplane/config/zone.h"

struct packet *
worker_packet_alloc(struct dp_worker *worker);

// Copy a packet into one fresh mbuf and split its recirculation credits.
//
// The source keeps the odd credit so best-effort mirroring cannot consume it.
// If the packet does not fit or allocation fails, return NULL and leave
// the source unchanged.
struct packet *
worker_clone_packet(
	struct dp_worker *dp_worker,
	struct packet *packet,
	uint16_t packet_recirc_limit
);

// Deep-copy a frame prefix with the same credit split and failure rules.
//
// A request past the end of the frame copies the whole frame. The copy
// must fit in one mbuf without further truncation.
struct packet *
worker_clone_packet_prefix(
	struct dp_worker *dp_worker,
	struct packet *packet,
	uint16_t packet_recirc_limit,
	uint32_t length
);

void
worker_packet_free(struct packet *packet);
