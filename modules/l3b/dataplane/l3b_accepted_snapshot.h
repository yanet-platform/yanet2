#pragma once

#include "l3b_arena.h"

#define L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT UINT64_C(0x534e415041520001)
#define L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE UINT32_C(1)
#define L3B_ACCEPTED_SNAPSHOT_FORMAT_V2 UINT32_C(0x534e5002)
#define L3B_ACCEPTED_SNAPSHOT_SEALED UINT64_C(1)

#define L3B_ACCEPTED_SNAPSHOT_BLOCK_A 0u
#define L3B_ACCEPTED_SNAPSHOT_BLOCK_B 13u

/* Public names are length-prefixed, without a terminating NUL. */
struct l3b_accepted_name {
	uint8_t length;
	uint8_t bytes[255];
};

struct l3b_accepted_snapshot_row {
	struct l3b_accepted_name name;
	/* Stable across record replacement, renewed on same-name recreation. */
	uint64_t incarnation;
	struct l3b_allocation_ref record;
	uint64_t member_revision;
};

struct l3b_accepted_snapshot_v2 {
	struct l3b_arena_record record;
	struct l3b_allocation_ref predecessor;
	uint64_t checksum;
	uint64_t service_revision;
	uint64_t virtual_service_revision;
	uint64_t module_config_revision;
	uint32_t service_count;
	uint32_t virtual_service_count;
	uint32_t module_config_count;
	uint32_t reserved;
	struct l3b_accepted_snapshot_row rows[];
};

_Static_assert(
	sizeof(struct l3b_accepted_name) == 256, "l3b accepted name size"
);
_Static_assert(
	sizeof(struct l3b_accepted_snapshot_row) == 288,
	"l3b accepted snapshot row size"
);
_Static_assert(
	offsetof(struct l3b_accepted_snapshot_v2, record) == 0,
	"l3b accepted snapshot record prefix"
);
_Static_assert(
	offsetof(struct l3b_accepted_snapshot_v2, rows) == 96,
	"l3b accepted snapshot header size"
);
_Static_assert(
	sizeof(struct l3b_accepted_snapshot_v2) == 96,
	"l3b accepted snapshot size"
);

static inline bool
l3b_accepted_name_valid(const struct l3b_accepted_name *name) {
	if (name == NULL || name->length == 0) {
		return false;
	}
	for (size_t index = 0; index < sizeof(name->bytes); ++index) {
		const uint8_t byte = name->bytes[index];
		if (index >= name->length) {
			if (byte != 0) {
				return false;
			}
			continue;
		}
		if ((byte < 'A' || byte > 'Z') && (byte < 'a' || byte > 'z') &&
		    (byte < '0' || byte > '9') && byte != '_' && byte != '-' &&
		    byte != '.') {
			return false;
		}
	}
	return true;
}

static inline int
l3b_accepted_name_compare(
	const struct l3b_accepted_name *left,
	const struct l3b_accepted_name *right
) {
	const size_t common =
		left->length < right->length ? left->length : right->length;
	const int compared = memcmp(left->bytes, right->bytes, common);
	if (compared != 0) {
		return compared;
	}
	return (left->length > right->length) - (left->length < right->length);
}

/* Resolve a full name in one sorted segment of a guarded, validated snapshot.
 */
static inline uint64_t
l3b_accepted_incarnation(
	const struct l3b_accepted_snapshot_row *rows,
	size_t count,
	const struct l3b_accepted_name *name
) {
	if (rows == NULL || !l3b_accepted_name_valid(name)) {
		return 0;
	}
	size_t first = 0;
	while (first < count) {
		const size_t mid = first + (count - first) / 2;
		const int order =
			l3b_accepted_name_compare(&rows[mid].name, name);
		if (order == 0) {
			return rows[mid].incarnation;
		}
		if (order < 0) {
			first = mid + 1;
		} else {
			count = mid;
		}
	}
	return 0;
}

/* The checksum covers the complete sealed record with its own word cleared. */
static inline uint64_t
l3b_accepted_snapshot_checksum(const struct l3b_accepted_snapshot_v2 *snapshot
) {
	const uint8_t *bytes = (const void *)snapshot;
	const size_t checksum_offset =
		offsetof(struct l3b_accepted_snapshot_v2, checksum);
	uint64_t checksum = UINT64_C(14695981039346656037);
	for (size_t index = 0; index < snapshot->record.bytes; ++index) {
		const uint8_t byte =
			index >= checksum_offset &&
					index < checksum_offset +
							sizeof(snapshot->checksum
							)
				? 0
				: bytes[index];
		checksum = (checksum ^ byte) * UINT64_C(1099511628211);
	}
	return checksum;
}

