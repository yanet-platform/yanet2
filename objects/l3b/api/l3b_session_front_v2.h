#pragma once

#include "l3b_guest_profile.h"
#include "l3b_object_records.h"
#include "l3b_publisher_v2_ready.h"

#define L3B_SESSION_FRONT_BLOCK 6u
#define L3B_SESSION_FRONT_ARENA_FORMAT UINT64_C(0x4c33425346410001)
#define L3B_SESSION_FRONT_RECORD_FORMAT UINT32_C(0x4c335301)
#define L3B_SESSION_FRONT_LOCAL_SLOTS 16u
#define L3B_SESSION_FRONT_STRIPE_BYTES 120u
#define L3B_SESSION_FRONT_ROW_BYTES 88u

struct l3b_session_front_pair {
	uint64_t worker;
	uint64_t journal;
};

struct l3b_session_front_v2 {
	struct l3b_arena_record record;
	uint64_t checksum;
	uint64_t vs_incarnation;
	uint64_t chain_generation;
	struct l3b_allocation_ref roster;
	uint64_t dp_incarnation;
	uint64_t epoch;
	uint32_t slots;
	uint32_t workers;
	struct l3b_session_front_pair admitted[];
};

enum l3b_session_front_row_word {
	L3B_FRONT_REAL_INCARNATION = 6,
	L3B_FRONT_DEADLINE = 7,
	L3B_FRONT_SESSION_INCARNATION = 8,
	L3B_FRONT_KEY = 9,
	L3B_FRONT_ROW_RESERVED = 10,
	L3B_FRONT_ROW_WORDS = 11,
};

struct l3b_session_front_local_tail {
	uint64_t sequence;
	uint64_t reserved[14];
	uint64_t rows[L3B_SESSION_FRONT_LOCAL_SLOTS][L3B_FRONT_ROW_WORDS];
};

#define L3B_SESSION_FRONT_COPY_ATTEMPTS 4u

struct l3b_session_front_local_copy {
	uint64_t sequence;
	uint64_t rows[L3B_SESSION_FRONT_LOCAL_SLOTS][L3B_FRONT_ROW_WORDS];
};

_Static_assert(
	offsetof(struct l3b_session_front_local_tail, rows) ==
		L3B_SESSION_FRONT_STRIPE_BYTES,
	"local front stripe"
);
_Static_assert(
	sizeof(((struct l3b_session_front_local_tail *)0)->rows[0]) ==
		L3B_SESSION_FRONT_ROW_BYTES,
	"local front row"
);
_Static_assert(
	sizeof(struct l3b_session_front_local_tail) == 1528, "local front tail"
);
_Static_assert(_Alignof(uint64_t) == 8, "front word alignment");
_Static_assert(
	__atomic_always_lock_free(8, 0), "front atomics must be lock-free"
);

_Static_assert(sizeof(struct l3b_session_front_v2) == 96, "front header");
_Static_assert(sizeof(struct l3b_session_front_pair) == 16, "front pair");
_Static_assert(
	offsetof(struct l3b_session_front_v2, admitted) == 96,
	"front immutable rows"
);
_Static_assert(
	sizeof(struct l3b_role_arena) + sizeof(struct l3b_session_front_v2) +
			sizeof(struct l3b_session_front_pair) +
			L3B_SESSION_FRONT_STRIPE_BYTES +
			L3B_SESSION_FRONT_LOCAL_SLOTS *
				L3B_SESSION_FRONT_ROW_BYTES ==
		1680,
	"one-worker local front extent"
);

static inline uint32_t
l3b_session_front_bytes(uint32_t slots, uint32_t workers) {
	const uint64_t bytes =
		sizeof(struct l3b_session_front_v2) +
		(uint64_t)workers * (sizeof(struct l3b_session_front_pair) +
				     L3B_SESSION_FRONT_STRIPE_BYTES) +
		(uint64_t)slots * L3B_SESSION_FRONT_ROW_BYTES;
	return workers != 0 && slots >= 16 && slots <= (1u << 30) &&
			       !(slots & (slots - 1)) && bytes <= UINT32_MAX
		       ? (uint32_t)bytes
		       : 0;
}

