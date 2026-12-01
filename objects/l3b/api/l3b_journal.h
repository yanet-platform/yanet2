#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "l3b_writer.h"

/* The v2 operation journal: one format-tagged record per operation.
 *
 * Block 12 owns this fixed-capacity array. Only the shared writer domain
 * changes a phase, and only along the ordered set below. The accepted-root
 * compare/exchange from predecessor to candidate happens in
 * `l3b_mutation_accept`, from `D1_ADOPTED` only, and is the sole irreversible
 * acceptance point. This slice records the phases through `CP_DROPPED`; the
 * drain and retirement evidence belongs to the settlement slice, which is why
 * the two later phase values are reserved here but not reachable yet.
 *
 * The digest-covered legacy `l3b_instance_authority.mutation` is a different
 * protocol. It stays byte-for-byte unchanged, inactive in publisher-v2 mode and
 * mutually exclusive with this journal per instance: a v2 construction must
 * refuse an instance with a live legacy mutation. Its phases are never
 * translated into these. */

#define L3B_MUTATION_FORMAT_V1 UINT32_C(0x4d555431)

/* Reserved-record and dependency-reference capacity of one operation.
 *
 * These are provisioned slot bounds, not a truncation: `l3b_journal_append`
 * refuses an operation that names more instead of recording a partial set. */
#define L3B_MUTATION_RESERVED_REFS 16u
#define L3B_MUTATION_DEPENDENCY_REFS 16u

enum {
	L3B_MUTATION_RESERVED = 1,
	L3B_MUTATION_SEALED = 2,
	L3B_MUTATION_D1_ADOPTED = 3,
	L3B_MUTATION_ACCEPTED = 4,
	L3B_MUTATION_CP_DROPPED = 5,
	/* Recorded by the settlement slice; not reachable from this header. */
	L3B_MUTATION_DRAINED = 6,
	L3B_MUTATION_RETIRED = 7,
};

/* How the accepted root ended for this operation. */
enum {
	L3B_MUTATION_RESULT_NONE = 0,
	/* The root compare/exchange moved the accepted root to the candidate.
	 */
	L3B_MUTATION_RESULT_ADOPTED = 1,
	/* Abandon proved the accepted root was still the recorded predecessor.
	 */
	L3B_MUTATION_RESULT_RETAINED = 2,
};

struct l3b_mutation_v1 {
	/* `record.operation` is the operation identity, `record.state` the
	 * phase and `record.allocation.identity` the identity of this journal
	 * entry. */
	struct l3b_arena_record record;
	uint64_t sequence;
	uint64_t publisher;
	uint64_t cohort;
	uint64_t request_kind;
	uint64_t target;
	uint64_t reserved_count;
	uint64_t dependency_count;
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	struct l3b_allocation_ref accepted_result;
	struct l3b_allocation_ref d1_receipt;
	struct l3b_allocation_ref cp_drop_receipt;
	struct l3b_allocation_ref reserved[L3B_MUTATION_RESERVED_REFS];
	struct l3b_allocation_ref dependency[L3B_MUTATION_DEPENDENCY_REFS];
	uint64_t accepted_result_kind;
};

_Static_assert(
	sizeof(struct l3b_mutation_v1) == L3B_MUTATION_SLOT_BYTES,
	"mutation slot size"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, predecessor) == 88,
	"mutation predecessor position"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, reserved) == 168,
	"mutation reserved refs position"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, accepted_result_kind) == 680,
	"mutation accepted result position"
);

/* One reservation request: everything the journal must record before it can
 * seal the candidate manifest. */
struct l3b_mutation_request {
	uint64_t operation;
	uint64_t publisher;
	uint64_t cohort;
	uint64_t request_kind;
	uint64_t target;
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	const struct l3b_allocation_ref *reserved;
	uint64_t reserved_count;
	const struct l3b_allocation_ref *dependency;
	uint64_t dependency_count;
};

static inline bool
l3b_mutation_ref_valid(struct l3b_allocation_ref ref) {
	return ref.location != 0 && ref.identity != 0;
}

static inline bool
l3b_mutation_state_valid(uint64_t state) {
	return state >= L3B_MUTATION_RESERVED && state <= L3B_MUTATION_RETIRED;
}

/* Read the reservation cursor without acquiring the writer domain. */
static inline uint64_t
l3b_journal_sequence(const struct l3b_writer_domain_v1 *domain) {
	return domain == NULL
		       ? 0
		       : __atomic_load_n(&domain->sequence, __ATOMIC_SEQ_CST);
}

/* Read one record's phase. */
static inline uint64_t
l3b_mutation_state(const struct l3b_mutation_v1 *record) {
	return record == NULL ? 0
			      : __atomic_load_n(
					&record->record.state, __ATOMIC_SEQ_CST
				);
}

static inline bool
l3b_mutation_header_valid(const struct l3b_mutation_v1 *record) {
	return record != NULL &&
	       record->record.format == L3B_MUTATION_FORMAT_V1 &&
	       record->record.bytes == sizeof(*record) &&
	       record->record.operation != 0 &&
	       l3b_mutation_state_valid(record->record.state);
}

