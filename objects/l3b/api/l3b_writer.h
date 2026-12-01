#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <time.h>

#include "l3b_accepted_snapshot.h"
#include "l3b_arena.h"

/* Block 12: the single writer domain and the provisioned permit registry.
 *
 * Block 12 is one role arena. Its first record is the writer domain, which
 * names the epoch, the owning incarnation and every fixed-capacity region after
 * it. The permit registry follows, then one mutation slot per configured
 * capacity. Nothing here allocates: every capacity is provisioned by the
 * assignment before the instance exists, and a startup that cannot hold the
 * configured arrays must fail rather than shrink them.
 *
 * The writer domain is single-writer by contract. Every cursor below is plain
 * read/compute/store under that domain invariant, never a compare/exchange
 * loop pretending to be lock-free. */

#define L3B_WRITER_ARENA_FORMAT UINT64_C(0x5752444d00000001)
#define L3B_WRITER_ARENA_ROLE UINT32_C(12)
#define L3B_WRITER_ARENA_BLOCK 12u
#define L3B_WRITER_DOMAIN_FORMAT_V1 UINT32_C(0x5752444d)
#define L3B_PERMIT_REGISTRY_FORMAT_V1 UINT32_C(0x5045524d)

/* 16384 is a cap, not a startup minimum. */
#define L3B_PERMIT_LIMIT 16384u

/* One issued grant is exactly 32 bytes: the native-endian registry slot in
 * bytes 0..3 and CSPRNG output in bytes 4..31. */
#define L3B_PERMIT_TOKEN_BYTES 32u
#define L3B_PERMIT_ENTROPY_BYTES 28u

/* The request field accepts the frozen opaque 1..256-byte domain. */
#define L3B_PERMIT_REQUEST_MAX 256u

/* Every grant has this exact lifetime; valid_for_ms is always this value. */
#define L3B_PERMIT_LIFETIME_MS UINT64_C(300000)
#define L3B_PERMIT_VALID_FOR_MS UINT32_C(300000)

/* The sealed size of one mutation slot; l3b_journal.h asserts it. */
#define L3B_MUTATION_SLOT_BYTES 688u

enum {
	L3B_PERMIT_FREE = 0,
	L3B_PERMIT_LIVE = 1,
	L3B_PERMIT_CONSUMED = 2,
};

/* What a permit request turned into.
 *
 * These are the authority-side classifications. The service maps them onto the
 * gRPC status codes: InvalidArgument for the request field itself, Aborted for
 * a well-shaped value that matches no live grant, Unavailable when the clock or
 * the expiry cannot be represented. */
enum l3b_permit_check {
	L3B_PERMIT_ACCEPTED = 0,
	L3B_PERMIT_INVALID_ARGUMENT,
	L3B_PERMIT_ABORTED,
	L3B_PERMIT_UNAVAILABLE,
};

enum l3b_permit_issue_result {
	L3B_PERMIT_ISSUED = 0,
	L3B_PERMIT_ISSUE_FULL,
	L3B_PERMIT_ISSUE_UNAVAILABLE,
	L3B_PERMIT_ISSUE_INVALID,
};

/* One grant binds everything the create will be checked against, including the
 * absence interval it belongs to. */
struct l3b_permit_grant_v1 {
	uint8_t token[L3B_PERMIT_TOKEN_BYTES];
	struct l3b_accepted_name name;
	uint64_t kind;
	uint64_t instance;
	uint64_t epoch;
	uint64_t owner;
	uint64_t absence_start;
	uint64_t absence_end;
	uint64_t expires;
	uint64_t state;
};

struct l3b_permit_registry_v1 {
	struct l3b_arena_record record;
	uint64_t capacity;
	uint64_t next;
	uint64_t issued;
	/* Accepting a create fences every grant of a preceding absence interval
	 * through this single word. */
	uint64_t consumed_absence_end;
};

struct l3b_writer_domain_v1 {
	struct l3b_arena_record record;
	uint64_t epoch;
	uint64_t owner_incarnation;
	uint64_t sequence;
	uint64_t active_operation;
	struct l3b_allocation_ref accepted_root;
	uint64_t permit_capacity;
	uint64_t mutation_slots;
	uint64_t permit_offset;
	uint64_t mutation_offset;
};