static inline uint32_t
l3b_session_front_local_block_bytes(uint32_t workers) {
	const uint32_t bytes =
		l3b_session_front_bytes(L3B_SESSION_FRONT_LOCAL_SLOTS, workers);
	return bytes != 0 && bytes <= UINT32_MAX - sizeof(struct l3b_role_arena)
		       ? bytes + sizeof(struct l3b_role_arena)
		       : 0;
}

/* A protected roster for an epoch held by the caller. */
struct l3b_session_front_cohort {
	const struct l3b_publisher_v2_roster *rows;
	struct l3b_allocation_ref ref;
	uint64_t incarnation;
	uint64_t epoch;
	uint32_t workers;
};

static inline bool
l3b_session_front_cohort_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	struct l3b_session_front_cohort *cohort
) {
	if (view == NULL || view->layout == NULL || view->slots == NULL ||
	    profile == NULL || blocks == NULL || cohort == NULL || epoch == 0 ||
	    profile->blocks <= L3B_PUBLISHER_V2_READY_BLOCK ||
	    view->slot_count <= L3B_GUEST_DATAPLANE_SLOT) {
		return false;
	}
	const struct l3b_enrollment_slot *slot =
		&view->slots[L3B_GUEST_DATAPLANE_SLOT];
	const uint64_t incarnation =
		__atomic_load_n(&slot->incarnation, __ATOMIC_SEQ_CST);
	const struct l3b_layout_extent extent =
		blocks[L3B_PUBLISHER_V2_READY_BLOCK];
	if (extent.bytes < sizeof(struct l3b_publisher_v2_roster_header) ||
	    extent.bytes > SIZE_MAX ||
	    __atomic_load_n(&slot->held_epoch, __ATOMIC_SEQ_CST) != epoch) {
		return false;
	}
	const struct l3b_publisher_v2_roster *rows = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		extent.offset,
		(size_t)extent.bytes,
		_Alignof(struct l3b_publisher_v2_roster_header)
	);
	uint32_t workers = 0;
	if (!l3b_publisher_v2_roster_bound(
		    rows, view, profile, blocks, epoch, incarnation
	    ) ||
	    !l3b_publisher_v2_roster_names(
		    rows, extent.bytes, epoch, incarnation, &workers
	    ) ||
	    extent.bytes != l3b_publisher_v2_roster_bytes(workers)) {
		return false;
	}
	*cohort = (struct l3b_session_front_cohort){
		.rows = rows,
		.ref = {extent.offset,
			__atomic_load_n(
				&rows->header.allocation.identity,
				__ATOMIC_SEQ_CST
			)},
		.incarnation = incarnation,
		.epoch = epoch,
		.workers = workers,
	};
	return true;
}

static inline uint64_t
l3b_session_front_journal(
	const struct l3b_session_front_cohort *cohort, uint32_t index
) {
	const struct l3b_publisher_v2_roster_row *row =
		&cohort->rows->rows[index];
	if (__atomic_load_n(&row->worker, __ATOMIC_ACQUIRE) !=
	    (uint64_t)index + 1) {
		return 0;
	}
	return __atomic_load_n(&row->journal, __ATOMIC_RELAXED);
}

static inline uint64_t
l3b_session_front_checksum(
	const struct l3b_session_front_v2 *front, uint32_t workers
) {
	return l3b_object_checksum_sealed(
		(const uint8_t *)front,
		sizeof(*front) + (size_t)workers * sizeof(front->admitted[0]),
		offsetof(struct l3b_session_front_v2, checksum),
		offsetof(struct l3b_arena_record, state)
	);
}

