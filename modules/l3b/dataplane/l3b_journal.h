#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#include "l3b_accepted_snapshot.h"
#include "l3b_allocation.h"
#include "l3b_arena.h"
#include "l3b_writer.h"

/* Block 12 journal: the sealed record of one configuration mutation.
 *
 * Block 12 appends these records to the array the writer layout already
 * provisions: one slot per configured capacity, each slot exactly
 * L3B_MUTATION_SLOT_BYTES. The array is not addressed by any separate offset
 * table, because the record carries its own operation identity.
 *
 * A record never allocates and never owns memory. Every reference is an exact
 * {location, identity} pair sealed by its producer, and the record is rewritten
 * only by the shared writer domain, which alone advances the phase word by
 * monotonic compare/exchange. Nothing here recycles a slot: an open epoch never
 * reuses an offset.
 *
 * Each phase publishes one and only one proof of the operation's composition:
 * the reservation set for RESERVED, the sealed manifest for SEALED and later,
 * the D1 receipt from D1_ADOPTED. Equality of the accepted root with the
 * recorded predecessor proves that nothing was accepted; it never proves an
 * empty composition or a complete resource list. */

#define L3B_MUTATION_FORMAT_V1 UINT32_C(0x4d555431)

/* The operation's own bounded reference set: the records it pins directly.
 *
 * The rest of the inventory - one entry per configured link, real, counter and
 * receipt - is bounded by the reservation made before D1 and is enumerated by
 * the sealed manifest, which is written after that reservation and is therefore
 * never its source.
 *
 * The widest kind pins six: its primary record, its payload record, the
 * successor policy or projection, the session or counter context, the index or
 * parent membership, and the permit grant. The counts are checked against this
 * limit before any reference is read or reserved, so an oversized operation is
 * refused instead of silently truncated. */
#define L3B_MUTATION_REF_CAPACITY 32u

/* One operation of the ordered set the writer domain advances. Only a terminal
 * phase is reusable, and only by closed-epoch settlement. */
enum l3b_mutation_phase {
	L3B_MUTATION_UNUSED = 0,
	L3B_MUTATION_RESERVED = 1,
	L3B_MUTATION_SEALED,
	L3B_MUTATION_D1_ADOPTED,
	L3B_MUTATION_ACCEPTED,
	L3B_MUTATION_CP_DROPPED,
	L3B_MUTATION_DRAINED,
	L3B_MUTATION_RETIRED,
};

/* The v2 token pair: an epoch followed by one nonzero immutable record
 * identity, stored as decoded numbers and encoded as 8-byte big-endian on the
 * wire.
 *
 * A token handed to a caller names the currently open epoch, so reopening
 * fences it while the immutable record it names stays unchanged. The accepted
 * pair is the exception: it preserves the epoch of the original result, so
 * recovery reproduces the exact token already returned instead of deriving a
 * new one. Neither half is ever rederived from the reading epoch. */
struct l3b_mutation_token_v1 {
	uint64_t epoch;
	uint64_t identity;
};