_Static_assert(sizeof(struct l3b_permit_grant_v1) == 176, "permit grant size");
_Static_assert(
	sizeof(struct l3b_writer_domain_v1) == 112, "writer domain size"
);
_Static_assert(
	offsetof(struct l3b_writer_domain_v1, permit_offset) == 96,
	"writer domain permit offset position"
);

struct l3b_writer_layout {
	uint64_t registry_bytes;
	uint64_t grants_bytes;
	uint64_t mutation_offset;
	uint64_t total_bytes;
};

/* Compute the exact sealed block-12 layout. */
static inline bool
l3b_writer_layout(
	uint64_t permit_capacity,
	uint64_t mutation_slots,
	struct l3b_writer_layout *layout
) {
	if (layout == NULL || permit_capacity == 0 ||
	    permit_capacity > L3B_PERMIT_LIMIT || mutation_slots == 0) {
		return false;
	}
	const uint64_t registry_offset = sizeof(struct l3b_role_arena) +
					 sizeof(struct l3b_writer_domain_v1);
	const uint64_t registry_bytes = sizeof(struct l3b_permit_registry_v1);
	if (registry_offset > UINT64_MAX - registry_bytes) {
		return false;
	}
	const uint64_t grants_offset = registry_offset + registry_bytes;
	if (permit_capacity >
	    (UINT64_MAX - grants_offset) / sizeof(struct l3b_permit_grant_v1)) {
		return false;
	}
	const uint64_t grants_bytes =
		permit_capacity * sizeof(struct l3b_permit_grant_v1);
	const uint64_t grants_end = grants_offset + grants_bytes;
	const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
	if (grants_end > UINT64_MAX - (alignment - 1)) {
		return false;
	}
	const uint64_t mutation_offset =
		(grants_end + alignment - 1) / alignment * alignment;
	if (mutation_slots >
	    (UINT64_MAX - mutation_offset) / L3B_MUTATION_SLOT_BYTES) {
		return false;
	}
	const uint64_t total_bytes =
		mutation_offset + mutation_slots * L3B_MUTATION_SLOT_BYTES;
	if (total_bytes > UINT32_MAX) {
		return false;
	}

	*layout = (struct l3b_writer_layout){
		.registry_bytes = registry_bytes,
		.grants_bytes = grants_bytes,
		.mutation_offset = mutation_offset,
		.total_bytes = total_bytes,
	};

	return true;
}

/* Return the exact arena size, or zero for invalid capacities. */
static inline uint64_t
l3b_writer_arena_bytes(uint64_t permit_capacity, uint64_t mutation_slots) {
	struct l3b_writer_layout layout;
	if (!l3b_writer_layout(permit_capacity, mutation_slots, &layout)) {
		return 0;
	}

	return layout.total_bytes;
}

/* Resolve the writer domain of an initialized block-12 role arena. */
static inline struct l3b_writer_domain_v1 *
l3b_writer_domain(const struct l3b_role_arena *arena) {
	if (arena == NULL || arena->format != L3B_WRITER_ARENA_FORMAT ||
	    arena->role != L3B_WRITER_ARENA_ROLE ||
	    arena->append_offset <
		    sizeof(struct l3b_role_arena) +
			    sizeof(struct l3b_writer_domain_v1) ||
	    arena->append_offset > arena->bytes) {
		return NULL;
	}
	struct l3b_writer_domain_v1 *domain =
		(void *)((char *)arena + sizeof(struct l3b_role_arena));
	struct l3b_writer_layout layout;
	if (domain->record.format != L3B_WRITER_DOMAIN_FORMAT_V1 ||
	    domain->record.bytes != sizeof(*domain) ||
	    domain->permit_offset != sizeof(struct l3b_role_arena) ||
	    !l3b_writer_layout(
		    domain->permit_capacity, domain->mutation_slots, &layout
	    ) ||
	    domain->mutation_offset != layout.mutation_offset ||
	    arena->append_offset != layout.total_bytes ||
	    layout.total_bytes > arena->bytes) {
		return NULL;
	}

	return domain;
}