static inline bool
l3b_accepted_snapshot_rows_valid(
	const struct l3b_accepted_snapshot_v2 *snapshot,
	size_t first,
	size_t count,
	bool service
) {
	for (size_t index = 0; index < count; ++index) {
		const struct l3b_accepted_snapshot_row *row =
			&snapshot->rows[first + index];
		if (!l3b_accepted_name_valid(&row->name) ||
		    row->incarnation == 0 || row->record.location == 0 ||
		    row->record.identity == 0 ||
		    (service ? row->member_revision == 0
			     : row->member_revision != 0) ||
		    (index != 0 &&
		     l3b_accepted_name_compare(
			     &snapshot->rows[first + index - 1].name, &row->name
		     ) >= 0)) {
			return false;
		}
	}
	return true;
}

/* The caller bounds and retains the complete record before validation. */
static inline bool
l3b_accepted_snapshot_valid(
	const struct l3b_accepted_snapshot_v2 *snapshot,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	if (snapshot == NULL || ref.location == 0 || ref.identity == 0) {
		return false;
	}
	// Acquire the seal before reading any field the publisher initialized.
	const uint64_t state =
		__atomic_load_n(&snapshot->record.state, __ATOMIC_ACQUIRE);
	if (state != L3B_ACCEPTED_SNAPSHOT_SEALED ||
	    snapshot->record.allocation.identity != ref.identity ||
	    snapshot->record.format != L3B_ACCEPTED_SNAPSHOT_FORMAT_V2 ||
	    snapshot->record.bytes < sizeof(*snapshot) ||
	    snapshot->record.operation != operation ||
	    snapshot->service_revision == 0 ||
	    snapshot->virtual_service_revision == 0 ||
	    snapshot->module_config_revision == 0 || snapshot->reserved != 0) {
		return false;
	}
	const size_t service_count = snapshot->service_count;
	const size_t virtual_service_count = snapshot->virtual_service_count;
	const size_t module_config_count = snapshot->module_config_count;
	if (service_count > SIZE_MAX - virtual_service_count ||
	    service_count + virtual_service_count >
		    SIZE_MAX - module_config_count) {
		return false;
	}
	const size_t row_count =
		service_count + virtual_service_count + module_config_count;
	if (row_count > (SIZE_MAX - sizeof(*snapshot)) /
				sizeof(struct l3b_accepted_snapshot_row) ||
	    (operation == 0 &&
	     (row_count != 0 || snapshot->predecessor.location != 0 ||
	      snapshot->predecessor.identity != 0)) ||
	    (operation != 0 &&
	     (snapshot->predecessor.location == 0 ||
	      snapshot->predecessor.identity == 0 ||
	      snapshot->predecessor.location == ref.location ||
	      snapshot->predecessor.identity == ref.identity)) ||
	    snapshot->record.bytes !=
		    sizeof(*snapshot
		    ) + row_count * sizeof(struct l3b_accepted_snapshot_row) ||
	    snapshot->checksum != l3b_accepted_snapshot_checksum(snapshot)) {
		return false;
	}
	return l3b_accepted_snapshot_rows_valid(
		       snapshot, 0, service_count, true
	       ) &&
	       l3b_accepted_snapshot_rows_valid(
		       snapshot, service_count, virtual_service_count, false
	       ) &&
	       l3b_accepted_snapshot_rows_valid(
		       snapshot,
		       service_count + virtual_service_count,
		       module_config_count,
		       false
	       );
}

/* The caller pins the snapshot until the sealed prefix and body are read. */
static inline const struct l3b_arena_record *
l3b_accepted_snapshot_prefix(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t location,
	size_t *role_block
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    location == 0 || profile->blocks <= L3B_ACCEPTED_SNAPSHOT_BLOCK_B) {
		return NULL;
	}
	size_t block = L3B_ACCEPTED_SNAPSHOT_BLOCK_A;
	if (location < blocks[block].offset ||
	    location - blocks[block].offset >= blocks[block].bytes) {
		block = L3B_ACCEPTED_SNAPSHOT_BLOCK_B;
	}
	if (location < blocks[block].offset ||
	    blocks[block].bytes < sizeof(struct l3b_arena_record) ||
	    location - blocks[block].offset >
		    blocks[block].bytes - sizeof(struct l3b_arena_record)) {
		return NULL;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		location,
		sizeof(*prefix),
		_Alignof(struct l3b_accepted_snapshot_v2)
	);
	if (prefix == NULL ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_ACCEPTED_SNAPSHOT_SEALED ||
	    prefix->format != L3B_ACCEPTED_SNAPSHOT_FORMAT_V2) {
		return NULL;
	}
	if (role_block != NULL) {
		*role_block = block;
	}
	return prefix;
}