struct l3b_mutation_v1 {
	struct l3b_arena_record record;
	uint64_t publisher_incarnation;
	/* The epoch this operation runs in. A token from a preceding epoch is
	 * refused before D1, so this is also the epoch of the accepted result
	 * and the only epoch recovery may use to rebuild it. */
	uint64_t epoch;
	uint64_t request_kind;
	/* Identity of the object the operation changes, in this operation's
	 * epoch: the reserved record for a create, the object named by the
	 * request's conditional token for an update or delete. O01 is not a
	 * mutation and has no record here: issuing a permit is a separate path
	 * that reserves no object. For O09 and O10 the parent virtual-service
	 * token is not the target set either: the authored vector is resolved
	 * in authored order by complete key and incarnation, and those targets
	 * are manifest entries. */
	uint64_t target_identity;
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	/* The sealed operation manifest: the exact reserved inventory, sealed
	 * before D1 adoption. A SEALED operation is therefore fully enumerable
	 * without a D1 receipt, which is the branch closed settlement must be
	 * able to complete. */
	struct l3b_allocation_ref manifest;
	struct l3b_allocation_ref d1_receipt;
	/* The exact accepted result: the pair the caller was answered with.
	 * Both halves come from one sealed object, the candidate row's
	 * successor record for this kind, never from the index row, which
	 * carries only the name, the record reference and the member revision,
	 * and never from the accepted-root identity, which names the snapshot.
	 * The token names that record and the incarnation is that record's own
	 * stable identity, which an update preserves while the record and the
	 * policy change underneath. When the process stopped after the root
	 * compare/exchange and before this field was written, recovery rebuilds
	 * the same pair from the same sealed row. A create matches the row by
	 * the identity it reserved; an update or delete cannot, because its
	 * target identity names the record being replaced, so it resolves the
	 * predecessor row's key first and matches the candidate row by that
	 * key. Kinds whose response body is empty carry a zero identity, but
	 * the empty body is only the shape of the RPC: it proves nothing. A
	 * delete is proved by the sealed pair, the exact prior row in the
	 * predecessor snapshot and its absence together with its parent
	 * membership in the sealed candidate. */
	struct l3b_mutation_token_v1 accepted;
	/* The exact operation outcome, sealed once in one receipt whose class
	 * distinguishes three cases: a normal CP drop after the publisher
	 * released every preparation pointer, an accepted takeover by the
	 * retaining supervisor after the candidate became current, and an
	 * unaccepted takeover after the candidate was proved unpublished. The
	 * receipt carries the accepted result and the drop, or the classified
	 * never-published outcome with the takeover proof that fenced the
	 * former owner. It is never rewritten: a repeated or conflicting write
	 * is refused, so a takeover cannot replace a drop that is already
	 * sealed. */
	struct l3b_allocation_ref outcome_receipt;
	uint64_t retirement_result;
	uint32_t reserved_count;
	uint32_t dependency_count;
	struct l3b_allocation_ref refs[L3B_MUTATION_REF_CAPACITY];
};

/* Report whether an operation's reference counts fit the sealed array. */
static inline bool
l3b_mutation_refs_fit(uint32_t reserved, uint32_t dependency) {
	return (uint64_t)reserved + (uint64_t)dependency <=
	       L3B_MUTATION_REF_CAPACITY;
}

_Static_assert(
	sizeof(struct l3b_mutation_v1) == L3B_MUTATION_SLOT_BYTES,
	"mutation slot size"
);
_Static_assert(
	_Alignof(struct l3b_mutation_v1) == L3B_ROLE_ARENA_ALIGNMENT,
	"mutation slot alignment"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, record) == 0, "mutation record prefix"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, target_identity) == 56,
	"mutation target offset"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, predecessor) == 64,
	"mutation predecessor offset"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, manifest) == 96,
	"mutation manifest offset"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, accepted) == 128,
	"mutation accepted offset"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, outcome_receipt) == 144,
	"mutation outcome offset"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, refs) == 176, "mutation refs offset"
);
_Static_assert(
	offsetof(struct l3b_mutation_v1, refs) +
			L3B_MUTATION_REF_CAPACITY *
				sizeof(struct l3b_allocation_ref) ==
		sizeof(struct l3b_mutation_v1),
	"mutation refs tail"
);
_Static_assert(L3B_MUTATION_RETIRED == 7, "mutation terminal phase");

/* Result of an exact row lookup.
 *
 * Absence and unprovability are different answers: a snapshot whose rows cannot
 * be attributed proves nothing, so no caller can read "not found" out of it. */
enum l3b_row_lookup {
	L3B_ROW_FOUND = 1,
	L3B_ROW_ABSENT,
	L3B_ROW_UNPROVABLE,
};