/* Initialize block 12 for one epoch. */
static inline bool
l3b_writer_domain_init(
	struct l3b_role_arena *arena,
	uint64_t epoch,
	uint64_t owner_incarnation,
	uint64_t permit_capacity,
	uint64_t mutation_slots
) {
	struct l3b_writer_layout layout;
	if (arena == NULL || epoch == 0 || owner_incarnation == 0 ||
	    arena->format != L3B_WRITER_ARENA_FORMAT ||
	    arena->role != L3B_WRITER_ARENA_ROLE ||
	    arena->append_offset != sizeof(struct l3b_role_arena) ||
	    !l3b_writer_layout(permit_capacity, mutation_slots, &layout) ||
	    layout.total_bytes > arena->bytes) {
		return false;
	}
	const uint64_t permit_offset = sizeof(struct l3b_role_arena);

	struct l3b_writer_domain_v1 *domain =
		(void *)((char *)arena + permit_offset);
	*domain = (struct l3b_writer_domain_v1){0};
	domain->record.bytes = sizeof(*domain);
	domain->epoch = epoch;
	domain->owner_incarnation = owner_incarnation;
	domain->permit_capacity = permit_capacity;
	domain->mutation_slots = mutation_slots;
	domain->permit_offset = permit_offset;
	domain->mutation_offset = layout.mutation_offset;

	struct l3b_permit_registry_v1 *registry =
		(void *)((char *)arena + permit_offset +
			 sizeof(struct l3b_writer_domain_v1));
	*registry = (struct l3b_permit_registry_v1){0};
	registry->record.bytes = layout.registry_bytes + layout.grants_bytes;
	registry->capacity = permit_capacity;

	/* Formats and the append cursor are the seal. */
	__atomic_store_n(
		&registry->record.format,
		L3B_PERMIT_REGISTRY_FORMAT_V1,
		__ATOMIC_SEQ_CST
	);
	__atomic_store_n(
		&domain->record.format,
		L3B_WRITER_DOMAIN_FORMAT_V1,
		__ATOMIC_SEQ_CST
	);
	__atomic_store_n(
		&arena->append_offset, layout.total_bytes, __ATOMIC_SEQ_CST
	);

	return true;
}

/* Resolve the provisioned permit registry. */
static inline struct l3b_permit_registry_v1 *
l3b_permit_registry(
	struct l3b_role_arena *arena, const struct l3b_writer_domain_v1 *domain
) {
	if (arena == NULL || domain == NULL ||
	    domain != l3b_writer_domain(arena) ||
	    domain->permit_capacity == 0 ||
	    domain->permit_capacity > L3B_PERMIT_LIMIT) {
		return NULL;
	}
	struct l3b_permit_registry_v1 *registry =
		(void *)((char *)arena + domain->permit_offset +
			 sizeof(struct l3b_writer_domain_v1));
	const uint64_t expected =
		sizeof(*registry) +
		registry->capacity * sizeof(struct l3b_permit_grant_v1);
	if (registry->record.format != L3B_PERMIT_REGISTRY_FORMAT_V1 ||
	    registry->capacity != domain->permit_capacity ||
	    registry->record.bytes != expected) {
		return NULL;
	}

	return registry;
}

/* Grants follow the registry header. */
static inline struct l3b_permit_grant_v1 *
l3b_permit_grants(const struct l3b_permit_registry_v1 *registry) {
	return (void *)((char *)registry + sizeof(*registry));
}

static inline bool
l3b_writer_monotonic_ms(uint64_t *now) {
	struct timespec time;
	if (now == NULL || clock_gettime(CLOCK_MONOTONIC, &time) != 0 ||
	    time.tv_sec < 0 ||
	    (uint64_t)time.tv_sec > (UINT64_MAX - 999) / 1000) {
		return false;
	}
	*now = (uint64_t)time.tv_sec * 1000 + (uint64_t)time.tv_nsec / 1000000;

	return true;
}

/* The request field accepts 1..256 opaque bytes and nothing else. */
static inline bool
l3b_permit_request_valid(size_t request_bytes) {
	return request_bytes >= 1 && request_bytes <= L3B_PERMIT_REQUEST_MAX;
}

/* Issue one grant at an explicit time and with explicit entropy.
 *
 * This is the only issuance path; the public wrapper supplies the clock and the
 * CSPRNG. Expiry is a checked uint64 addition: an unrepresentable expiry issues
 * nothing rather than wrapping into the past. A live grant is never evicted. */