static inline const struct l3b_accepted_snapshot_v2 *
l3b_accepted_snapshot_resolve_exact(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	if (ref.identity == 0) {
		return NULL;
	}
	size_t block;
	const struct l3b_arena_record *prefix = l3b_accepted_snapshot_prefix(
		view, profile, blocks, ref.location, &block
	);
	if (prefix == NULL ||
	    prefix->bytes < sizeof(struct l3b_accepted_snapshot_v2)) {
		return NULL;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = block,
		.claim_cell = block,
		.arena_format = L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT,
		.arena_role = L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE,
		.record_format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V2,
		.record_bytes = prefix->bytes,
		.record_operation = operation,
	};
	const struct l3b_accepted_snapshot_v2 *snapshot =
		(const void *)l3b_arena_record_resolve_exact(
			view, profile, blocks, ref, &expected
		);
	return l3b_accepted_snapshot_valid(snapshot, ref, operation) ? snapshot
								     : NULL;
}

/* Classify a sealed switch under exclusive closure. Both versions must
 * remain pinned until the owner has settled the interrupted operation.
 */
static inline enum l3b_intent_result
l3b_snapshot_classify_closed(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch
) {
	if (view == NULL || view->layout == NULL || view->authority == NULL ||
	    view->slots == NULL || profile == NULL || blocks == NULL ||
	    epoch == 0 || (epoch & L3B_GATE_CLOSED_BIT) != 0 ||
	    view->slot_count != profile->participants ||
	    view->slot_count == 0 ||
	    __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) !=
		    L3B_LAYOUT_CLOSED ||
	    !l3b_gate_drained(
		    &view->authority->gate, epoch, view->slots, view->slot_count
	    )) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_catalogue_mutation *mutation =
		&view->authority->mutation;
	if (__atomic_load_n(&mutation->phase, __ATOMIC_SEQ_CST) !=
		    L3B_CATALOGUE_READY ||
	    mutation->epoch != epoch || mutation->owner == 0 ||
	    mutation->owner != view->slots[0].incarnation) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_root_intent intent = mutation->intent;
	const uint64_t root = __atomic_load_n(
		&view->authority->catalogue.location, __ATOMIC_SEQ_CST
	);
	if (intent.operation == 0 ||
	    intent.predecessor.location == intent.candidate.location ||
	    intent.predecessor.identity == intent.candidate.identity ||
	    (root != intent.predecessor.location &&
	     root != intent.candidate.location)) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_arena_record *prefix = l3b_accepted_snapshot_prefix(
		view, profile, blocks, intent.predecessor.location, NULL
	);
	if (prefix == NULL ||
	    !l3b_accepted_snapshot_resolve_exact(
		    view, profile, blocks, intent.predecessor, prefix->operation
	    )) {
		return L3B_INTENT_UNAVAILABLE;
	}
	const struct l3b_accepted_snapshot_v2 *next =
		l3b_accepted_snapshot_resolve_exact(
			view,
			profile,
			blocks,
			intent.candidate,
			intent.operation
		);
	if (next == NULL ||
	    next->predecessor.identity != intent.predecessor.identity ||
	    next->predecessor.location != intent.predecessor.location) {
		return L3B_INTENT_UNAVAILABLE;
	}
	return root == intent.candidate.location ? L3B_INTENT_ACCEPTED
						 : L3B_INTENT_NOT_ACCEPTED;
}

/* The caller holds its guard exclusively through the last snapshot access. */
static inline const struct l3b_accepted_snapshot_v2 *
l3b_accepted_snapshot_resolve_guarded(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_root_guard *guard,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	if (view == NULL || view->layout == NULL ||
	    !l3b_layout_has_guard(view->layout, guard) ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) !=
		    ref.location) {
		return NULL;
	}
	return l3b_accepted_snapshot_resolve_exact(
		view, profile, blocks, ref, operation
	);
}

struct l3b_accepted_snapshot_read {
	enum l3b_root_acquire_result result;
	const struct l3b_accepted_snapshot_v2 *snapshot;
	struct l3b_allocation_ref ref;
};

