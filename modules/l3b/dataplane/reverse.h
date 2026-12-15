#pragma once

#include <stdbool.h>
#include <stdint.h>

struct module_ectx;
struct packet;
struct dp_worker;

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
	L3B_OWNED_DROP,
	L3B_OWNED_SENT,
};

// Even a projection miss requires an authoritative adjacent position.
bool
l3b_distribution_ready(const struct module_ectx *source);

enum l3b_distribution
l3b_distribute_error(
	struct dp_worker *worker,
	struct module_ectx *source,
	struct packet *packet,
	const struct l3b_quote *quote
);