/* Resolve one journal slot out of the provisioned capacity. */
static inline struct l3b_mutation_v1 *
l3b_journal_slot(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t index
) {
	if (arena == NULL || domain == NULL || domain->mutation_slots == 0 ||
	    index >= domain->mutation_slots ||
	    domain->mutation_offset > arena->bytes ||
	    index > (arena->bytes - domain->mutation_offset) /
			    L3B_MUTATION_SLOT_BYTES) {
		return NULL;
	}
	const uint64_t offset =
		domain->mutation_offset + index * L3B_MUTATION_SLOT_BYTES;
	if (offset > arena->bytes ||
	    L3B_MUTATION_SLOT_BYTES > arena->bytes - offset) {
		return NULL;
	}
	struct l3b_mutation_v1 *slot = (void *)((char *)arena + offset);
	if (slot->record.bytes != 0 &&
	    (slot->record.format != L3B_MUTATION_FORMAT_V1 ||
	     slot->record.bytes != sizeof(*slot))) {
		return NULL;
	}

	return slot;
}

/* Reserve the next journal slot for one operation.
 *
 * The writer domain is single-writer, so the sequence and the slot are written
 * under that invariant with checked arithmetic, not with a compare/exchange
 * loop. A slot whose operation is not settled is never overwritten: with a full
 * journal the append is refused and the caller reports the truthful failure
 * instead of erasing evidence. */
static inline struct l3b_mutation_v1 *
l3b_journal_append(
	struct l3b_role_arena *arena,
	struct l3b_writer_domain_v1 *domain,
	const struct l3b_mutation_request *request
) {
	if (arena == NULL || domain == NULL || request == NULL ||
	    request->operation == 0 || request->publisher == 0 ||
	    !l3b_mutation_ref_valid(request->predecessor) ||
	    !l3b_mutation_ref_valid(request->candidate) ||
	    request->predecessor.location == request->candidate.location ||
	    request->reserved_count > L3B_MUTATION_RESERVED_REFS ||
	    request->dependency_count > L3B_MUTATION_DEPENDENCY_REFS ||
	    (request->reserved_count != 0 && request->reserved == NULL) ||
	    (request->dependency_count != 0 && request->dependency == NULL)) {
		return NULL;
	}
	for (uint64_t index = 0; index < request->reserved_count; ++index) {
		if (!l3b_mutation_ref_valid(request->reserved[index])) {
			return NULL;
		}
	}
	for (uint64_t index = 0; index < request->dependency_count; ++index) {
		if (!l3b_mutation_ref_valid(request->dependency[index])) {
			return NULL;
		}
	}
	if (domain->sequence == UINT64_MAX) {
		return NULL;
	}
	const uint64_t sequence = domain->sequence;
	struct l3b_mutation_v1 *slot = l3b_journal_slot(
		arena, domain, sequence % domain->mutation_slots
	);
	if (slot == NULL ||
	    __atomic_load_n(&slot->record.state, __ATOMIC_SEQ_CST) != 0 ||
	    __atomic_load_n(&slot->record.operation, __ATOMIC_SEQ_CST) != 0 ||
	    __atomic_load_n(&slot->record.bytes, __ATOMIC_SEQ_CST) != 0) {
		return NULL;
	}
	__atomic_store_n(&domain->sequence, sequence + 1, __ATOMIC_SEQ_CST);
	slot->sequence = sequence;
	slot->publisher = request->publisher;
	slot->cohort = request->cohort;
	slot->request_kind = request->request_kind;
	slot->target = request->target;
	slot->reserved_count = request->reserved_count;
	slot->dependency_count = request->dependency_count;
	slot->predecessor = request->predecessor;
	slot->candidate = request->candidate;
	if (request->reserved_count != 0) {
		memcpy(slot->reserved,
		       request->reserved,
		       request->reserved_count * sizeof(slot->reserved[0]));
	}
	if (request->dependency_count != 0) {
		memcpy(slot->dependency,
		       request->dependency,
		       request->dependency_count * sizeof(slot->dependency[0]));
	}
	slot->record.allocation.identity = sequence + 1;
	slot->record.bytes = sizeof(*slot);
	slot->record.operation = request->operation;
	/* The format and the state are the seal: nothing above is visible
	 * before every field is written. */
	__atomic_store_n(
		&slot->record.format, L3B_MUTATION_FORMAT_V1, __ATOMIC_SEQ_CST
	);
	__atomic_store_n(
		&slot->record.state, L3B_MUTATION_RESERVED, __ATOMIC_SEQ_CST
	);

	return slot;
}