/*
 * Read with the caller's exclusively assigned guard.
 *
 * On success, the caller must keep the guard set through the last access to
 * the returned snapshot, then release it.
 */
static inline struct l3b_accepted_snapshot_read
l3b_accepted_snapshot_acquire_once(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_root_guard *guard
) {
	if (view == NULL || view->authority == NULL || view->layout == NULL ||
	    profile == NULL || blocks == NULL ||
	    !l3b_layout_has_guard(view->layout, guard)) {
		return (struct l3b_accepted_snapshot_read
		){.result = L3B_ROOT_UNAVAILABLE};
	}
	const enum l3b_root_acquire_result result =
		l3b_root_acquire_once(&view->authority->catalogue, guard);
	if (result != L3B_ROOT_ACQUIRED) {
		return (struct l3b_accepted_snapshot_read){.result = result};
	}
	const uint64_t location =
		__atomic_load_n(&guard->location, __ATOMIC_SEQ_CST);
	const struct l3b_arena_record *prefix = l3b_accepted_snapshot_prefix(
		view, profile, blocks, location, NULL
	);
	if (prefix != NULL && prefix->allocation.identity != 0) {
		const struct l3b_allocation_ref ref = {
			location, prefix->allocation.identity
		};
		const struct l3b_accepted_snapshot_v2 *snapshot =
			l3b_accepted_snapshot_resolve_guarded(
				view,
				profile,
				blocks,
				guard,
				ref,
				prefix->operation
			);
		if (snapshot != NULL) {
			return (struct l3b_accepted_snapshot_read
			){L3B_ROOT_ACQUIRED, snapshot, ref};
		}
	}
	l3b_root_guard_release(guard);
	return (struct l3b_accepted_snapshot_read
	){.result = L3B_ROOT_UNAVAILABLE};
}

/*
 * Publish only an exact sealed bootstrap or successor snapshot.
 *
 * The caller keeps the candidate live through the switch and for as long as
 * readers can reach it through the published root. For a successor, the
 * caller also holds the predecessor guard and excludes other writers during
 * the switch. Success does not transfer ownership or authorize retirement of
 * the predecessor: its guards and other references must clear separately.
 */
static inline bool
l3b_arena_root_publish(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_root_guard *guard,
	struct l3b_allocation_ref predecessor,
	struct l3b_allocation_ref candidate
) {
	if (view == NULL || view->layout == NULL || view->authority == NULL ||
	    profile == NULL || blocks == NULL || candidate.location == 0 ||
	    candidate.identity == 0 ||
	    ((predecessor.location == 0) != (predecessor.identity == 0)) ||
	    candidate.location == predecessor.location ||
	    candidate.identity == predecessor.identity) {
		return false;
	}
	if (predecessor.location == 0) {
		const struct l3b_accepted_snapshot_v2 *bootstrap =
			l3b_accepted_snapshot_resolve_exact(
				view, profile, blocks, candidate, 0
			);
		return bootstrap != NULL && l3b_root_publish(
						    &view->authority->catalogue,
						    0,
						    candidate.location
					    );
	}
	if (guard == NULL || !l3b_layout_has_guard(view->layout, guard) ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) !=
		    predecessor.location) {
		return false;
	}
	const struct l3b_arena_record *predecessor_prefix =
		l3b_accepted_snapshot_prefix(
			view, profile, blocks, predecessor.location, NULL
		);
	const struct l3b_accepted_snapshot_v2 *old =
		predecessor_prefix == NULL
			? NULL
			: l3b_accepted_snapshot_resolve_guarded(
				  view,
				  profile,
				  blocks,
				  guard,
				  predecessor,
				  predecessor_prefix->operation
			  );
	const struct l3b_arena_record *candidate_prefix =
		l3b_accepted_snapshot_prefix(
			view, profile, blocks, candidate.location, NULL
		);
	if (old == NULL || candidate_prefix == NULL ||
	    candidate_prefix->operation == 0) {
		return false;
	}
	const struct l3b_accepted_snapshot_v2 *next =
		l3b_accepted_snapshot_resolve_exact(
			view,
			profile,
			blocks,
			candidate,
			candidate_prefix->operation
		);
	return next != NULL &&
	       next->predecessor.location == predecessor.location &&
	       next->predecessor.identity == predecessor.identity &&
	       l3b_root_publish(
		       &view->authority->catalogue,
		       predecessor.location,
		       candidate.location
	       );
}