/* The kind a row belongs to, in the order the snapshot stores its segments. */
enum l3b_snapshot_kind {
	L3B_SNAPSHOT_SERVICE = 1,
	L3B_SNAPSHOT_VIRTUAL_SERVICE,
	L3B_SNAPSHOT_MODULE_CONFIG,
};

/* Resolve a snapshot through the single validated path.
 *
 * Format, sealed state, declared length, the mapping boundary, the reference,
 * the operation and the checksum are all certified by
 * l3b_accepted_snapshot_resolve_exact; this header never repeats that check, so
 * there is no second, weaker validation to trust by mistake. */
static inline const struct l3b_accepted_snapshot_v1 *
l3b_mutation_snapshot(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	uint64_t operation
) {
	return l3b_accepted_snapshot_resolve_exact(
		view, profile, blocks, ref, operation
	);
}

/* Resolve one kind's row segment of an already resolved snapshot. */
static inline bool
l3b_mutation_segment(
	const struct l3b_accepted_snapshot_v1 *snapshot,
	uint64_t kind,
	size_t *first,
	size_t *count
) {
	if (snapshot == NULL || first == NULL || count == NULL) {
		return false;
	}
	const size_t services = snapshot->service_count;
	const size_t virtual_services = snapshot->virtual_service_count;
	const size_t module_configs = snapshot->module_config_count;
	if (services > SIZE_MAX - virtual_services ||
	    services + virtual_services > SIZE_MAX - module_configs) {
		return false;
	}
	switch (kind) {
	case L3B_SNAPSHOT_SERVICE:
		*first = 0;
		*count = services;
		return true;
	case L3B_SNAPSHOT_VIRTUAL_SERVICE:
		*first = services;
		*count = virtual_services;
		return true;
	case L3B_SNAPSHOT_MODULE_CONFIG:
		*first = services + virtual_services;
		*count = module_configs;
		return true;
	default:
		return false;
	}
}

/* Locate the one row of this kind that carries this record identity.
 *
 * The snapshot validates strictly increasing names per segment but never makes
 * record identities unique, so a second match is a conflict rather than a tie
 * to break. Zero matches and two matches both return UNPROVABLE. */
static inline enum l3b_row_lookup
l3b_mutation_row_exact(
	const struct l3b_accepted_snapshot_v1 *snapshot,
	uint64_t kind,
	struct l3b_allocation_ref record,
	const struct l3b_accepted_snapshot_row **row
) {
	size_t first = 0;
	size_t count = 0;
	if (row == NULL || record.location == 0 || record.identity == 0 ||
	    !l3b_mutation_segment(snapshot, kind, &first, &count)) {
		return L3B_ROW_UNPROVABLE;
	}
	const struct l3b_accepted_snapshot_row *found = NULL;
	for (size_t index = 0; index < count; ++index) {
		const struct l3b_accepted_snapshot_row *current =
			&snapshot->rows[first + index];
		if (current->record.location != record.location ||
		    current->record.identity != record.identity) {
			continue;
		}
		if (found != NULL) {
			return L3B_ROW_UNPROVABLE;
		}
		found = current;
	}
	if (found == NULL) {
		return L3B_ROW_ABSENT;
	}
	*row = found;

	return L3B_ROW_FOUND;
}

/* Locate the one row of this kind with this key. The same exactly-one rule and
 * the same separation of absence from unprovability apply. */
static inline enum l3b_row_lookup
l3b_mutation_row_named(
	const struct l3b_accepted_snapshot_v1 *snapshot,
	uint64_t kind,
	const struct l3b_accepted_name *name,
	const struct l3b_accepted_snapshot_row **row
) {
	size_t first = 0;
	size_t count = 0;
	if (row == NULL || name == NULL ||
	    !l3b_mutation_segment(snapshot, kind, &first, &count)) {
		return L3B_ROW_UNPROVABLE;
	}
	const struct l3b_accepted_snapshot_row *found = NULL;
	for (size_t index = 0; index < count; ++index) {
		const struct l3b_accepted_snapshot_row *current =
			&snapshot->rows[first + index];
		if (l3b_accepted_name_compare(&current->name, name) != 0) {
			continue;
		}
		if (found != NULL) {
			return L3B_ROW_UNPROVABLE;
		}
		found = current;
	}
	if (found == NULL) {
		return L3B_ROW_ABSENT;
	}
	*row = found;

	return L3B_ROW_FOUND;
}

