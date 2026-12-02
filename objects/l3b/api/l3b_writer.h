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
#define L3B_TARGET_HEAD_FORMAT_V1 UINT32_C(0x54484731)
#define L3B_HEALTH_CONTROL_FORMAT_V1 UINT32_C(0x48435431)
#define L3B_HEALTH_RECORD_FORMAT_V1 UINT32_C(0x48524331)

/* The health control header carries its own operation identity so a reader can
 * tell it from a journal slot without a separate offset table. */
#define L3B_BLOCK12_HEALTH_OPERATION UINT64_C(0x42483132)

/* The five provisioned health arrays. */
#define L3B_HEALTH_ASSIGNMENT UINT64_C(1)
#define L3B_HEALTH_STREAM UINT64_C(2)
#define L3B_HEALTH_CHECKER UINT64_C(3)
#define L3B_HEALTH_OUTCOME UINT64_C(4)
#define L3B_HEALTH_OBLIGATION UINT64_C(5)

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

/* One stable, incarnation-bound ModuleConfig execution-target head.
 *
 * The slot identity never changes inside an epoch; update preserves it and
 * delete tombstones it. The publication sequence is even when stable. */
struct l3b_target_head_v1 {
	struct l3b_arena_record record;
	uint64_t slot_identity;
	uint64_t module_config_incarnation;
	uint64_t sequence;
	uint64_t state;
	struct l3b_allocation_ref target;
};

enum {
	L3B_TARGET_HEAD_UNUSED = 0,
	L3B_TARGET_HEAD_ACTIVE = 1,
	L3B_TARGET_HEAD_TOMBSTONED = 2,
};

/* One bounded health record: assignment, stream, checker history, outcome or
 * disable obligation. The kind is carried by `record.operation`; every array
 * shares the sealed record size so the layout stays one canonical computation.
 */
struct l3b_health_record_v1 {
	struct l3b_arena_record record;
	uint64_t activation;
	uint64_t sequence;
	uint64_t subject;
	uint64_t state;
	uint64_t deadline_ms;
	struct l3b_allocation_ref parent;
};

/* Block-12 health control: the configured capacities and the exact offsets of
 * the five fixed arrays. No array is addressed by a hand-computed literal. */
struct l3b_health_control_v1 {
	struct l3b_arena_record record;
	uint64_t total_bytes;
	uint64_t record_bytes;
	uint64_t assignments_offset;
	uint64_t assignments_capacity;
	uint64_t streams_offset;
	uint64_t streams_capacity;
	uint64_t checkers_offset;
	uint64_t checkers_capacity;
	uint64_t outcomes_offset;
	uint64_t outcomes_capacity;
	uint64_t obligations_offset;
	uint64_t obligations_capacity;
};

/* The restart-scoped capacities of block 12. One value per provisioned array;
 * they cannot change on reopen. */
struct l3b_block12_capacity {
	uint64_t permit_capacity;
	uint64_t mutation_slots;
	uint64_t target_heads;
	uint64_t health_assignments;
	uint64_t health_streams;
	uint64_t health_checkers;
	uint64_t health_outcomes;
	uint64_t health_obligations;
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
	uint64_t target_heads;
	uint64_t health_assignments;
	uint64_t health_streams;
	uint64_t health_checkers;
	uint64_t health_outcomes;
	uint64_t health_obligations;
	uint64_t permit_offset;
	uint64_t mutation_offset;
	uint64_t target_heads_offset;
	uint64_t health_offset;
};

_Static_assert(sizeof(struct l3b_permit_grant_v1) == 176, "permit grant size");
_Static_assert(
	sizeof(struct l3b_writer_domain_v1) == 176, "writer domain size"
);
_Static_assert(
	offsetof(struct l3b_writer_domain_v1, permit_offset) == 144,
	"writer domain permit offset position"
);
_Static_assert(sizeof(struct l3b_target_head_v1) == 80, "target head size");
_Static_assert(sizeof(struct l3b_health_record_v1) == 88, "health record size");
_Static_assert(
	sizeof(struct l3b_health_control_v1) == 128, "health control size"
);

