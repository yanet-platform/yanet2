#pragma once
#include <time.h>

// Only accessed under the instance's tuple right (or exclusive closed owner).
// Records never escape that section; no per-issuer cache or outstanding reader
// pins.
enum { permit_limit = 16384 };
static bool
permit_take(struct tuple_domain *d, uint64_t owner) {
	uint64_t idle = 0;
	return __atomic_compare_exchange_n(
		&d->owner,
		&idle,
		owner,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}
struct create_grant {
	uint64_t expires, epoch, owner;
	uint8_t token[32];
	uint32_t kind;
	struct l3b_name name;
};
enum {
	create_grant_epoch_offset = offsetof(struct create_grant, epoch),
	create_grant_owner_offset = offsetof(struct create_grant, owner),
	create_grant_token_offset = offsetof(struct create_grant, token),
};
struct create_registry {
	uint64_t next;
	struct create_grant grants[permit_limit];
};
static struct create_registry *
registry(struct tuple_domain *d, uint64_t bytes) {
	return d && bytes >= sizeof(*d) + sizeof(struct pair_manifest) +
					       sizeof(struct create_registry)
		       ? (void *)((struct pair_manifest *)(d + 1) + 1)
		       : NULL;
}
static bool
monotonic_ms(uint64_t *now) {
	struct timespec t;
	if (clock_gettime(CLOCK_MONOTONIC, &t) || t.tv_sec < 0 ||
	    (uint64_t)t.tv_sec > (UINT64_MAX - 999) / 1000) {
		return false;
	}
	*now = (uint64_t)t.tv_sec * 1000 + t.tv_nsec / 1000000;
	return true;
}
static int
issue_grant(
	struct create_registry *r,
	uint64_t epoch,
	uint64_t owner,
	uint32_t kind,
	const struct l3b_name *name,
	uint32_t lifetime,
	uint8_t *token
) {
	uint64_t now;
	if (!r || r->next >= permit_limit || !lifetime || !monotonic_ms(&now) ||
	    UINT64_MAX - now < lifetime) {
		return -1;
	}
	for (size_t n = 0; n < permit_limit; n++) {
		size_t i = (r->next + n) % permit_limit;
		struct create_grant *g = r->grants + i;
		if (g->expires > now) {
			continue;
		}
		uint32_t slot = (uint32_t)i;
		memcpy(token, &slot, sizeof(slot));
		g->epoch = epoch;
		g->owner = owner;
		g->kind = kind;
		g->name = *name;
		memcpy(g->token, token, 32);
		g->expires = now + lifetime;
		r->next = (i + 1) % permit_limit;
		return 1;
	}
	return 0;
}
static bool
live_grant(
	struct create_registry *r,
	const uint8_t *token,
	uint64_t epoch,
	uint64_t owner,
	uint32_t kind,
	const struct l3b_name *name,
	uint64_t now
) {
	uint32_t i;
	memcpy(&i, token, sizeof(i));
	if (i >= permit_limit) {
		return false;
	}
	const struct create_grant *g = r->grants + i;
	return g->expires > now && g->epoch == epoch && g->owner == owner &&
	       !memcmp(g->token, token, 32) && g->kind == kind &&
	       !memcmp(&g->name, name, sizeof(*name));
}
static void
invalidate_grants(
	struct create_registry *r,
	const struct l3b_name *svc,
	const struct l3b_name *vs
) {
	for (size_t i = 0; i < permit_limit; i++) {
		struct create_grant *g = r->grants + i;
		if (g->expires && ((g->kind == L3B_CATALOGUE_SERVICE &&
				    !memcmp(&g->name, svc, sizeof(*svc))) ||
				   (g->kind == L3B_CATALOGUE_VIRTUAL_SERVICE &&
				    !memcmp(&g->name, vs, sizeof(*vs))))) {
			g->expires = 0;
		}
	}
}