/* How a delete proof ended.
 *
 * A delete is proved only when both halves are provable; a missing or ambiguous
 * row is not a proof, and a parent whose membership cannot be read is not a
 * proof either. The three answers keep those apart. */
enum l3b_delete_verdict {
	L3B_DELETE_PROVED = 1,
	L3B_DELETE_NOT_PROVED,
	L3B_DELETE_UNPROVABLE,
};

/* Prove that a delete removed exactly this object.
 *
 * The empty response body is not evidence, and absence is accepted only on
 * resolved snapshots: the exact row must be FOUND in the predecessor by this
 * kind and target, and the same key must be ABSENT in the sealed candidate.
 *
 * A virtual service additionally needs proof that it left the exact member
 * index of its parent Service (Design:336-337). That index lives in the sealed
 * Service record, which is not among the accepted headers, and a moved member
 * revision does not say WHICH member left. So this function reports UNPROVABLE
 * for a virtual service instead of accepting a weaker signal: the caller must
 * prove membership removal from the sealed index once that record is accepted.
 *
 * Other kinds carry no parent member set, so their proof is the snapshot pair
 * alone. */
static inline enum l3b_delete_verdict
l3b_mutation_delete_proved(
	const struct l3b_accepted_snapshot_v1 *predecessor,
	const struct l3b_accepted_snapshot_v1 *candidate,
	uint64_t kind,
	struct l3b_allocation_ref target
) {
	const struct l3b_accepted_snapshot_row *before = NULL;
	const struct l3b_accepted_snapshot_row *after = NULL;
	if (l3b_mutation_row_exact(predecessor, kind, target, &before) !=
	    L3B_ROW_FOUND) {
		return L3B_DELETE_UNPROVABLE;
	}
	switch (l3b_mutation_row_named(candidate, kind, &before->name, &after)
	) {
	case L3B_ROW_ABSENT:
		break;
	case L3B_ROW_FOUND:
		return L3B_DELETE_NOT_PROVED;
	default:
		return L3B_DELETE_UNPROVABLE;
	}
	if (kind == L3B_SNAPSHOT_VIRTUAL_SERVICE) {
		return L3B_DELETE_UNPROVABLE;
	}

	return L3B_DELETE_PROVED;
}

/* Phase transitions of one operation.
 *
 * The record above is the evidence; these functions are the only writers of
 * it, and each advances the phase by monotonic compare/exchange from the one
 * phase that allows it. Nothing here allocates: a slot is resolved out of the
 * array the writer layout already provisions, and a slot whose operation did
 * not settle is never overwritten.
 *
 * The chain is RESERVED -> SEALED -> D1_ADOPTED -> ACCEPTED -> CP_DROPPED.
 * The candidate manifest is sealed into the record *before* the D1 receipt is
 * adopted, so D1 always names a complete inventory. The root compare/exchange
 * happens in l3b_mutation_accept from D1_ADOPTED only and is the single
 * irreversible acceptance point; the accepted result is recorded before the
 * ACCEPTED phase is published, so a reply can never name a result the record
 * does not carry.
 *
 * The cohort of an operation is its epoch, the only cohort identity the
 * instance stores: a token or a claim from another epoch is refused before the
 * root is touched.
 */

/* One reservation request: everything the record must carry before the
 * candidate manifest can be sealed. `refs` holds the reserved entries first and
 * the dependency entries after them, and both counts are checked against the
 * provisioned capacity before any reference is read. */