/* Seal a fresh range already allocated under writer exclusion. */
static inline bool
l3b_session_front_seal(
	struct l3b_session_front_v2 *front,
	uint32_t bytes,
	const struct l3b_arena_record *allocation,
	const struct l3b_vs_record_v1 *vs,
	const struct l3b_session_front_cohort *cohort
) {
	if (front == NULL || allocation == NULL || vs == NULL ||
	    cohort == NULL || cohort->rows == NULL || cohort->epoch == 0 ||
	    cohort->incarnation == 0 || cohort->ref.identity == 0 ||
	    cohort->ref.location == 0 || bytes == 0 ||
	    bytes != l3b_session_front_bytes(
			     vs->accepted_slots, cohort->workers
		     ) ||
	    allocation->allocation.identity == 0 ||
	    allocation->operation == 0 ||
	    allocation->operation != vs->record.operation ||
	    vs->incarnation == 0 || vs->chain_generation != 1 ||
	    vs->session_back.location != 0 || vs->session_back.identity != 0) {
		return false;
	}
	const struct l3b_arena_record header = {
		.allocation = allocation->allocation,
		.format = L3B_SESSION_FRONT_RECORD_FORMAT,
		.bytes = bytes,
		.operation = allocation->operation,
		.state = L3B_OBJECT_BUILDING,
	};
	for (uint32_t index = 0; index < cohort->workers; ++index) {
		if (l3b_session_front_journal(cohort, index) == 0) {
			return false;
		}
	}
	memset(front, 0, bytes);
	front->record = header;
	front->vs_incarnation = vs->incarnation;
	front->chain_generation = vs->chain_generation;
	front->roster = cohort->ref;
	front->dp_incarnation = cohort->incarnation;
	front->epoch = cohort->epoch;
	front->slots = vs->accepted_slots;
	front->workers = cohort->workers;
	for (uint32_t index = 0; index < cohort->workers; ++index) {
		front->admitted[index] = (struct l3b_session_front_pair){
			(uint64_t)index + 1,
			l3b_session_front_journal(cohort, index)
		};
	}
	front->checksum = l3b_session_front_checksum(front, cohort->workers);
	__atomic_store_n(
		&front->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE
	);
	return true;
}

/* Resolve from an already validated, retained VS on an append-only backing.
 *
 * The caller retains the accepted graph and uses an existing front guard.
 * The checked roster and verified VS determine the length, never the front.
 */
static inline const struct l3b_session_front_v2 *
l3b_session_front_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_root_guard *guard,
	const struct l3b_vs_record_v1 *vs,
	const struct l3b_session_front_cohort *cohort
) {
	if (view == NULL || view->layout == NULL || vs == NULL ||
	    cohort == NULL || cohort->rows == NULL || guard == NULL ||
	    !l3b_layout_has_guard(view->layout, guard) ||
	    vs->incarnation == 0 || vs->session_back.location != 0 ||
	    vs->session_back.identity != 0) {
		return NULL;
	}
	const uint32_t bytes =
		l3b_session_front_bytes(vs->accepted_slots, cohort->workers);
	const struct l3b_allocation_ref ref = vs->session_front;
	if (bytes == 0 || ref.identity == 0 || ref.location == 0 ||
	    ref.location % L3B_ROLE_ARENA_ALIGNMENT != 0 ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) !=
		    ref.location) {
		return NULL;
	}
	const struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view,
		profile,
		blocks,
		L3B_SESSION_FRONT_BLOCK,
		L3B_SESSION_FRONT_BLOCK,
		L3B_SESSION_FRONT_ARENA_FORMAT
	);
	if (arena == NULL ||
	    ref.location < blocks[L3B_SESSION_FRONT_BLOCK].offset) {
		return NULL;
	}
	const uint64_t offset =
		ref.location - blocks[L3B_SESSION_FRONT_BLOCK].offset;
	const uint64_t limit =
		__atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (offset < __atomic_load_n(
			     &arena->retirement_offset, __ATOMIC_SEQ_CST
		     ) ||
	    limit > arena->bytes || offset > limit || bytes > limit - offset) {
		return NULL;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		ref.location,
		sizeof(*prefix),
		_Alignof(struct l3b_arena_record)
	);
	if (prefix == NULL ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED ||
	    prefix->allocation.identity != ref.identity ||
	    prefix->format != L3B_SESSION_FRONT_RECORD_FORMAT ||
	    prefix->bytes != bytes || prefix->operation == 0) {
		return NULL;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_SESSION_FRONT_BLOCK,
		.claim_cell = L3B_SESSION_FRONT_BLOCK,
		.arena_format = L3B_SESSION_FRONT_ARENA_FORMAT,
		.arena_role = L3B_SESSION_FRONT_BLOCK,
		.record_format = L3B_SESSION_FRONT_RECORD_FORMAT,
		.record_bytes = bytes,
		.record_operation = prefix->operation,
	};
	const struct l3b_session_front_v2 *front =
		(const void *)l3b_arena_record_resolve_guarded(
			view, profile, blocks, guard, ref, &expected
		);
	if (front == NULL ||
	    __atomic_load_n(&front->record.state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED ||
	    front->checksum !=
		    l3b_session_front_checksum(front, cohort->workers) ||
	    front->vs_incarnation != vs->incarnation ||
	    front->chain_generation != 1 ||
	    front->chain_generation != vs->chain_generation ||
	    front->slots != vs->accepted_slots ||
	    front->workers != cohort->workers ||
	    front->epoch != cohort->epoch ||
	    front->dp_incarnation != cohort->incarnation ||
	    front->roster.location != cohort->ref.location ||
	    front->roster.identity != cohort->ref.identity) {
		return NULL;
	}
	for (uint32_t index = 0; index < cohort->workers; ++index) {
		const uint64_t journal =
			l3b_session_front_journal(cohort, index);
		if (journal == 0 ||
		    front->admitted[index].worker != (uint64_t)index + 1 ||
		    front->admitted[index].journal != journal) {
			return NULL;
		}
	}
	return front;
}

