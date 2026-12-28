#pragma once

#include <stdbool.h>
#include <stdint.h>

struct module_ectx;
struct cp_module;
struct packet;

// The distributor supplies only validated quote fields and projected
// identities.
struct l3b_quote {
	uint8_t family;
	uint8_t protocol;
	uint16_t client_port;
	uint16_t service_port;
	const uint8_t *client;
	const uint8_t *vip;
	const uint8_t *module_incarnation;
	const uint8_t *vs_incarnation;
};

enum l3b_distribution {
	L3B_UNPROVABLE,
	L3B_ABSENT,
	L3B_AMBIGUOUS,
	L3B_STALE,
	L3B_INDETERMINATE,
	L3B_NOT_OWNED,
	L3B_OWNED,
};

// Only the client and ports vary within a binding. The worker keeps them
// before the frame until the selected L3B position consumes the handoff.
struct reverse_handoff {
	uint32_t module;
	uint32_t rule;
	uint16_t client_port;
	uint16_t service_port;
	uint8_t client[16];
};

int
l3b_prepare_ownership(struct module_ectx *source, struct cp_module *module);

bool
l3b_distribution_ready(const struct module_ectx *source);

enum l3b_distribution
l3b_distribute_error(
	struct module_ectx *source,
	struct packet *packet,
	const struct l3b_quote *quote,
	uint64_t now_ms
);