struct l3b_mutation_request {
	uint64_t operation;
	uint64_t publisher_incarnation;
	uint64_t epoch;
	uint64_t request_kind;
	uint64_t target_identity;
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	const struct l3b_allocation_ref *refs;
	uint32_t reserved_count;
	uint32_t dependency_count;
};

static inline uint64_t
l3b_mutation_state(const struct l3b_mutation_v1 *record) {
	return record == NULL ? 0
			      : __atomic_load_n(
					&record->record.state, __ATOMIC_SEQ_CST
				);
}

/* Read the reservation cursor without acquiring the writer domain. */
static inline uint64_t
l3b_journal_sequence(const struct l3b_writer_domain_v1 *domain) {
	return domain == NULL
		       ? 0
		       : __atomic_load_n(&domain->sequence, __ATOMIC_SEQ_CST);
}

static inline bool
l3b_mutation_refs_valid(const struct l3b_allocation_ref *refs, uint32_t count) {
	for (uint32_t index = 0; index < count; ++index) {
		if (refs[index].location == 0 || refs[index].identity == 0) {
			return false;
		}
	}
	return true;
}

static inline bool
l3b_mutation_blank(const struct l3b_mutation_v1 *record) {
	static const struct l3b_mutation_v1 blank;
	return memcmp(record, &blank, sizeof(blank)) == 0;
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
	    domain->mutation_offset > arena->bytes) {
		return NULL;
	}
	const uint64_t offset =
		domain->mutation_offset + index * L3B_MUTATION_SLOT_BYTES;
	if (offset > arena->bytes ||
	    L3B_MUTATION_SLOT_BYTES > arena->bytes - offset) {
		return NULL;
	}
	return (void *)((char *)arena + offset);
}

/* A well-formed header that also belongs to this exact slot. The slot index is
 * part of the record identity, so a record copied into another slot is not a
 * record of that slot. */
static inline bool
l3b_mutation_header_valid(
	const struct l3b_mutation_v1 *record, uint64_t index
) {
	if (record == NULL) {
		return false;
	}
	const uint64_t state = l3b_mutation_state(record);
	return record->record.format == L3B_MUTATION_FORMAT_V1 &&
	       record->record.bytes == sizeof(*record) &&
	       record->record.operation != 0 &&
	       record->record.allocation.identity == index + 1 &&
	       record->publisher_incarnation != 0 && record->epoch != 0 &&
	       record->predecessor.location != 0 &&
	       record->predecessor.identity != 0 &&
	       record->candidate.location != 0 &&
	       record->candidate.identity != 0 &&
	       record->predecessor.location != record->candidate.location &&
	       l3b_mutation_refs_fit(
		       record->reserved_count, record->dependency_count
	       ) &&
	       state >= L3B_MUTATION_RESERVED &&
	       state <= L3B_MUTATION_RETIRED &&
	       l3b_mutation_refs_valid(
		       record->refs,
		       record->reserved_count + record->dependency_count
	       );
}

/* Refuse a second record of the same operation in the open journal. */
static inline bool
l3b_journal_operation_absent_elsewhere(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t operation,
	uint64_t except
) {
	const uint64_t cursor = l3b_journal_sequence(domain);
	if (cursor > domain->mutation_slots) {
		return false;
	}
	for (uint64_t index = 0; index < cursor; ++index) {
		if (index == except) {
			continue;
		}
		const struct l3b_mutation_v1 *slot =
			l3b_journal_slot(arena, domain, index);
		if (slot == NULL || slot->record.operation == operation) {
			return false;
		}
	}
	return true;
}

/* A well-formed header is not proof that the slot belongs to this writer. */
static inline struct l3b_mutation_v1 *
l3b_journal_resolve_record(
	struct l3b_role_arena *arena,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t index
) {
	if (domain == NULL || index >= l3b_journal_sequence(domain)) {
		return NULL;
	}
	struct l3b_mutation_v1 *slot = l3b_journal_slot(arena, domain, index);
	if (!l3b_mutation_header_valid(slot, index) ||
	    slot->publisher_incarnation != domain->owner_incarnation ||
	    slot->epoch != domain->epoch ||
	    !l3b_journal_operation_absent_elsewhere(
		    arena, domain, slot->record.operation, index
	    )) {
		return NULL;
	}
	return slot;
}