/* Mark the record SEALED once the candidate manifest is sealed. */
static inline bool
l3b_mutation_seal(struct l3b_mutation_v1 *record) {
	if (!l3b_mutation_header_valid(record) ||
	    !l3b_mutation_ref_valid(record->candidate)) {
		return false;
	}
	if (l3b_mutation_state(record) == L3B_MUTATION_SEALED) {
		return true;
	}
	uint64_t expected = L3B_MUTATION_RESERVED;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&expected,
		L3B_MUTATION_SEALED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/* Record the exact D1 adoption receipt and move to D1_ADOPTED. */
static inline bool
l3b_mutation_adopt_d1(
	struct l3b_mutation_v1 *record, struct l3b_allocation_ref receipt
) {
	if (!l3b_mutation_header_valid(record) ||
	    !l3b_mutation_ref_valid(receipt)) {
		return false;
	}
	if (l3b_mutation_state(record) == L3B_MUTATION_D1_ADOPTED) {
		return record->d1_receipt.location == receipt.location &&
		       record->d1_receipt.identity == receipt.identity;
	}
	uint64_t expected = L3B_MUTATION_SEALED;
	if (__atomic_load_n(&record->record.state, __ATOMIC_SEQ_CST) != expected) {
		return false;
	}
	/* The receipt is recorded before the phase is published, so the phase
	 * alone never names an unknown adoption. */
	record->d1_receipt = receipt;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&expected,
		L3B_MUTATION_D1_ADOPTED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/* Move the accepted root from the recorded predecessor to the candidate.
 *
 * This is the sole acceptance point: it runs only from `D1_ADOPTED`, only when
 * the writer domain's accepted root is still the exact recorded predecessor,
 * and it publishes the phase only after the root and its result are recorded.
 */
static inline bool
l3b_mutation_accept(
	struct l3b_mutation_v1 *record, struct l3b_writer_domain_v1 *domain
) {
	if (!l3b_mutation_header_valid(record) || domain == NULL) {
		return false;
	}
	if (l3b_mutation_state(record) == L3B_MUTATION_ACCEPTED) {
		return record->accepted_result_kind ==
			       L3B_MUTATION_RESULT_ADOPTED &&
		       record->accepted_result.location ==
			       record->candidate.location &&
		       record->accepted_result.identity ==
			       record->candidate.identity;
	}
	if (l3b_mutation_state(record) != L3B_MUTATION_D1_ADOPTED ||
	    !l3b_mutation_ref_valid(record->candidate) ||
	    domain->accepted_root.location != record->predecessor.location ||
	    domain->accepted_root.identity != record->predecessor.identity) {
		return false;
	}
	/* The writer domain is single-writer: identity first, location last, so
	 * a reader that changes its mind about the location reads the matching
	 * identity. */
	domain->accepted_root.identity = record->candidate.identity;
	__atomic_store_n(
		&domain->accepted_root.location,
		record->candidate.location,
		__ATOMIC_SEQ_CST
	);
	record->accepted_result = record->candidate;
	record->accepted_result_kind = L3B_MUTATION_RESULT_ADOPTED;
	uint64_t expected = L3B_MUTATION_D1_ADOPTED;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&expected,
		L3B_MUTATION_ACCEPTED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/* Settle a never-published operation at CP_DROPPED.
 *
 * The caller claims the operation never reached acceptance. That claim is only
 * accepted when the writer domain proves the accepted root is still the exact
 * recorded predecessor; the comparison result is persisted in the record, and
 * any uncertainty (a different root, a later phase) retains the evidence and
 * refuses the transition. */
static inline bool
l3b_mutation_abandon(
	struct l3b_mutation_v1 *record, struct l3b_writer_domain_v1 *domain
) {
	if (!l3b_mutation_header_valid(record) || domain == NULL) {
		return false;
	}
	uint64_t state = l3b_mutation_state(record);
	if (state == L3B_MUTATION_CP_DROPPED) {
		return record->accepted_result_kind ==
		       L3B_MUTATION_RESULT_RETAINED;
	}
	if (state != L3B_MUTATION_RESERVED && state != L3B_MUTATION_SEALED &&
	    state != L3B_MUTATION_D1_ADOPTED) {
		return false;
	}
	if (domain->accepted_root.location != record->predecessor.location ||
	    domain->accepted_root.identity != record->predecessor.identity) {
		return false;
	}
	record->accepted_result = record->predecessor;
	record->accepted_result_kind = L3B_MUTATION_RESULT_RETAINED;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&state,
		L3B_MUTATION_CP_DROPPED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/* Record the exact operation's CP drop.
 *
 * Called after the RPC copied its accepted result and released every
 * preparation and object pointer. It is idempotent for that operation and
 * refuses another operation or a phase that never reached acceptance. */
static inline bool
l3b_mutation_record_cp_drop(
	struct l3b_mutation_v1 *record,
	uint64_t operation,
	struct l3b_allocation_ref receipt
) {
	if (!l3b_mutation_header_valid(record) || operation == 0 ||
	    record->record.operation != operation) {
		return false;
	}
	uint64_t state = l3b_mutation_state(record);
	if (state == L3B_MUTATION_CP_DROPPED) {
		return true;
	}
	if (state != L3B_MUTATION_ACCEPTED ||
	    !l3b_mutation_ref_valid(receipt)) {
		return false;
	}
	record->cp_drop_receipt = receipt;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&state,
		L3B_MUTATION_CP_DROPPED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}