struct l3b_writer_layout {
	uint64_t registry_bytes;
	uint64_t grants_bytes;
	uint64_t mutation_offset;
	uint64_t target_heads_offset;
	uint64_t health_offset;
	uint64_t total_bytes;
};

/* Checked aligned extent: refuse an unrepresentable offset or total. */
static inline bool
l3b_block12_extent(
	uint64_t base, uint64_t count, uint64_t record_bytes, uint64_t *end
) {
	if (record_bytes != 0 && count > (UINT64_MAX - base) / record_bytes) {
		return false;
	}

	*end = base + count * record_bytes;

	return true;
}

/* Compute the exact sealed block-12 layout.
 *
 * This is the only place block 12 is sized: role arena header, writer domain,
 * provisioned permit registry, the fixed mutation journal, the
 * incarnation-bound target heads and the health control header with its five
 * fixed arrays. Every capacity is restart-scoped, so nothing is provisioned
 * outside the computed total and no array can be appended behind the journal.
 */
static inline bool
l3b_writer_layout(
	const struct l3b_block12_capacity *capacity,
	struct l3b_writer_layout *layout
) {
	if (capacity == NULL || layout == NULL ||
	    capacity->permit_capacity == 0 ||
	    capacity->permit_capacity > L3B_PERMIT_LIMIT ||
	    capacity->mutation_slots == 0) {
		return false;
	}
	const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
	const uint64_t registry_offset = sizeof(struct l3b_role_arena) +
					 sizeof(struct l3b_writer_domain_v1);
	const uint64_t registry_bytes = sizeof(struct l3b_permit_registry_v1);
	if (registry_offset > UINT64_MAX - registry_bytes) {
		return false;
	}
	const uint64_t grants_offset = registry_offset + registry_bytes;
	const uint64_t grants_bytes =
		capacity->permit_capacity * sizeof(struct l3b_permit_grant_v1);
	uint64_t grants_end;
	if (!l3b_block12_extent(
		    grants_offset,
		    capacity->permit_capacity,
		    sizeof(struct l3b_permit_grant_v1),
		    &grants_end
	    )) {
		return false;
	}
	if (grants_end > UINT64_MAX - (alignment - 1)) {
		return false;
	}
	const uint64_t mutation_offset =
		(grants_end + alignment - 1) / alignment * alignment;
	uint64_t mutation_end;
	if (!l3b_block12_extent(
		    mutation_offset,
		    capacity->mutation_slots,
		    L3B_MUTATION_SLOT_BYTES,
		    &mutation_end
	    )) {
		return false;
	}
	if (mutation_end > UINT64_MAX - (alignment - 1)) {
		return false;
	}
	const uint64_t target_heads_offset =
		(mutation_end + alignment - 1) / alignment * alignment;
	uint64_t target_heads_end;
	if (!l3b_block12_extent(
		    target_heads_offset,
		    capacity->target_heads,
		    sizeof(struct l3b_target_head_v1),
		    &target_heads_end
	    )) {
		return false;
	}
	if (target_heads_end > UINT64_MAX - (alignment - 1)) {
		return false;
	}
	const uint64_t health_offset =
		(target_heads_end + alignment - 1) / alignment * alignment;
	const uint64_t record_bytes = sizeof(struct l3b_health_record_v1);
	uint64_t assignments_end;
	uint64_t streams_end;
	uint64_t checkers_end;
	uint64_t outcomes_end;
	uint64_t obligations_end;
	if (!l3b_block12_extent(
		    health_offset + sizeof(struct l3b_health_control_v1),
		    capacity->health_assignments,
		    record_bytes,
		    &assignments_end
	    ) ||
	    !l3b_block12_extent(
		    assignments_end,
		    capacity->health_streams,
		    record_bytes,
		    &streams_end
	    ) ||
	    !l3b_block12_extent(
		    streams_end,
		    capacity->health_checkers,
		    record_bytes,
		    &checkers_end
	    ) ||
	    !l3b_block12_extent(
		    checkers_end,
		    capacity->health_outcomes,
		    record_bytes,
		    &outcomes_end
	    ) ||
	    !l3b_block12_extent(
		    outcomes_end,
		    capacity->health_obligations,
		    record_bytes,
		    &obligations_end
	    )) {
		return false;
	}
	if (health_offset > UINT64_MAX - sizeof(struct l3b_health_control_v1)) {
		return false;
	}
	if (obligations_end > UINT32_MAX) {
		return false;
	}

	*layout = (struct l3b_writer_layout){
		.registry_bytes = registry_bytes,
		.grants_bytes = grants_bytes,
		.mutation_offset = mutation_offset,
		.target_heads_offset = target_heads_offset,
		.health_offset = health_offset,
		.total_bytes = obligations_end,
	};

	return true;
}