/* Reserve the next journal slot for one operation.
 *
 * The writer domain is single-writer, so the cursor and the slot are written
 * under that invariant with checked arithmetic. A slot whose operation did not
 * settle is never overwritten: with a full journal the append is refused and
 * the caller reports the truthful failure instead of erasing evidence. */
static inline struct l3b_mutation_v1 *
l3b_journal_append(
	struct l3b_role_arena *arena,
	struct l3b_writer_domain_v1 *domain,
	const struct l3b_mutation_request *request
) {
	if (arena == NULL || domain == NULL || request == NULL ||
	    request->operation == 0 || request->publisher_incarnation == 0 ||
	    request->publisher_incarnation != domain->owner_incarnation ||
	    request->epoch == 0 || request->epoch != domain->epoch ||
	    request->predecessor.location == 0 ||
	    request->predecessor.identity == 0 ||
	    request->candidate.location == 0 ||
	    request->candidate.identity == 0 ||
	    request->predecessor.location == request->candidate.location ||
	    !l3b_mutation_refs_fit(
		    request->reserved_count, request->dependency_count
	    ) ||
	    (request->reserved_count + request->dependency_count != 0 &&
	     request->refs == NULL) ||
	    !l3b_mutation_refs_valid(
		    request->refs,
		    request->reserved_count + request->dependency_count
	    )) {
		return NULL;
	}
	if (domain->sequence >= domain->mutation_slots ||
	    !l3b_journal_operation_absent_elsewhere(
		    arena, domain, request->operation, UINT64_MAX
	    )) {
		return NULL;
	}
	const uint64_t sequence = l3b_journal_sequence(domain);
	struct l3b_mutation_v1 *slot =
		l3b_journal_slot(arena, domain, sequence);
	if (slot == NULL || !l3b_mutation_blank(slot)) {
		return NULL;
	}
	__atomic_store_n(&domain->sequence, sequence + 1, __ATOMIC_SEQ_CST);
	slot->publisher_incarnation = request->publisher_incarnation;
	slot->epoch = request->epoch;
	slot->request_kind = request->request_kind;
	slot->target_identity = request->target_identity;
	slot->predecessor = request->predecessor;
	slot->candidate = request->candidate;
	slot->reserved_count = request->reserved_count;
	slot->dependency_count = request->dependency_count;
	if (request->reserved_count + request->dependency_count != 0) {
		memcpy(slot->refs,
		       request->refs,
		       (request->reserved_count + request->dependency_count) *
			       sizeof(slot->refs[0]));
	}
	slot->record.allocation.identity = sequence + 1;
	slot->record.bytes = sizeof(*slot);
	slot->record.operation = request->operation;
	/* The format and the phase are the seal: nothing above is visible
	 * before every field is written. */
	__atomic_store_n(
		&slot->record.format, L3B_MUTATION_FORMAT_V1, __ATOMIC_SEQ_CST
	);
	__atomic_store_n(
		&slot->record.state, L3B_MUTATION_RESERVED, __ATOMIC_SEQ_CST
	);

	return slot;
}

/* Forward declaration: the definition below follows the seal helper that
 * calls it. */
static inline bool
l3b_mutation_candidate_matches(
	const struct l3b_mutation_v1 *record,
	const struct l3b_accepted_snapshot_v1 *snapshot
);

/* Record the sealed candidate manifest and publish SEALED.
 *
 * The manifest is the exact inventory the D1 receipt will name, and it is
 * written before the phase, so a SEALED record is fully enumerable without a D1
 * receipt. Before the phase is published the sealed candidate itself has to
 * resolve: the record may not claim an inventory that is not there. A repeated
 * seal of the same manifest is not an error; another manifest is refused. */
