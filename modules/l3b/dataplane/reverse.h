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

// Resolve the delivery position in this worker's generation at commit.
int
l3b_bind_distributor(struct module_ectx *source, struct cp_module *module);

struct l3b_distribution_context {
	struct module_ectx *target;
};

bool
l3b_distribution_ready(const struct module_ectx *source);

enum l3b_distribution
l3b_distribute_error(
	struct module_ectx *source,
	struct packet *packet,
	const struct l3b_quote *quote
);