/* Only a resolved FRONT retained by the caller may supply the local tail. */
static inline const struct l3b_session_front_local_tail *
l3b_session_front_local_tail(const struct l3b_session_front_v2 *front) {
	if (front == NULL || front->workers != 1 ||
	    front->slots != L3B_SESSION_FRONT_LOCAL_SLOTS ||
	    front->record.bytes !=
		    sizeof(*front) + sizeof(front->admitted[0]) +
			    sizeof(struct l3b_session_front_local_tail)) {
		return NULL;
	}
	const void *tail = front->admitted + 1;
	return (uintptr_t)tail % 8 == 0 ? tail : NULL;
}

static inline bool
l3b_session_front_local_key_valid(const uint64_t *row) {
	const uint64_t key = row[L3B_FRONT_KEY];
	const uint64_t protocol = (key >> 50) & 255;
	if (row[L3B_FRONT_REAL_INCARNATION] == 0 ||
	    row[L3B_FRONT_DEADLINE] == 0 || row[L3B_FRONT_ROW_RESERVED] != 0 ||
	    key >> 60 || (protocol != 6 && protocol != 17) ||
	    (!(key & (UINT64_C(1) << 48)) && (key & UINT32_MAX)) ||
	    (!(key & (UINT64_C(1) << 49)) && ((key >> 32) & UINT16_MAX))) {
		return false;
	}
	const uint8_t *addresses = (const void *)row;
	for (unsigned address = 0; address < 3; ++address) {
		const uint8_t *bytes = addresses + address * 16;
		const bool real = address == 2;
		if (key & (UINT64_C(1) << (real ? 59 : 58))) {
			static const uint8_t mapped_prefix[12] = {
				[10] = 0xff, [11] = 0xff
			};
			static const uint8_t zero[16] = {0};
			if ((address != 0 &&
			     memcmp(bytes,
				    mapped_prefix,
				    sizeof(mapped_prefix)) == 0) ||
			    (real && memcmp(bytes, zero, sizeof(zero)) == 0)) {
				return false;
			}
			continue;
		}
		if (real && bytes[0] == 0) {
			return false;
		}
		for (unsigned byte = 4; byte < 16; ++byte) {
			if (bytes[byte] != 0) {
				return false;
			}
		}
	}
	return true;
}