static inline bool
l3b_mutation_seal(
	struct l3b_mutation_v1 *record,
	uint64_t index,
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref manifest
) {
	if (!l3b_mutation_header_valid(record, index) ||
	    manifest.location == 0 || manifest.identity == 0) {
		return false;
	}
	const struct l3b_accepted_snapshot_v1 *sealed = l3b_mutation_snapshot(
		view,
		profile,
		blocks,
		record->candidate,
		record->record.operation
	);
	// The manifest reference is recorded, not resolved: its format, length
	// and composition belong to the manifest owner, and this check does not
	// substitute the candidate snapshot for the full inventory.
	if (!l3b_mutation_candidate_matches(record, sealed)) {
		return false;
	}
	const uint64_t state = l3b_mutation_state(record);
	if (state == L3B_MUTATION_SEALED || state == L3B_MUTATION_D1_ADOPTED ||
	    state == L3B_MUTATION_ACCEPTED ||
	    state == L3B_MUTATION_CP_DROPPED) {
		return record->manifest.location == manifest.location &&
		       record->manifest.identity == manifest.identity;
	}
	if (state != L3B_MUTATION_RESERVED) {
		return false;
	}
	uint64_t expected = L3B_MUTATION_RESERVED;
	record->manifest = manifest;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&expected,
		L3B_MUTATION_SEALED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

static inline bool
l3b_mutation_ref_equal(
	struct l3b_allocation_ref a, struct l3b_allocation_ref b
) {
	return a.location == b.location && a.identity == b.identity;
}

/* The sealed D1 receipt, reduced to the pair this record stores.
 *
 * The receipt itself lives in block 11. Its body is resolved and verified
 * against this record, the expected cohort and the sealed candidate before this
 * function is called; only the address is recorded here, because the 688-byte
 * record has no room for a second copy and the receipt is the authority. */
struct l3b_mutation_d1 {
	struct l3b_allocation_ref receipt;
	struct l3b_allocation_ref cohort;
};

/* Record the exact D1 adoption receipt and move to D1_ADOPTED.
 *
 * D1 has to name this operation: the same cohort (epoch), publisher, request
 * kind, target and the sealed candidate this record reserved. A receipt that
 * names another operation of the same epoch is refused, not adopted, and the
 * phase stays SEALED. A record cannot reach here without a sealed manifest, so
 * D1 never names an inventory the record does not carry. */
static inline bool
l3b_mutation_adopt_d1(
	struct l3b_mutation_v1 *record,
	uint64_t index,
	const struct l3b_mutation_d1 *d1
) {
	if (!l3b_mutation_header_valid(record, index) || d1 == NULL ||
	    d1->receipt.location == 0 || d1->receipt.identity == 0 ||
	    d1->cohort.location == 0 || d1->cohort.identity == 0) {
		return false;
	}
	const uint64_t state = l3b_mutation_state(record);
	if (state == L3B_MUTATION_D1_ADOPTED ||
	    state == L3B_MUTATION_ACCEPTED ||
	    state == L3B_MUTATION_CP_DROPPED) {
		return record->d1_receipt.location == d1->receipt.location &&
		       record->d1_receipt.identity == d1->receipt.identity;
	}
	if (state != L3B_MUTATION_SEALED || record->manifest.location == 0 ||
	    record->manifest.identity == 0) {
		return false;
	}
	uint64_t expected = L3B_MUTATION_SEALED;
	/* The receipt is recorded before the phase is published, so the phase
	 * alone never names an unknown adoption. */
	record->d1_receipt = d1->receipt;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&expected,
		L3B_MUTATION_D1_ADOPTED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

static inline bool
l3b_mutation_candidate_matches(
	const struct l3b_mutation_v1 *record,
	const struct l3b_accepted_snapshot_v1 *snapshot
) {
	return snapshot != NULL &&
	       snapshot->record.operation == record->record.operation &&
	       l3b_mutation_ref_equal(
		       snapshot->predecessor, record->predecessor
	       );
}

static inline bool
l3b_mutation_result_pending(const struct l3b_mutation_v1 *record) {
	return record->accepted.epoch == 0 && record->accepted.identity == 0;
}

/* Accept only by publishing the exact candidate under writer exclusion.
 *
 * The caller owns the predecessor guard and the candidate's structural right.
 * The journal phase follows the mapped compare/exchange and cannot undo
 * acceptance. The accepted result is written before the phase is published, and
 * it is the answer the caller will give: a phase without a result would be a
 * reply nobody could prove. The result of a kind whose response is empty names
 * no record, and the result of every other kind names one. The empty body
 * proves nothing, so the proof of the deletion stays with the caller. */
static inline bool
l3b_mutation_accept(
	struct l3b_mutation_v1 *record,
	uint64_t index,
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_writer_domain_v1 *domain,
	uint64_t epoch,
	struct l3b_root_guard *guard,
	struct l3b_mutation_token_v1 result,
	bool response_empty
) {
	if (!l3b_mutation_header_valid(record, index) ||
	    l3b_mutation_state(record) != L3B_MUTATION_D1_ADOPTED ||
	    domain == NULL || epoch == 0 || domain->epoch != epoch ||
	    !l3b_writer_admitted(domain) || record->manifest.location == 0 ||
	    record->d1_receipt.location == 0 ||
	    !l3b_mutation_result_pending(record) || result.epoch == 0 ||
	    (result.identity == 0) != response_empty) {
		return false;
	}
	const struct l3b_accepted_snapshot_v1 *candidate =
		l3b_mutation_snapshot(
			view,
			profile,
			blocks,
			record->candidate,
			record->record.operation
		);
	if (!l3b_mutation_candidate_matches(record, candidate) ||
	    !l3b_arena_root_publish(
		    view,
		    profile,
		    blocks,
		    guard,
		    record->predecessor,
		    record->candidate
	    )) {
		return false;
	}
	uint64_t expected = L3B_MUTATION_D1_ADOPTED;
	record->accepted = result;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&expected,
		L3B_MUTATION_ACCEPTED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/* Record the exact operation's CP drop.
 *
 * Called after the caller copied the accepted result and released every
 * preparation pointer. It is idempotent for that operation and refuses another
 * operation or a phase that never reached acceptance. The class is not a
 * parameter: the caller reads the sealed outcome receipt from block 11 and only
 * a sealed NORMAL_DROP reaches here, because a reference pair alone proves no
 * class. */
static inline bool
l3b_mutation_record_cp_drop(
	struct l3b_mutation_v1 *record,
	uint64_t index,
	uint64_t operation,
	struct l3b_allocation_ref outcome
) {
	if (!l3b_mutation_header_valid(record, index) || operation == 0 ||
	    record->record.operation != operation) {
		return false;
	}
	uint64_t state = l3b_mutation_state(record);
	if (state == L3B_MUTATION_CP_DROPPED) {
		return record->outcome_receipt.location == outcome.location &&
		       record->outcome_receipt.identity == outcome.identity;
	}
	if (state != L3B_MUTATION_ACCEPTED || outcome.location == 0 ||
	    outcome.identity == 0 || l3b_mutation_result_pending(record)) {
		return false;
	}
	record->outcome_receipt = outcome;

	return __atomic_compare_exchange_n(
		&record->record.state,
		&state,
		L3B_MUTATION_CP_DROPPED,
		false,
		__ATOMIC_SEQ_CST,
		__ATOMIC_SEQ_CST
	);
}

/* Resolve only an already provisioned, claimed journal. */
static inline struct l3b_role_arena *
l3b_mutation_arena(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	return l3b_role_arena_resolve(
		view,
		profile,
		blocks,
		L3B_WRITER_ARENA_BLOCK,
		L3B_WRITER_ARENA_ROLE,
		L3B_WRITER_ARENA_FORMAT
	);
}