static inline enum l3b_permit_issue_result
l3b_permit_issue_at(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t epoch,
	uint64_t instance,
	uint64_t owner,
	uint64_t kind,
	const struct l3b_accepted_name *name,
	uint64_t absence_start,
	uint64_t absence_end,
	uint64_t now,
	const uint8_t *entropy,
	uint8_t *token
) {
	struct l3b_permit_registry_v1 *registry =
		l3b_permit_registry(arena, domain);
	if (registry == NULL || token == NULL || entropy == NULL ||
	    epoch == 0 || epoch != domain->epoch || owner == 0 ||
	    instance == 0 || name == NULL || !l3b_accepted_name_valid(name) ||
	    absence_end < absence_start) {
		return L3B_PERMIT_ISSUE_INVALID;
	}
	if (now > UINT64_MAX - L3B_PERMIT_LIFETIME_MS) {
		return L3B_PERMIT_ISSUE_UNAVAILABLE;
	}
	struct l3b_permit_grant_v1 *grants = l3b_permit_grants(registry);
	for (uint64_t scan = 0; scan < registry->capacity; ++scan) {
		const uint64_t index =
			(registry->next + scan) % registry->capacity;
		struct l3b_permit_grant_v1 *grant = grants + index;
		if (__atomic_load_n(&grant->state, __ATOMIC_SEQ_CST) ==
			    L3B_PERMIT_LIVE &&
		    __atomic_load_n(&grant->expires, __ATOMIC_SEQ_CST) > now) {
			continue;
		}
		__atomic_store_n(
			&grant->state, L3B_PERMIT_FREE, __ATOMIC_SEQ_CST
		);
		uint32_t slot = (uint32_t)index;
		memcpy(token, &slot, sizeof(slot));
		memcpy(token + sizeof(slot), entropy, L3B_PERMIT_ENTROPY_BYTES);
		memcpy(grant->token, token, L3B_PERMIT_TOKEN_BYTES);
		grant->name = *name;
		grant->kind = kind;
		grant->instance = instance;
		grant->epoch = epoch;
		grant->owner = owner;
		grant->absence_start = absence_start;
		grant->absence_end = absence_end;
		grant->expires = now + L3B_PERMIT_LIFETIME_MS;
		__atomic_store_n(
			&grant->state, L3B_PERMIT_LIVE, __ATOMIC_SEQ_CST
		);
		registry->next = (index + 1) % registry->capacity;
		__atomic_add_fetch(&registry->issued, 1, __ATOMIC_SEQ_CST);

		return L3B_PERMIT_ISSUED;
	}

	return L3B_PERMIT_ISSUE_FULL;
}

/* Find the grant a request names, or NULL.
 *
 * Every binding must match and the grant must belong to an interval that is not
 * fenced by an acceptance. A request shorter or longer than the issued 32 bytes
 * is well shaped but cannot name a grant, so it is `Aborted` rather than
 * `InvalidArgument`. */
static inline struct l3b_permit_grant_v1 *
l3b_permit_find(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	const uint8_t *request,
	size_t request_bytes,
	uint64_t kind,
	const struct l3b_accepted_name *name,
	uint64_t instance,
	uint64_t epoch,
	uint64_t absence_start,
	uint64_t absence_end,
	uint64_t now,
	enum l3b_permit_check *result
) {
	struct l3b_permit_registry_v1 *registry =
		l3b_permit_registry(arena, domain);
	if (result != NULL) {
		*result = L3B_PERMIT_ABORTED;
	}
	if (!l3b_permit_request_valid(request_bytes)) {
		if (result != NULL) {
			*result = L3B_PERMIT_INVALID_ARGUMENT;
		}
		return NULL;
	}
	if (registry == NULL || request == NULL || name == NULL ||
	    request_bytes != L3B_PERMIT_TOKEN_BYTES || epoch != domain->epoch) {
		return NULL;
	}
	uint32_t slot;
	memcpy(&slot, request, sizeof(slot));
	if (slot >= registry->capacity) {
		return NULL;
	}
	struct l3b_permit_grant_v1 *grant = l3b_permit_grants(registry) + slot;
	const uint64_t fence = __atomic_load_n(
		&registry->consumed_absence_end, __ATOMIC_SEQ_CST
	);
	if (__atomic_load_n(&grant->state, __ATOMIC_SEQ_CST) !=
		    L3B_PERMIT_LIVE ||
	    memcmp(grant->token, request, L3B_PERMIT_TOKEN_BYTES) != 0 ||
	    grant->kind != kind || grant->instance != instance ||
	    grant->epoch != epoch ||
	    memcmp(&grant->name, name, sizeof(*name)) != 0 ||
	    grant->absence_start != absence_start ||
	    grant->absence_end != absence_end ||
	    (absence_end != 0 && absence_end <= fence) ||
	    grant->expires <= now) {
		return NULL;
	}
	if (result != NULL) {
		*result = L3B_PERMIT_ACCEPTED;
	}

	return grant;
}