/* The caller holds the exact FRONT guard until the private copy is complete. */
static inline bool
l3b_session_front_local_read(
	const struct l3b_session_front_v2 *front,
	struct l3b_session_front_local_copy *out
) {
	const struct l3b_session_front_local_tail *tail =
		l3b_session_front_local_tail(front);
	if (tail == NULL || out == NULL) {
		return false;
	}
	struct l3b_session_front_local_copy copy;
	for (unsigned attempt = 0; attempt < L3B_SESSION_FRONT_COPY_ATTEMPTS;
	     ++attempt) {
		copy.sequence =
			__atomic_load_n(&tail->sequence, __ATOMIC_SEQ_CST);
		if (copy.sequence & 1) {
			continue;
		}
		for (unsigned slot = 0; slot < L3B_SESSION_FRONT_LOCAL_SLOTS;
		     ++slot) {
			for (unsigned word = 0; word < L3B_FRONT_ROW_WORDS;
			     ++word) {
				copy.rows[slot][word] = __atomic_load_n(
					&tail->rows[slot][word],
					__ATOMIC_SEQ_CST
				);
			}
		}
		if (copy.sequence !=
		    __atomic_load_n(&tail->sequence, __ATOMIC_SEQ_CST)) {
			continue;
		}
		for (unsigned slot = 0; slot < L3B_SESSION_FRONT_LOCAL_SLOTS;
		     ++slot) {
			const uint64_t *row = copy.rows[slot];
			const uint64_t identity =
				row[L3B_FRONT_SESSION_INCARNATION];
			if (row[L3B_FRONT_ROW_RESERVED] != 0 ||
			    (identity != 0 &&
			     ((identity & 1) || identity > copy.sequence ||
			      !l3b_session_front_local_key_valid(row)))) {
				return false;
			}
		}
		*out = copy;
		return true;
	}
	return false;
}

/* Only the admitted worker may write; the caller retains the exact FRONT. */
static inline bool
l3b_session_front_local_write(
	struct l3b_session_front_v2 *front,
	struct l3b_session_front_pair owner,
	unsigned slot,
	const uint64_t *row,
	uint64_t now
) {
	struct l3b_session_front_local_tail *tail =
		(void *)l3b_session_front_local_tail(front);
	if (tail == NULL || owner.worker != 1 || owner.journal == 0 ||
	    front->admitted[0].worker != owner.worker ||
	    front->admitted[0].journal != owner.journal ||
	    slot >= L3B_SESSION_FRONT_LOCAL_SLOTS || row == NULL ||
	    !l3b_session_front_local_key_valid(row) ||
	    row[L3B_FRONT_DEADLINE] <= now) {
		return false;
	}
	const uint64_t version =
		__atomic_load_n(&tail->sequence, __ATOMIC_SEQ_CST);
	if ((version & 1) || version > UINT64_MAX - 2) {
		return false;
	}
	uint64_t *current = tail->rows[slot];
	const uint64_t identity = __atomic_load_n(
		&current[L3B_FRONT_SESSION_INCARNATION], __ATOMIC_SEQ_CST
	);
	const uint64_t deadline =
		__atomic_load_n(&current[L3B_FRONT_DEADLINE], __ATOMIC_SEQ_CST);
	const bool renew = row[L3B_FRONT_SESSION_INCARNATION] != 0;
	if (renew) {
		if (identity != row[L3B_FRONT_SESSION_INCARNATION] ||
		    deadline <= now || row[L3B_FRONT_DEADLINE] <= deadline) {
			return false;
		}
		for (unsigned word = 0; word <= L3B_FRONT_REAL_INCARNATION;
		     ++word) {
			if (__atomic_load_n(&current[word], __ATOMIC_SEQ_CST) !=
			    row[word]) {
				return false;
			}
		}
		if (__atomic_load_n(
			    &current[L3B_FRONT_KEY], __ATOMIC_SEQ_CST
		    ) != row[L3B_FRONT_KEY]) {
			return false;
		}
	} else if (identity != 0 && deadline > now) {
		return false;
	}
	__atomic_store_n(&tail->sequence, version + 1, __ATOMIC_SEQ_CST);
	if (renew) {
		__atomic_store_n(
			&current[L3B_FRONT_DEADLINE],
			row[L3B_FRONT_DEADLINE],
			__ATOMIC_SEQ_CST
		);
	} else {
		for (unsigned word = 0; word < L3B_FRONT_ROW_RESERVED; ++word) {
			__atomic_store_n(
				&current[word],
				word == L3B_FRONT_SESSION_INCARNATION
					? version + 2
					: row[word],
				__ATOMIC_SEQ_CST
			);
		}
	}
	__atomic_store_n(&tail->sequence, version + 2, __ATOMIC_SEQ_CST);
	return true;
}