/* Return the exact arena size, or zero for invalid capacities. */
static inline uint64_t
l3b_writer_arena_bytes(const struct l3b_block12_capacity *capacity) {
	struct l3b_writer_layout layout;
	if (!l3b_writer_layout(capacity, &layout)) {
		return 0;
	}

	return layout.total_bytes;
}

/* Rebuild the capacity block a resolved domain was provisioned from. */
static inline void
l3b_block12_capacity_of(
	const struct l3b_writer_domain_v1 *domain,
	struct l3b_block12_capacity *capacity
) {
	*capacity = (struct l3b_block12_capacity){
		.permit_capacity = domain->permit_capacity,
		.mutation_slots = domain->mutation_slots,
		.target_heads = domain->target_heads,
		.health_assignments = domain->health_assignments,
		.health_streams = domain->health_streams,
		.health_checkers = domain->health_checkers,
		.health_outcomes = domain->health_outcomes,
		.health_obligations = domain->health_obligations,
	};
}

/* Resolve the writer domain of an initialized block-12 role arena.
 *
 * The arena is accepted only when its append cursor is the exact recomputed
 * total: a layout that provisioned a different number of journal slots, target
 * heads or health arrays is refused rather than read shifted. */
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
	if (domain->record.format != L3B_WRITER_DOMAIN_FORMAT_V1 ||
	    domain->record.bytes != sizeof(*domain) ||
	    domain->permit_offset != sizeof(struct l3b_role_arena)) {
		return NULL;
	}
	struct l3b_block12_capacity capacity;
	l3b_block12_capacity_of(domain, &capacity);
	struct l3b_writer_layout layout;
	if (!l3b_writer_layout(&capacity, &layout) ||
	    domain->mutation_offset != layout.mutation_offset ||
	    domain->target_heads_offset != layout.target_heads_offset ||
	    domain->health_offset != layout.health_offset ||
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
	const struct l3b_block12_capacity *capacity
) {
	struct l3b_writer_layout layout;
	if (arena == NULL || epoch == 0 || owner_incarnation == 0 ||
	    capacity == NULL || arena->format != L3B_WRITER_ARENA_FORMAT ||
	    arena->role != L3B_WRITER_ARENA_ROLE ||
	    arena->append_offset != sizeof(struct l3b_role_arena) ||
	    !l3b_writer_layout(capacity, &layout) ||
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
	domain->permit_capacity = capacity->permit_capacity;
	domain->mutation_slots = capacity->mutation_slots;
	domain->target_heads = capacity->target_heads;
	domain->health_assignments = capacity->health_assignments;
	domain->health_streams = capacity->health_streams;
	domain->health_checkers = capacity->health_checkers;
	domain->health_outcomes = capacity->health_outcomes;
	domain->health_obligations = capacity->health_obligations;
	domain->permit_offset = permit_offset;
	domain->mutation_offset = layout.mutation_offset;
	domain->target_heads_offset = layout.target_heads_offset;
	domain->health_offset = layout.health_offset;

	struct l3b_permit_registry_v1 *registry =
		(void *)((char *)arena + permit_offset +
			 sizeof(struct l3b_writer_domain_v1));
	*registry = (struct l3b_permit_registry_v1){0};
	registry->record.bytes = layout.registry_bytes + layout.grants_bytes;
	registry->capacity = capacity->permit_capacity;

	/* The health header records the configured arrays and their offsets;
	 * the arrays themselves are addressed only from here. */
	struct l3b_health_control_v1 *health =
		(void *)((char *)arena + layout.health_offset);
	*health = (struct l3b_health_control_v1){0};
	health->record.bytes = sizeof(*health);
	health->record.operation = L3B_BLOCK12_HEALTH_OPERATION;
	health->total_bytes = layout.total_bytes;
	health->record_bytes = sizeof(struct l3b_health_record_v1);
	health->assignments_offset =
		layout.health_offset + sizeof(struct l3b_health_control_v1);
	health->assignments_capacity = capacity->health_assignments;
	health->streams_offset = health->assignments_offset +
				 capacity->health_assignments *
					 sizeof(struct l3b_health_record_v1);
	health->streams_capacity = capacity->health_streams;
	health->checkers_offset =
		health->streams_offset +
		capacity->health_streams * sizeof(struct l3b_health_record_v1);
	health->checkers_capacity = capacity->health_checkers;
	health->outcomes_offset =
		health->checkers_offset +
		capacity->health_checkers * sizeof(struct l3b_health_record_v1);
	health->outcomes_capacity = capacity->health_outcomes;
	health->obligations_offset =
		health->outcomes_offset +
		capacity->health_outcomes * sizeof(struct l3b_health_record_v1);
	health->obligations_capacity = capacity->health_obligations;

	/* Formats and the append cursor are the seal. */
	__atomic_store_n(
		&registry->record.format,
		L3B_PERMIT_REGISTRY_FORMAT_V1,
		__ATOMIC_SEQ_CST
	);
	__atomic_store_n(
		&health->record.format,
		L3B_HEALTH_CONTROL_FORMAT_V1,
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

/* Admission is the writer domain's own state word: zero is a closed instance
 * and nothing below changes a byte while it is closed. */
#define L3B_WRITER_ADMITTED UINT64_C(1)

static inline bool
l3b_writer_admitted(const struct l3b_writer_domain_v1 *domain) {
	return domain != NULL &&
	       __atomic_load_n(&domain->record.state, __ATOMIC_SEQ_CST) ==
		       L3B_WRITER_ADMITTED;
}

/* Open or close admission. Only the single writer calls these. */
static inline bool
l3b_writer_admit(struct l3b_writer_domain_v1 *domain) {
	if (domain == NULL) {
		return false;
	}

	return __atomic_exchange_n(
		       &domain->record.state,
		       L3B_WRITER_ADMITTED,
		       __ATOMIC_SEQ_CST
	       ) != L3B_WRITER_ADMITTED;
}

static inline bool
l3b_writer_close_admission(struct l3b_writer_domain_v1 *domain) {
	if (domain == NULL) {
		return false;
	}

	return __atomic_exchange_n(
		       &domain->record.state, 0, __ATOMIC_SEQ_CST
	       ) == L3B_WRITER_ADMITTED;
}

/* Resolve one target-head slot of the provisioned array. */
static inline struct l3b_target_head_v1 *
l3b_target_head_slot(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t index
) {
	if (arena == NULL || domain == NULL ||
	    domain != l3b_writer_domain(arena) || domain->target_heads == 0 ||
	    index >= domain->target_heads) {
		return NULL;
	}
	const uint64_t offset = domain->target_heads_offset;
	const uint64_t record = sizeof(struct l3b_target_head_v1);
	if (offset > arena->bytes || record > arena->bytes - offset ||
	    index > (arena->bytes - offset - record) / record) {
		return NULL;
	}
	struct l3b_target_head_v1 *head =
		(void *)((char *)arena + offset + index * record);
	if (head->record.format != 0 &&
	    head->record.format != L3B_TARGET_HEAD_FORMAT_V1) {
		return NULL;
	}

	return head;
}

/* Check a slot under writer exclusion before the operation opens intents. */
static inline bool
l3b_target_head_pristine(const struct l3b_target_head_v1 *head) {
	return head != NULL && head->record.allocation.identity == 0 &&
	       head->record.format == 0 && head->record.bytes == 0 &&
	       head->record.operation == 0 && head->record.state == 0 &&
	       head->slot_identity == 0 &&
	       head->module_config_incarnation == 0 && head->sequence == 0 &&
	       head->state == L3B_TARGET_HEAD_UNUSED &&
	       head->target.location == 0 && head->target.identity == 0;
}

/* Bind a reserved head before D1 without making a target visible.
 *
 * The writer owns the slot from preflight through bind. Even a partial bind
 * makes the slot unavailable for reuse in this epoch.
 */
static inline bool
l3b_target_head_bind(
	struct l3b_role_arena *arena,
	struct l3b_writer_domain_v1 *domain,
	uint64_t index,
	uint64_t module_config_incarnation
) {
	if (!l3b_writer_admitted(domain) || module_config_incarnation == 0) {
		return false;
	}
	struct l3b_target_head_v1 *head =
		l3b_target_head_slot(arena, domain, index);
	if (!l3b_target_head_pristine(head)) {
		return false;
	}
	head->slot_identity = index + 1;
	head->module_config_incarnation = module_config_incarnation;
	head->record.bytes = sizeof(*head);
	__atomic_store_n(
		&head->record.format,
		L3B_TARGET_HEAD_FORMAT_V1,
		__ATOMIC_RELEASE
	);
	return true;
}

/* Publish one target head behind an even/odd sequence.
 *
 * The slot identity is the stable block-12 slot bound to the ModuleConfig
 * incarnation: update preserves it, delete tombstones it. The caller proves
 * accepted ownership and the installed generation before activation. */
static inline bool
l3b_target_head_publish(
	struct l3b_role_arena *arena,
	struct l3b_writer_domain_v1 *domain,
	uint64_t index,
	uint64_t module_config_incarnation,
	struct l3b_allocation_ref target,
	uint64_t state
) {
	if (!l3b_writer_admitted(domain) || module_config_incarnation == 0 ||
	    target.location == 0 || target.identity == 0 ||
	    (state != L3B_TARGET_HEAD_ACTIVE &&
	     state != L3B_TARGET_HEAD_TOMBSTONED)) {
		return false;
	}
	struct l3b_target_head_v1 *head =
		l3b_target_head_slot(arena, domain, index);
	if (head == NULL || head->record.format != L3B_TARGET_HEAD_FORMAT_V1 ||
	    head->slot_identity != index + 1 ||
	    head->record.bytes != sizeof(*head) ||
	    head->module_config_incarnation != module_config_incarnation ||
	    (head->state != L3B_TARGET_HEAD_UNUSED &&
	     head->state != L3B_TARGET_HEAD_ACTIVE) ||
	    (head->sequence & 1) != 0) {
		return false;
	}
	const uint64_t next = head->sequence + 2;
	if (next < head->sequence) {
		return false;
	}
	__atomic_store_n(&head->sequence, next - 1, __ATOMIC_SEQ_CST);
	head->slot_identity = index + 1;
	head->module_config_incarnation = module_config_incarnation;
	head->state = state;
	head->target = target;
	head->record.bytes = sizeof(*head);
	__atomic_store_n(
		&head->record.format,
		L3B_TARGET_HEAD_FORMAT_V1,
		__ATOMIC_SEQ_CST
	);
	__atomic_store_n(&head->sequence, next, __ATOMIC_SEQ_CST);

	return true;
}

/* Resolve the health control header of a resolved domain. */
static inline struct l3b_health_control_v1 *
l3b_health_control(
	struct l3b_role_arena *arena, const struct l3b_writer_domain_v1 *domain
) {
	if (arena == NULL || domain == NULL ||
	    domain != l3b_writer_domain(arena) ||
	    domain->health_offset > arena->bytes ||
	    sizeof(struct l3b_health_control_v1) >
		    arena->bytes - domain->health_offset) {
		return NULL;
	}
	struct l3b_health_control_v1 *health =
		(void *)((char *)arena + domain->health_offset);
	if (health->record.format != L3B_HEALTH_CONTROL_FORMAT_V1 ||
	    health->record.bytes != sizeof(*health) ||
	    health->record_bytes != sizeof(struct l3b_health_record_v1) ||
	    health->total_bytes != arena->append_offset) {
		return NULL;
	}

	return health;
}

/* Resolve one record of a named health array. */
static inline struct l3b_health_record_v1 *
l3b_health_slot(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t kind,
	uint64_t index
) {
	struct l3b_health_control_v1 *health =
		l3b_health_control(arena, domain);
	if (health == NULL) {
		return NULL;
	}
	uint64_t offset;
	uint64_t capacity;
	switch (kind) {
	case L3B_HEALTH_ASSIGNMENT:
		offset = health->assignments_offset;
		capacity = health->assignments_capacity;
		break;
	case L3B_HEALTH_STREAM:
		offset = health->streams_offset;
		capacity = health->streams_capacity;
		break;
	case L3B_HEALTH_CHECKER:
		offset = health->checkers_offset;
		capacity = health->checkers_capacity;
		break;
	case L3B_HEALTH_OUTCOME:
		offset = health->outcomes_offset;
		capacity = health->outcomes_capacity;
		break;
	case L3B_HEALTH_OBLIGATION:
		offset = health->obligations_offset;
		capacity = health->obligations_capacity;
		break;
	default:
		return NULL;
	}
	const uint64_t record = sizeof(struct l3b_health_record_v1);
	if (capacity == 0 || index >= capacity || offset > arena->bytes ||
	    record > arena->bytes - offset ||
	    index > (arena->bytes - offset - record) / record) {
		return NULL;
	}
	struct l3b_health_record_v1 *slot =
		(void *)((char *)arena + offset + index * record);
	if (slot->record.format != 0 &&
	    slot->record.format != L3B_HEALTH_RECORD_FORMAT_V1) {
		return NULL;
	}

	return slot;
}

/* Commit one health record behind the admission gate. */
static inline bool
l3b_health_commit(
	struct l3b_role_arena *arena,
	struct l3b_writer_domain_v1 *domain,
	uint64_t kind,
	uint64_t index,
	uint64_t activation,
	uint64_t sequence,
	uint64_t subject,
	uint64_t state,
	uint64_t deadline_ms,
	struct l3b_allocation_ref parent
) {
	if (!l3b_writer_admitted(domain) || activation == 0 || sequence == 0) {
		return false;
	}
	struct l3b_health_record_v1 *slot =
		l3b_health_slot(arena, domain, kind, index);
	if (slot == NULL) {
		return false;
	}
	if (slot->record.format == L3B_HEALTH_RECORD_FORMAT_V1 &&
	    slot->record.operation == kind && slot->sequence >= sequence) {
		return false;
	}
	slot->activation = activation;
	slot->sequence = sequence;
	slot->subject = subject;
	slot->state = state;
	slot->deadline_ms = deadline_ms;
	slot->parent = parent;
	slot->record.bytes = sizeof(*slot);
	__atomic_store_n(&slot->record.operation, kind, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&slot->record.format,
		L3B_HEALTH_RECORD_FORMAT_V1,
		__ATOMIC_SEQ_CST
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
	    !l3b_writer_admitted(domain) || epoch == 0 ||
	    epoch != domain->epoch || owner == 0 || instance == 0 ||
	    name == NULL || !l3b_accepted_name_valid(name) ||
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