/* Check a permit request without consuming it. */
static inline enum l3b_permit_check
l3b_permit_check(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	const uint8_t *request,
	size_t request_bytes,
	uint64_t kind,
	const struct l3b_accepted_name *name,
	uint64_t instance,
	uint64_t epoch,
	uint64_t absence_start,
	uint64_t absence_end,
	uint64_t now
) {
	enum l3b_permit_check result = L3B_PERMIT_ABORTED;
	(void)l3b_permit_find(
		arena,
		domain,
		request,
		request_bytes,
		kind,
		name,
		instance,
		epoch,
		absence_start,
		absence_end,
		now,
		&result
	);

	return result;
}

/* Consume one permit at acceptance.
 *
 * The fence is a single atomic word: publishing the accepted absence interval
 * invalidates this grant and every grant of a preceding interval at once, so a
 * reader can never observe a partially invalidated registry. Grants of the same
 * interval keep their own validity; each one is consumed separately. */
static inline bool
l3b_permit_consume(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	const uint8_t *request,
	size_t request_bytes,
	uint64_t kind,
	const struct l3b_accepted_name *name,
	uint64_t instance,
	uint64_t epoch,
	uint64_t absence_start,
	uint64_t absence_end,
	uint64_t now
) {
	enum l3b_permit_check result = L3B_PERMIT_ABORTED;
	struct l3b_permit_grant_v1 *grant = l3b_permit_find(
		arena,
		domain,
		request,
		request_bytes,
		kind,
		name,
		instance,
		epoch,
		absence_start,
		absence_end,
		now,
		&result
	);
	if (grant == NULL || result != L3B_PERMIT_ACCEPTED) {
		return false;
	}
	struct l3b_permit_registry_v1 *registry =
		l3b_permit_registry(arena, domain);
	if (registry == NULL) {
		return false;
	}
	/* Fence first: one store, and everything of a preceding interval is
	 * out. The writer domain is single-writer, so this is a plain max
	 * update. */
	const uint64_t fence = absence_end == 0 ? 0 : absence_end - 1;
	if (registry->consumed_absence_end < fence) {
		__atomic_store_n(
			&registry->consumed_absence_end, fence, __ATOMIC_SEQ_CST
		);
	}
	__atomic_store_n(&grant->state, L3B_PERMIT_CONSUMED, __ATOMIC_SEQ_CST);

	return true;
}

/* Invalidate every grant of an owner that no longer holds the domain. */
static inline uint64_t
l3b_permit_invalidate_owner(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t owner
) {
	struct l3b_permit_registry_v1 *registry =
		l3b_permit_registry(arena, domain);
	if (registry == NULL || owner == 0) {
		return 0;
	}
	struct l3b_permit_grant_v1 *grants = l3b_permit_grants(registry);
	uint64_t invalidated = 0;
	for (uint64_t index = 0; index < registry->capacity; ++index) {
		struct l3b_permit_grant_v1 *grant = grants + index;
		if (__atomic_load_n(&grant->state, __ATOMIC_SEQ_CST) !=
			    L3B_PERMIT_LIVE ||
		    grant->owner != owner) {
			continue;
		}
		uint64_t expected = L3B_PERMIT_LIVE;
		if (__atomic_compare_exchange_n(
			    &grant->state,
			    &expected,
			    L3B_PERMIT_FREE,
			    false,
			    __ATOMIC_SEQ_CST,
			    __ATOMIC_SEQ_CST
		    )) {
			invalidated++;
		}
	}

	return invalidated;
}
