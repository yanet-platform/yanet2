#pragma once

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#include "l3b_allocation.h"
#include "l3b_arena.h"
#include "l3b_enrollment.h"
#include "l3b_journal.h"

/* Block 11 receipts: the sealed proofs an accepted-root operation leaves
 * behind.
 *
 * The records here are not a second journal. Block 12 owns the operation and
 * its phase; block 11 owns the evidence that the operation's inventory was
 * sealed before the root compare/exchange (D1), the exact result it returned
 * (D2), the exact outcome it left (the outcome receipt) and the classification
 * of a closed epoch (the epoch-recovery receipt).
 *
 * Every record starts with the arena record and carries no pointer. Every
 * capacity below is supplied by the caller: the profile does not exist yet, so
 * this header defines no default and no constant capacity. */

#define L3B_D1_RECEIPT_FORMAT_V1 UINT32_C(0x44315231)
#define L3B_D2_RECEIPT_FORMAT_V1 UINT32_C(0x44325232)
#define L3B_OUTCOME_RECEIPT_FORMAT_V1 UINT32_C(0x4f555431)
#define L3B_EPOCH_RECOVERY_FORMAT_V1 UINT32_C(0x45524331)

/* The operation manifest: the full composition one mutation binds before its
 * D1 receipt is sealed.
 *
 * This is not the dataplane assignment manifest (`L3BWDA1`). It names the exact
 * request, operation, epoch, publisher incarnation, predecessor, candidate,
 * cohort, reservation and dependencies of one operation, and its SHA-256 is the
 * digest D1 carries. A cell is fixed: the manifest is written into the cell of
 * its journal slot and never appended, so the payload is bounded by the frozen
 * reference capacity. */
#define L3B_MANIFEST_FORMAT_V1 UINT32_C(0x4d463152)
#define L3B_MANIFEST_MAX_PAYLOAD UINT32_C(652)
#define L3B_MANIFEST_SEALED UINT64_C(1)

/* The aligned cell step: the arena record, the maximum payload, rounded up to
 * the arena alignment. It is derived here so every reader computes one number.
 */
#define L3B_MANIFEST_CELL_BYTES                                                \
	((sizeof(struct l3b_arena_record) + L3B_MANIFEST_MAX_PAYLOAD + 7u) &   \
	 ~(size_t)7u)

/* Block 11 is its own role arena. Role numbers are per block, so 11 belongs to
 * block 11 the way 1 belongs to the accepted snapshot and 12 to the writer. The
 * profile that provisions it supplies the claim and the extent. */
#define L3B_BLOCK11_ARENA_ROLE UINT32_C(11)
#define L3B_BLOCK11_ARENA_FORMAT UINT64_C(0x5245433100000001)

/* A receipt is sealed once: the state word is stored last, so a sealed receipt
 * is never partially visible and a second seal is refused. */
#define L3B_RECEIPT_SEALED UINT64_C(1)

/* How an operation ended. A normal drop is written by the publisher once it has
 * released every preparation pointer; the two takeover classes are written by
 * the retaining supervisor during recovery, and only when no drop is sealed. */
enum l3b_outcome_class {
	L3B_OUTCOME_NORMAL_DROP = 1,
	L3B_OUTCOME_ACCEPTED_TAKEOVER,
	L3B_OUTCOME_UNACCEPTED_TAKEOVER,
};

/* What recovery proved about the root of a closed epoch. */
enum l3b_root_classification {
	L3B_ROOT_RESERVED = 1,
	L3B_ROOT_SEALED,
	L3B_ROOT_D1_ADOPTED,
	L3B_ROOT_ACCEPTED,
	L3B_ROOT_UNPROVABLE,
};

/* D1 adoption: the inventory sealed before the root compare/exchange.
 *
 * The digest covers the sealed candidate manifest, so D1 names the exact
 * inventory the accepted root was published with. It is written at step 7 and
 * therefore exists before the irreversible point. */
struct l3b_d1_receipt_v1 {
	struct l3b_arena_record record;
	uint64_t operation;
	uint64_t publisher_incarnation;
	uint64_t epoch;
	uint64_t request_kind;
	uint64_t target_identity;
	struct l3b_allocation_ref cohort;
	struct l3b_allocation_ref snapshot;
	uint8_t manifest_digest[32];
	uint32_t reserved_records;
	uint32_t record_bytes;
	uint64_t checksum;
};

/* D2 result: the exact token returned to the caller, stored as bytes.
 *
 * It is not a reference to a token and not a re-derivation: the pair is the
 * result itself, so recovery reproduces it instead of reading the newest object
 * token. The incarnation is stored too, because the reply carries the whole
 * AcceptedVersion pair and the outcome receipt is written only later; the
 * predecessor and candidate refs plus the accepted checksum are the integrity
 * half, added to the exact bytes, not a substitute for them. */
struct l3b_d2_receipt_v1 {
	struct l3b_arena_record record;
	uint64_t operation;
	uint64_t epoch;
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	struct l3b_mutation_token_v1 accepted;
	uint64_t accepted_checksum;
	struct l3b_allocation_ref d1_receipt;
	uint64_t accepted_incarnation;
	uint64_t checksum;
};

/* The exact outcome: one sealed receipt in one of three classes.
 *
 * The takeover proof is the fencing evidence of the former owner, present only
 * in the two takeover classes. A repeated or conflicting write is refused, so a
 * takeover can never replace a drop that is already sealed. */
struct l3b_outcome_receipt_v1 {
	struct l3b_arena_record record;
	uint64_t operation;
	uint64_t class;
	struct l3b_mutation_token_v1 accepted;
	uint64_t accepted_incarnation;
	uint64_t drop_sequence;
	struct l3b_allocation_ref takeover_proof;
	uint64_t takeover_incarnation;
	uint64_t takeover_operation;
	uint64_t checksum;
};

/* One settled record of a closed epoch: the exact class proved for it and the
 * sealed evidence that proves it. No aggregate count stands in for this list.
 */
struct l3b_epoch_settlement_v1 {
	struct l3b_allocation_ref record;
	uint64_t class;
	struct l3b_allocation_ref evidence;
};

/* Epoch recovery: what the retaining supervisor proved before reopening.
 *
 * The entries follow the prefix in the same sealed record, one per settled
 * journal record of the closed epoch, so the bound is the closed epoch's slots.
 */
struct l3b_epoch_recovery_v1 {
	struct l3b_arena_record record;
	uint64_t old_epoch;
	uint64_t next_epoch;
	struct l3b_allocation_ref roster;
	uint64_t slot_incarnations[2];
	uint64_t root_classification;
	uint32_t entries;
	uint32_t reserved;
	uint64_t checksum;
	struct l3b_epoch_settlement_v1 settlement[];
};

_Static_assert(sizeof(struct l3b_d1_receipt_v1) == 152, "d1 receipt size");
_Static_assert(sizeof(struct l3b_d2_receipt_v1) == 136, "d2 receipt size");
_Static_assert(
	sizeof(struct l3b_outcome_receipt_v1) == 120, "outcome receipt size"
);
_Static_assert(
	sizeof(struct l3b_epoch_settlement_v1) == 40, "epoch settlement size"
);
_Static_assert(
	sizeof(struct l3b_epoch_recovery_v1) == 104,
	"epoch recovery prefix size"
);
_Static_assert(
	offsetof(struct l3b_epoch_recovery_v1, settlement) == 104,
	"epoch recovery entries offset"
);
_Static_assert(sizeof(struct l3b_role_arena) == 40, "block 11 prefix size");

/* The reservation intent: what the operation is about to reserve, published
 * before the first byte it can change.
 *
 * It lives in block 11 rather than in the journal slot because the journal slot
 * is fixed at L3B_MUTATION_SLOT_BYTES and cannot grow, and because a cursor
 * alone is ambiguous across arenas: the same value occurs in the module-config
 * arena, the index arena and the block-8 extent. The cell names the kind, the
 * area and the position inside it, and it is published by a single state word
 * so recovery resolves the marker identically before and after every other
 * store.
 *
 * States: FREE (no intent), OPEN (published, nothing else may start), DONE (the
 * append returned and its exact reference is recorded here).
 *
 * The cell names the reservation's owner as well as its position, because the
 * index alone proves nothing once the journal slot is reused: a later operation
 * would find a cell of the same index and could take the earlier evidence for
 * its own. Owner is the exact triple (epoch, operation, publisher incarnation),
 * so a cell is only ever read by the operation that wrote it.
 *
 * Working order, one reservation:
 *   1. publish(epoch, operation, incarnation, kind, area, cursor) before any
 *      byte changes; the cursor is the append offset read immediately before
 * the append, so the range is exact even if the append never returns;
 *   2. append in that arena;
 *   3. complete(location, identity) with the exact reference it returned.
 * After closing, every partial state is re-read against this order: OPEN with a
 * cursor and no reference means the reservation did not finish, and a cell of
 * another owner is never read at all.
 *
 * A cell is written once per reservation and never reused: every reservation of
 * an admission gets its own cell, indexed by the journal slot and the reference
 * it will become. Reuse is impossible by construction because O06 reserves in
 * several arenas and of several kinds.
 *
 * Each stage's words are immutable once written:
 *   OPEN   keeps the owner, kind, area and the cursor;
 *   DONE   keeps the exact location and identity, with the cursor still
 * readable underneath. A stop therefore leaves the evidence of exactly one
 * stage.
 */
enum l3b_journal_intent_kind {
	L3B_INTENT_NONE = 0,
	L3B_INTENT_APPEND,
	L3B_INTENT_HEAD_PUBLISH,
	L3B_INTENT_REGISTRY_CLAIM,
};

enum l3b_journal_intent_state {
	L3B_INTENT_FREE = 0,
	L3B_INTENT_OPEN = 1,
	L3B_INTENT_DONE = 2,
};

struct l3b_journal_intent_v1 {
	uint64_t epoch;
	uint64_t operation;
	uint64_t publisher_incarnation;
	uint64_t kind;
	uint64_t area;
	uint64_t cursor;
	uint64_t location;
	uint64_t identity;
	uint64_t state;
};

_Static_assert(
	sizeof(struct l3b_journal_intent_v1) == 72, "journal intent size"
);

/* Block-11 capacity. Both counts are required: neither has a default. */
struct l3b_block11_capacity {
	uint64_t mutation_slots;
	uint64_t epoch_recoveries;
};

struct l3b_block11_layout {
	uint64_t total_bytes;
	uint64_t intent_offset;
	uint64_t d1_offset;
	uint64_t d2_offset;
	uint64_t outcome_offset;
	uint64_t recovery_offset;
	/* The operation-manifest array: one fixed cell per journal slot,
	 * addressed by the slot index. It follows the epoch-recovery records,
	 * so the exact total below includes it and l3b_block11_fits still
	 * refuses any slack. */
	uint64_t manifest_offset;
};

/* Checked extent: refuse an unrepresentable offset or total.
 *
 * Block 12 has the same helper and block 11 cannot reuse it without editing an
 * already accepted header, so the six lines are repeated rather than shared. */
static inline bool
l3b_block11_extent(
	uint64_t base, uint64_t count, uint64_t record_bytes, uint64_t *end
) {
	if (record_bytes != 0 && count > (UINT64_MAX - base) / record_bytes) {
		return false;
	}

	*end = base + count * record_bytes;

	return true;
}

/* Compute the exact sealed block-11 layout.
 *
 * This is the only place block 11 is sized. Each array holds one record per
 * operation that can be alive at once, so the mutation slot count bounds D1, D2
 * and the outcome receipts together: a slot is reusable only at closed
 * settlement, and its receipts live until then. The recovery array is bounded
 * by the caller's epoch count and each record carries one entry per settled
 * journal record of its epoch. */
static inline bool
l3b_block11_layout(
	const struct l3b_block11_capacity *capacity,
	struct l3b_block11_layout *layout
) {
	if (capacity == NULL || layout == NULL ||
	    capacity->mutation_slots == 0 || capacity->epoch_recoveries == 0) {
		return false;
	}
	const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
	uint64_t offset = sizeof(struct l3b_role_arena);
	uint64_t intent_end;
	uint64_t d1_end;
	uint64_t d2_end;
	uint64_t outcome_end;
	if (capacity->mutation_slots > UINT64_MAX / L3B_MUTATION_REF_CAPACITY) {
		return false;
	}
	if (!l3b_block11_extent(
		    offset,
		    capacity->mutation_slots * L3B_MUTATION_REF_CAPACITY,
		    sizeof(struct l3b_journal_intent_v1),
		    &intent_end
	    )) {
		return false;
	}
	if (!l3b_block11_extent(
		    intent_end,
		    capacity->mutation_slots,
		    sizeof(struct l3b_d1_receipt_v1),
		    &d1_end
	    )) {
		return false;
	}
	if (!l3b_block11_extent(
		    d1_end,
		    capacity->mutation_slots,
		    sizeof(struct l3b_d2_receipt_v1),
		    &d2_end
	    )) {
		return false;
	}
	if (!l3b_block11_extent(
		    d2_end,
		    capacity->mutation_slots,
		    sizeof(struct l3b_outcome_receipt_v1),
		    &outcome_end
	    )) {
		return false;
	}
	const uint64_t recovery_offset =
		outcome_end % alignment == 0
			? outcome_end
			: (outcome_end + alignment - 1) / alignment * alignment;
	const uint64_t settlement_bytes =
		sizeof(struct l3b_epoch_settlement_v1);
	uint64_t entries_end;
	if (capacity->mutation_slots >
	    (UINT64_MAX - sizeof(struct l3b_epoch_recovery_v1)) /
		    settlement_bytes) {
		return false;
	}
	const uint64_t recovery_record =
		sizeof(struct l3b_epoch_recovery_v1) +
		capacity->mutation_slots * settlement_bytes;
	if (!l3b_block11_extent(
		    recovery_offset,
		    capacity->epoch_recoveries,
		    recovery_record,
		    &entries_end
	    )) {
		return false;
	}

	if (entries_end > UINT32_MAX) {
		return false;
	}
	// The manifest cells are fixed and follow the recovery records: a cell
	// is never appended, so the array size is the slot count times the
	// derived step and the total is exact.
	if (capacity->mutation_slots > UINT64_MAX / L3B_MANIFEST_CELL_BYTES) {
		return false;
	}
	const uint64_t manifest_bytes =
		capacity->mutation_slots * L3B_MANIFEST_CELL_BYTES;
	if (manifest_bytes > UINT32_MAX - entries_end) {
		return false;
	}
	const uint64_t manifest_end = entries_end + manifest_bytes;

	layout->intent_offset = offset;
	layout->d1_offset = intent_end;
	layout->d2_offset = d1_end;
	layout->outcome_offset = d2_end;
	layout->recovery_offset = recovery_offset;
	layout->manifest_offset = entries_end;
	layout->total_bytes = manifest_end;

	return true;
}

/* Report whether a provisioned extent holds the computed layout exactly.
 *
 * A larger extent is refused as well: block 11 has no array that could be
 * appended behind the recovery record, so trailing room means the profile and
 * the layout disagree.
 *
 * The extent must also fit the carrier, because the role arena stores `bytes`
 * as `uint32_t` (l3b_arena.h) and l3b_role_arena_init assigns it without an
 * upper bound; a larger extent would be truncated there rather than refused
 * here. This check is separate from the uint64 overflow arithmetic in
 * l3b_block11_layout. */
static inline bool
l3b_block11_fits(
	const struct l3b_block11_layout *layout, uint64_t extent_bytes
) {
	return layout != NULL && layout->total_bytes != 0 &&
	       extent_bytes <= UINT32_MAX &&
	       layout->total_bytes == extent_bytes;
}

/* Resolve one receipt of a provisioned extent.
 *
 * The caller passes the extent base and the computed layout, so an offset is
 * never derived twice and a receipt can only be addressed inside the array that
 * owns it. */
static inline struct l3b_d1_receipt_v1 *
l3b_block11_d1(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t slots
) {
	if (base == NULL || layout == NULL || index >= slots) {
		return NULL;
	}

	return (struct l3b_d1_receipt_v1
			*)(base + layout->d1_offset +
			   index * sizeof(struct l3b_d1_receipt_v1));
}

static inline struct l3b_d2_receipt_v1 *
l3b_block11_d2(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t slots
) {
	if (base == NULL || layout == NULL || index >= slots) {
		return NULL;
	}

	return (struct l3b_d2_receipt_v1
			*)(base + layout->d2_offset +
			   index * sizeof(struct l3b_d2_receipt_v1));
}

/* Resolve the operation-manifest cell of one journal slot.
 *
 * The array is addressed by the slot index, like the intent cells: a caller
 * never derives the address from a payload length, and a cell cannot be reached
 * by an offset that happens to fall inside the block. */
static inline struct l3b_arena_record *
l3b_block11_manifest(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	uint64_t slot,
	uint64_t slots
) {
	if (base == NULL || layout == NULL || slot >= slots) {
		return NULL;
	}

	return (struct l3b_arena_record *)(base + layout->manifest_offset +
					   slot * L3B_MANIFEST_CELL_BYTES);
}

static inline struct l3b_outcome_receipt_v1 *
l3b_block11_outcome(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t slots
) {
	if (base == NULL || layout == NULL || index >= slots) {
		return NULL;
	}

	return (struct l3b_outcome_receipt_v1
			*)(base + layout->outcome_offset +
			   index * sizeof(struct l3b_outcome_receipt_v1));
}

/* Resolve the intent cell of one reservation.
 *
 * A cell is addressed by the journal slot and by the index of the reference the
 * reservation will become, so no two reservations of one admission ever share a
 * cell. Both indices are bounded, so an offset is never derived outside the
 * intent array. */
static inline struct l3b_journal_intent_v1 *
l3b_block11_intent(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	uint64_t slot,
	uint64_t reference,
	uint64_t slots
) {
	if (base == NULL || layout == NULL || slot >= slots ||
	    reference >= L3B_MUTATION_REF_CAPACITY) {
		return NULL;
	}
	const uint64_t index = slot * L3B_MUTATION_REF_CAPACITY + reference;

	return (struct l3b_journal_intent_v1
			*)(base + layout->intent_offset +
			   index * sizeof(struct l3b_journal_intent_v1));
}

/* Resolve one epoch-recovery record of a provisioned extent.
 *
 * Recovery records are fixed slots: each reserves the prefix plus one
 * settlement row per journal slot of the closed epoch, so the record size
 * follows from the same slot count the layout was computed with. The record's
 * own `entries` says how many of those rows it actually holds. */
static inline struct l3b_epoch_recovery_v1 *
l3b_block11_recovery(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t recoveries,
	uint64_t slots
) {
	if (base == NULL || layout == NULL || index >= recoveries ||
	    slots == 0) {
		return NULL;
	}
	const uint64_t record_bytes =
		sizeof(struct l3b_epoch_recovery_v1) +
		slots * sizeof(struct l3b_epoch_settlement_v1);

	return (struct l3b_epoch_recovery_v1 *)(base + layout->recovery_offset +
						index * record_bytes);
}

/* Publish an intent before the operation changes anything.
 *
 * The kind, the area and the cursor are stored first, then the state word with
 * release ordering: a reader that sees OPEN already sees the words it names,
 * and a reader that sees FREE never acts on a half-written cell. A cell is
 * published exactly once, so an interrupted reservation can never be mistaken
 * for a later one. */
static inline bool
l3b_intent_publish(
	struct l3b_journal_intent_v1 *intent,
	uint64_t epoch,
	uint64_t operation,
	uint64_t publisher_incarnation,
	uint64_t kind,
	uint64_t area,
	uint64_t cursor
) {
	if (intent == NULL || cursor == 0 || epoch == 0 || operation == 0 ||
	    publisher_incarnation == 0 || kind == L3B_INTENT_NONE ||
	    kind > L3B_INTENT_REGISTRY_CLAIM ||
	    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
		    L3B_INTENT_FREE) {
		return false;
	}
	intent->epoch = epoch;
	intent->operation = operation;
	intent->publisher_incarnation = publisher_incarnation;
	intent->kind = kind;
	intent->area = area;
	intent->cursor = cursor;
	intent->location = 0;
	intent->identity = 0;
	__atomic_store_n(&intent->state, L3B_INTENT_OPEN, __ATOMIC_RELEASE);

	return true;
}

/* Complete an intent after the append returned.
 *
 * The reference is stored in its own words and the cursor is left untouched, so
 * a stop between the stores still shows the stage that was reached: an OPEN
 * cell always names the exact range it started, and only a DONE cell carries a
 * reference. Nothing is overwritten, so no state and data can come from
 * different stages. */
static inline bool
l3b_intent_complete(
	struct l3b_journal_intent_v1 *intent,
	uint64_t location,
	uint64_t identity
) {
	if (intent == NULL || location == 0 || identity == 0 ||
	    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
		    L3B_INTENT_OPEN) {
		return false;
	}
	intent->location = location;
	intent->identity = identity;
	__atomic_store_n(&intent->state, L3B_INTENT_DONE, __ATOMIC_RELEASE);

	return true;
}

/* Report whether a cell holds an open intent of this owner, and return its
 * exact range. A cell of another owner is refused here, so a read cannot take
 * an earlier reservation for its own. */
/* Report whether this operation owns the cell, whatever its state.
 *
 * Recovery reads a cell only after this answers yes. A cell left behind by an
 * earlier occupant of the same journal slot fails here, so a reused index can
 * never be mistaken for a link to the previous owner. */
static inline bool
l3b_intent_owned_by(
	const struct l3b_journal_intent_v1 *intent,
	uint64_t epoch,
	uint64_t operation,
	uint64_t publisher_incarnation
) {
	return intent != NULL && epoch != 0 && operation != 0 &&
	       publisher_incarnation != 0 &&
	       __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
		       L3B_INTENT_FREE &&
	       intent->epoch == epoch && intent->operation == operation &&
	       intent->publisher_incarnation == publisher_incarnation;
}

static inline bool
l3b_intent_open(
	const struct l3b_journal_intent_v1 *intent,
	uint64_t epoch,
	uint64_t operation,
	uint64_t publisher_incarnation,
	uint64_t *kind,
	uint64_t *area,
	uint64_t *cursor
) {
	if (!l3b_intent_owned_by(
		    intent, epoch, operation, publisher_incarnation
	    ) ||
	    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
		    L3B_INTENT_OPEN) {
		return false;
	}
	if (kind != NULL) {
		*kind = intent->kind;
	}
	if (area != NULL) {
		*area = intent->area;
	}
	if (cursor != NULL) {
		*cursor = intent->cursor;
	}

	return true;
}

/* Report the exact reference a DONE cell recorded, with the range it started.
 */
static inline bool
l3b_intent_done(
	const struct l3b_journal_intent_v1 *intent,
	uint64_t epoch,
	uint64_t operation,
	uint64_t publisher_incarnation,
	uint64_t *kind,
	uint64_t *area,
	uint64_t *cursor,
	uint64_t *location,
	uint64_t *identity
) {
	if (!l3b_intent_owned_by(
		    intent, epoch, operation, publisher_incarnation
	    ) ||
	    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
		    L3B_INTENT_DONE) {
		return false;
	}
	if (kind != NULL) {
		*kind = intent->kind;
	}
	if (area != NULL) {
		*area = intent->area;
	}
	if (cursor != NULL) {
		*cursor = intent->cursor;
	}
	if (location != NULL) {
		*location = intent->location;
	}
	if (identity != NULL) {
		*identity = intent->identity;
	}

	return true;
}
/* The four stages a cell can be found in, plus the refusal of anything else.
 *
 * A stop can only leave one of these, and they are disjoint by looking at the
 * state word together with both reference words:
 *
 *   FREE     the cell was never published;
 *   OPEN     published, both reference words still zero: the reservation began
 *            and no result was recorded;
 *   PARTIAL  published and one reference word written: the completion was
 *            interrupted between its two stores. It is neither a finished
 *            reservation nor the tail of a started one;
 *   DONE     published and both reference words written: the exact result.
 *
 * Nothing collapses two of them: a partial reference is never read as a
 * completion, and it is never read as a clean open range either. */
enum l3b_intent_stage {
	L3B_INTENT_STAGE_INVALID = 0,
	L3B_INTENT_STAGE_FREE,
	L3B_INTENT_STAGE_OPEN,
	L3B_INTENT_STAGE_PARTIAL,
	L3B_INTENT_STAGE_DONE,
};

static inline enum l3b_intent_stage
l3b_intent_stage(const struct l3b_journal_intent_v1 *intent) {
	if (intent == NULL) {
		return L3B_INTENT_STAGE_INVALID;
	}
	const uint64_t state =
		__atomic_load_n(&intent->state, __ATOMIC_SEQ_CST);
	if (state == L3B_INTENT_FREE) {
		return L3B_INTENT_STAGE_FREE;
	}
	if (state == L3B_INTENT_DONE) {
		return L3B_INTENT_STAGE_DONE;
	}
	if (state != L3B_INTENT_OPEN) {
		return L3B_INTENT_STAGE_INVALID;
	}

	return intent->location == 0 && intent->identity == 0
		       ? L3B_INTENT_STAGE_OPEN
		       : L3B_INTENT_STAGE_PARTIAL;
}

/* Declared here because recovery asks these before the sealing helpers appear
 * below; the definitions are the same functions. */
static inline bool
l3b_outcome_receipt_valid(const struct l3b_outcome_receipt_v1 *receipt);

static inline bool
l3b_outcome_class_valid(uint64_t class);

/* Whether a closed epoch's journal still holds work in flight.
 *
 * These checks answer at different moments and are deliberately separate. CP
 * drop and drain come BEFORE a slot is retired (§3.5, §4.1), so demanding
 * RETIRED to start settlement would be a circle.
 *
 * The pre-drop question has no state threshold at all: IN FLIGHT means a
 * reservation never finished, that is a cell left OPEN or PARTIAL. A threshold
 * would block the branch §3.5:253 and §4.1:305 allow, where a slot goes from
 * RESERVED, SEALED or D1_ADOPTED straight to a takeover CP drop because the
 * current root equalled the operation's exact predecessor.
 *
 * IN FLIGHT is a statement that closed recovery has work to resolve, not a ban
 * on starting that resolution: the answer names the cells that must be parsed,
 * and parsing them is exactly what recovery does next. Symmetrically, the
 * verdict this family calls SETTLED only says the cells of that question are in
 * the asked phase; it never says an operation or an epoch finished.
 *
 * DROPPED reports the phase after the drop: every slot the epoch used is at
 * least CP_DROPPED. It is a phase, not a receipt, not a drain and not a
 * takeover proof. SETTLED is the final check, asked only after the drop and the
 * drain: every slot the epoch used is RETIRED.
 *
 * All of them answer UNDECIDED or UNREADABLE when the state cannot be judged.
 */
enum l3b_epoch_journal_verdict {
	L3B_EPOCH_JOURNAL_UNDECIDED = 0,
	L3B_EPOCH_JOURNAL_SETTLED,
	L3B_EPOCH_JOURNAL_OPEN_WORK,
	L3B_EPOCH_JOURNAL_UNREADABLE,
};

/* Judge the epoch against a minimum slot state.
 *
 * `minimum` is the least state a used slot may be in for this moment; a slot
 * below it is work in flight, and a slot above it is fine. */
static inline enum l3b_epoch_journal_verdict
l3b_epoch_journal_at_least(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	const struct l3b_mutation_v1 *slots,
	uint64_t slot_count,
	uint64_t epoch,
	uint64_t minimum
) {
	if (base == NULL || layout == NULL || slots == NULL ||
	    slot_count == 0 || epoch == 0 || minimum == 0) {
		return L3B_EPOCH_JOURNAL_UNREADABLE;
	}
	for (uint64_t slot = 0; slot < slot_count; ++slot) {
		bool reserved = false;
		for (uint64_t reference = 0;
		     reference < L3B_MUTATION_REF_CAPACITY;
		     ++reference) {
			switch (l3b_intent_stage(l3b_block11_intent(
				base, layout, slot, reference, slot_count
			))) {
			case L3B_INTENT_STAGE_OPEN:
			case L3B_INTENT_STAGE_PARTIAL:
				return L3B_EPOCH_JOURNAL_OPEN_WORK;
			case L3B_INTENT_STAGE_INVALID:
				return L3B_EPOCH_JOURNAL_UNREADABLE;
			case L3B_INTENT_STAGE_FREE:
				break;
			case L3B_INTENT_STAGE_DONE:
				reserved = true;
				break;
			}
		}
		const uint64_t state = slots[slot].record.state;
		const uint64_t slot_epoch = slots[slot].epoch;
		// A state outside the journal's own enum is not a phase this
		// code can order, so it is unreadable rather than "at least the
		// minimum".
		if (state > L3B_MUTATION_RETIRED) {
			return L3B_EPOCH_JOURNAL_UNREADABLE;
		}
		if (state == L3B_MUTATION_UNUSED && !reserved) {
			continue;
		}
		if (slot_epoch == 0 || slot_epoch > epoch) {
			return L3B_EPOCH_JOURNAL_UNREADABLE;
		}
		if (slot_epoch < epoch) {
			if (state != L3B_MUTATION_RETIRED) {
				return L3B_EPOCH_JOURNAL_UNREADABLE;
			}
			continue;
		}
		if (state < minimum) {
			return L3B_EPOCH_JOURNAL_OPEN_WORK;
		}
	}

	return L3B_EPOCH_JOURNAL_SETTLED;
}

/* Whether any reservation of the epoch is still in flight.
 *
 * This is the only pre-drop journal question, and it carries no state
 * threshold. A threshold would be wrong here: Design §3.5:253 and §4.1:305
 * allow a slot to go from RESERVED, SEALED or D1_ADOPTED straight to a takeover
 * CP drop when the current root equalled the operation's exact predecessor, so
 * requiring ACCEPTED (or anything else) before the drop would block exactly
 * that branch.
 *
 * What decides the pre-drop state is not this function: the exit proof and the
 * per-slot classification against the actual CAS root come first, and the
 * matching CP drop follows. All this answers is whether a reservation was left
 * unfinished, which no drop may paper over. */
static inline enum l3b_epoch_journal_verdict
l3b_epoch_no_reservation_in_flight(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	const struct l3b_mutation_v1 *slots,
	uint64_t slot_count,
	uint64_t epoch
) {
	if (base == NULL || layout == NULL || slots == NULL ||
	    slot_count == 0 || epoch == 0) {
		return L3B_EPOCH_JOURNAL_UNREADABLE;
	}
	for (uint64_t slot = 0; slot < slot_count; ++slot) {
		for (uint64_t reference = 0;
		     reference < L3B_MUTATION_REF_CAPACITY;
		     ++reference) {
			switch (l3b_intent_stage(l3b_block11_intent(
				base, layout, slot, reference, slot_count
			))) {
			case L3B_INTENT_STAGE_OPEN:
			case L3B_INTENT_STAGE_PARTIAL:
				return L3B_EPOCH_JOURNAL_OPEN_WORK;
			case L3B_INTENT_STAGE_INVALID:
				return L3B_EPOCH_JOURNAL_UNREADABLE;
			case L3B_INTENT_STAGE_FREE:
			case L3B_INTENT_STAGE_DONE:
				break;
			}
		}
		if (slots[slot].epoch > epoch) {
			return L3B_EPOCH_JOURNAL_UNREADABLE;
		}
	}

	return L3B_EPOCH_JOURNAL_SETTLED;
}

/* The phase after the drop: every slot the epoch used has been dropped.
 *
 * A phase is not a receipt: this does not prove the drop was the right one,
 * that the dataplane released the preparation pointers, or that a takeover was
 * proved. It only orders the moment. */
static inline enum l3b_epoch_journal_verdict
l3b_epoch_journal_dropped(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	const struct l3b_mutation_v1 *slots,
	uint64_t slot_count,
	uint64_t epoch
) {
	return l3b_epoch_journal_at_least(
		base, layout, slots, slot_count, epoch, L3B_MUTATION_CP_DROPPED
	);
}

/* The final check, after the drop and the drain: every slot is retired. */
static inline enum l3b_epoch_journal_verdict
l3b_epoch_journal_settled(
	uint8_t *base,
	const struct l3b_block11_layout *layout,
	const struct l3b_mutation_v1 *slots,
	uint64_t slot_count,
	uint64_t epoch
) {
	return l3b_epoch_journal_at_least(
		base, layout, slots, slot_count, epoch, L3B_MUTATION_RETIRED
	);
}

/* Whether a reference carries both words or neither.
 *
 * An allocation reference is written as a pair. One word present and the other
 * zero is a store that did not finish: it proves neither a reference nor its
 * absence, so every reader here treats it as unfinished work to resolve. */
static inline bool
l3b_epoch_ref_complete(struct l3b_allocation_ref ref) {
	return (ref.location == 0) == (ref.identity == 0);
}

/* What the single CAS proved about one operation, bound to that operation.
 *
 * Everything is read from the one carrier the CAS publishes into -
 * view->authority->catalogue - and from the slot itself; no second root and no
 * caller-supplied identity is involved.
 *
 * MATCHED means the catalogue holds this slot's candidate, that location
 * resolves as a sealed snapshot of the right format and identity for this
 * operation, and it records exactly the predecessor the slot replaced.
 *
 * MATCHED also covers an earlier accepted operation of the same closed epoch
 * whose candidate a later publication replaced: the sealed predecessor chain
 * from the current root proves that candidate became current at its own CAS.
 * That walk is bounded by the epoch's journal slots, because classification
 * runs before the next epoch can publish.
 *
 * MISMATCH means the catalogue still holds that predecessor and the live record
 * there resolves as a sealed snapshot with the exact identity, so the candidate
 * did not become current. The journal slot names the predecessor by reference
 * but not by the operation that created it, so that operation is read from the
 * record's own header before the exact resolution re-proves identity, format
 * and length at that location. The binding to the slot is by reference and
 * epoch, not by an operation word the slot does not carry.
 *
 * A zero operation in that header is not a broken record: the bootstrap
 * snapshot is published with operation zero, so the first operation after
 * bootstrap proves non-acceptance against it. The shape of that record is not
 * judged from the header read here; it is left to the same exact resolver that
 * publishes and validates the snapshot.
 *
 * UNFINISHED means either the slot never named a candidate - both words zero -
 * and the catalogue agrees, standing on the slot's predecessor or on both zeros
 * for a first publish, or a reference is only half written. A half-written pair
 * proves neither a reference nor its absence, so it is unfinished work to
 * resolve and never permission to drop.
 *
 * UNVAILABLE is everything else: another location, an unsealed or unlinked
 * record, an unreadable predecessor header, or an epoch that is not the slot's
 * own. */
enum l3b_epoch_root_verdict {
	L3B_EPOCH_ROOT_UNVAILABLE = 0,
	L3B_EPOCH_ROOT_UNFINISHED,
	L3B_EPOCH_ROOT_MATCHED,
	L3B_EPOCH_ROOT_MISMATCH,
};

/* Follow the accepted predecessor chain from the current root.
 *
 * The epoch's later accepted operations move the catalogue root past an earlier
 * slot's candidate, so the direct compare below only recognises the last one.
 * A sealed snapshot that this slot produced is still an ancestor of the current
 * root, and that ancestry is the same proof that it became current at its CAS.
 * The walk is bounded by the closed epoch's journal slots: classification runs
 * before the next epoch can publish, so an accepted snapshot of this epoch is
 * at most that many steps behind the current root. Running out of steps, a
 * broken link or a cycle is uncertainty, never a mismatch. */
static inline enum l3b_epoch_root_verdict
l3b_epoch_root_ancestor(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t current_location,
	struct l3b_allocation_ref candidate,
	uint64_t operation,
	uint64_t limit
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    current_location == 0 || candidate.location == 0 ||
	    candidate.identity == 0 || operation == 0 || limit == 0) {
		return L3B_EPOCH_ROOT_UNVAILABLE;
	}
	uint64_t location = current_location;
	for (uint64_t step = 0; step < limit; ++step) {
		const struct l3b_arena_record *prefix = l3b_layout_resolve(
			view->layout,
			L3B_LAYOUT_POOLS,
			location,
			sizeof(*prefix),
			_Alignof(struct l3b_accepted_snapshot_v1)
		);
		if (prefix == NULL) {
			return L3B_EPOCH_ROOT_UNVAILABLE;
		}
		const struct l3b_allocation_ref ref = {
			location, prefix->allocation.identity
		};
		const struct l3b_accepted_snapshot_v1 *snapshot =
			l3b_accepted_snapshot_resolve_exact(
				view, profile, blocks, ref, prefix->operation
			);
		if (snapshot == NULL) {
			return L3B_EPOCH_ROOT_UNVAILABLE;
		}
		if (location == candidate.location &&
		    prefix->allocation.identity == candidate.identity &&
		    prefix->operation == operation) {
			return L3B_EPOCH_ROOT_MATCHED;
		}
		if (snapshot->predecessor.location == 0 ||
		    snapshot->predecessor.identity == 0 ||
		    snapshot->predecessor.location == location) {
			return L3B_EPOCH_ROOT_UNVAILABLE;
		}
		location = snapshot->predecessor.location;
	}

	return L3B_EPOCH_ROOT_UNVAILABLE;
}

static inline enum l3b_epoch_root_verdict
l3b_epoch_root_classify(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t closed_epoch,
	const struct l3b_mutation_v1 *slot,
	uint64_t root_history_limit
) {
	if (view == NULL || view->layout == NULL || view->authority == NULL ||
	    profile == NULL || blocks == NULL || slot == NULL ||
	    closed_epoch == 0 || slot->epoch != closed_epoch) {
		return L3B_EPOCH_ROOT_UNVAILABLE;
	}
	if (!l3b_epoch_ref_complete(slot->candidate) ||
	    !l3b_epoch_ref_complete(slot->predecessor)) {
		return L3B_EPOCH_ROOT_UNFINISHED;
	}
	const uint64_t current = __atomic_load_n(
		&view->authority->catalogue.location, __ATOMIC_SEQ_CST
	);
	const struct l3b_allocation_ref predecessor = slot->predecessor;
	const struct l3b_allocation_ref candidate = slot->candidate;

	if (candidate.location == 0) {
		if (predecessor.location == 0) {
			return current == 0 ? L3B_EPOCH_ROOT_UNFINISHED
					    : L3B_EPOCH_ROOT_UNVAILABLE;
		}

		return current == predecessor.location
			       ? L3B_EPOCH_ROOT_UNFINISHED
			       : L3B_EPOCH_ROOT_UNVAILABLE;
	}
	if (current == candidate.location) {
		const struct l3b_accepted_snapshot_v1 *resolved =
			l3b_accepted_snapshot_resolve_exact(
				view,
				profile,
				blocks,
				candidate,
				slot->record.operation
			);
		if (resolved == NULL ||
		    resolved->predecessor.location != predecessor.location ||
		    resolved->predecessor.identity != predecessor.identity) {
			return L3B_EPOCH_ROOT_UNVAILABLE;
		}

		return L3B_EPOCH_ROOT_MATCHED;
	}
	if (predecessor.location != 0 && current == predecessor.location) {
		const struct l3b_arena_record *prefix = l3b_layout_resolve(
			view->layout,
			L3B_LAYOUT_POOLS,
			predecessor.location,
			sizeof(*prefix),
			_Alignof(struct l3b_accepted_snapshot_v1)
		);
		// A zero operation is the bootstrap snapshot, published as such
		// by the CAS; the shape of the record is the exact resolver's
		// call.
		if (prefix == NULL) {
			return L3B_EPOCH_ROOT_UNVAILABLE;
		}
		const struct l3b_accepted_snapshot_v1 *resolved =
			l3b_accepted_snapshot_resolve_exact(
				view,
				profile,
				blocks,
				predecessor,
				prefix->operation
			);
		if (resolved == NULL) {
			return L3B_EPOCH_ROOT_UNVAILABLE;
		}

		return L3B_EPOCH_ROOT_MISMATCH;
	}

	return l3b_epoch_root_ancestor(
		view,
		profile,
		blocks,
		current,
		candidate,
		slot->record.operation,
		root_history_limit
	);
}

/* The closed epoch being classified, without any per-slot identity. */
struct l3b_epoch_classification_input {
	const struct l3b_instance_view *view;
	const struct l3b_instance_profile *profile;
	const struct l3b_layout_extent *blocks;
	uint8_t *block11;
	// Absolute arena offset and length of the block-11 extent: the accepted
	// offset system a stored receipt reference is judged against, and the
	// bound the whole record has to fit in.
	uint64_t block11_location;
	uint64_t block11_bytes;
	const struct l3b_block11_layout *block11_layout;
	const struct l3b_mutation_v1 *slots;
	uint64_t slot_count;
	uint64_t epoch;
	uint64_t domain_epoch;
};

/* Whether the early reservation cells of the epoch are all settled.
 *
 * The cells are the only record of a reservation that stopped before it reached
 * a journal header, so both walks ask them instead of trusting the slots alone.
 * A cell that is open or partial is unfinished work whatever epoch wrote it; a
 * completed cell whose slot is unused has no record to check, so it is work to
 * parse rather than proof of an empty journal. */
enum l3b_epoch_intent_verdict {
	L3B_EPOCH_INTENT_SETTLED = 0,
	L3B_EPOCH_INTENT_UNRESOLVED,
	L3B_EPOCH_INTENT_UNREADABLE,
};

static inline enum l3b_epoch_intent_verdict
l3b_epoch_intent_check(const struct l3b_epoch_classification_input *input) {
	if (input == NULL || input->block11 == NULL ||
	    input->block11_layout == NULL || input->slots == NULL ||
	    input->slot_count == 0) {
		return L3B_EPOCH_INTENT_UNREADABLE;
	}
	for (uint64_t slot = 0; slot < input->slot_count; ++slot) {
		for (uint64_t reference = 0;
		     reference < L3B_MUTATION_REF_CAPACITY;
		     ++reference) {
			const struct l3b_journal_intent_v1 *cell =
				l3b_block11_intent(
					input->block11,
					input->block11_layout,
					slot,
					reference,
					input->slot_count
				);
			switch (l3b_intent_stage(cell)) {
			case L3B_INTENT_STAGE_INVALID:
				return L3B_EPOCH_INTENT_UNREADABLE;
			case L3B_INTENT_STAGE_OPEN:
			case L3B_INTENT_STAGE_PARTIAL:
				return L3B_EPOCH_INTENT_UNRESOLVED;
			case L3B_INTENT_STAGE_FREE:
				break;
			case L3B_INTENT_STAGE_DONE:
				if (input->slots[slot].record.state ==
				    L3B_MUTATION_UNUSED) {
					return L3B_EPOCH_INTENT_UNRESOLVED;
				}
				break;
			}
		}
	}

	return L3B_EPOCH_INTENT_SETTLED;
}

/* Resolve the outcome record at one slot index without judging its contents.
 *
 * Only the range is proved here, so a caller can inspect a record the slot does
 * not name yet - for example to tell an untouched record from a write that
 * started and stopped. NULL means the index has no provable position at all. */
static inline const struct l3b_outcome_receipt_v1 *
l3b_epoch_receipt_at(
	const struct l3b_epoch_classification_input *input, uint64_t slot_index
) {
	if (input == NULL || input->block11 == NULL ||
	    input->block11_layout == NULL || input->block11_location == 0 ||
	    input->block11_bytes == 0 || slot_index >= input->slot_count) {
		return NULL;
	}
	uint64_t array_start, block_end, expected_location, receipt_end;
	if (!l3b_block11_extent(
		    input->block11_location, 1, input->block11_bytes, &block_end
	    ) ||
	    !l3b_block11_extent(
		    input->block11_location,
		    1,
		    input->block11_layout->outcome_offset,
		    &array_start
	    ) ||
	    !l3b_block11_extent(
		    array_start,
		    slot_index,
		    (uint64_t)sizeof(struct l3b_outcome_receipt_v1),
		    &expected_location
	    ) ||
	    !l3b_block11_extent(
		    expected_location,
		    1,
		    (uint64_t)sizeof(struct l3b_outcome_receipt_v1),
		    &receipt_end
	    ) ||
	    receipt_end > block_end) {
		return NULL;
	}

	return l3b_block11_outcome(
		input->block11,
		input->block11_layout,
		slot_index,
		input->slot_count
	);
}

/* Resolve the outcome receipt of one slot with its full range proved first.
 *
 * Every step goes through l3b_block11_extent, so no intermediate sum is left
 * unguarded, and the record is not read until its whole range is inside the
 * block-11 extent and the stored reference names exactly that position. NULL
 * means the receipt cannot be used as evidence at all. */
static inline const struct l3b_outcome_receipt_v1 *
l3b_epoch_slot_receipt(
	const struct l3b_epoch_classification_input *input, uint64_t slot_index
) {
	if (input == NULL || input->block11 == NULL ||
	    input->block11_layout == NULL || input->block11_location == 0 ||
	    input->block11_bytes == 0 || input->slots == NULL ||
	    slot_index >= input->slot_count) {
		return NULL;
	}
	uint64_t array_start, block_end, expected_location, receipt_end;
	if (!l3b_block11_extent(
		    input->block11_location, 1, input->block11_bytes, &block_end
	    ) ||
	    !l3b_block11_extent(
		    input->block11_location,
		    1,
		    input->block11_layout->outcome_offset,
		    &array_start
	    ) ||
	    !l3b_block11_extent(
		    array_start,
		    slot_index,
		    (uint64_t)sizeof(struct l3b_outcome_receipt_v1),
		    &expected_location
	    ) ||
	    !l3b_block11_extent(
		    expected_location,
		    1,
		    (uint64_t)sizeof(struct l3b_outcome_receipt_v1),
		    &receipt_end
	    ) ||
	    receipt_end > block_end ||
	    input->slots[slot_index].outcome_receipt.location !=
		    expected_location) {
		return NULL;
	}
	// The range and the stored position are proved here; whether the record
	// is sealed and belongs to the slot is the caller's check, because an
	// unsealed record means the drop has not happened yet rather than that
	// it is wrong.
	return l3b_block11_outcome(
		input->block11,
		input->block11_layout,
		slot_index,
		input->slot_count
	);
}

/* Whether a slot of an earlier epoch carries its OWN sealed outcome.
 *
 * The state word alone is not evidence: it says what the journal believes, not
 * what the operation left behind. The earlier slot has its own evidence only
 * when its sealed outcome receipt exists, names that operation and reference,
 * and carries a recognised class. The current root cannot be used here - it has
 * moved on, and a later root proves nothing about an earlier record.
 *
 * This is not a terminal drain proof: the receipt records the drop's
 * classification, not that the dataplane released its preparation pointers or
 * that the workers drained. Those remain separate proofs with no carrier in
 * this slice.
 */
static inline bool
l3b_epoch_slot_outcome_sealed(
	const struct l3b_epoch_classification_input *input, uint64_t slot_index
) {
	if (input == NULL || slot_index >= input->slot_count) {
		return false;
	}
	const struct l3b_mutation_v1 *entry = &input->slots[slot_index];
	if (entry->record.state != L3B_MUTATION_RETIRED ||
	    !l3b_epoch_ref_complete(entry->outcome_receipt) ||
	    entry->outcome_receipt.location == 0) {
		return false;
	}
	const struct l3b_outcome_receipt_v1 *receipt =
		l3b_epoch_slot_receipt(input, slot_index);
	if (receipt == NULL || !l3b_outcome_receipt_valid(receipt) ||
	    receipt->operation != entry->record.operation ||
	    receipt->record.allocation.identity !=
		    entry->outcome_receipt.identity) {
		return false;
	}

	return l3b_outcome_class_valid(receipt->class);
}

/* How one journal slot of a closed epoch classifies, root and receipt together.
 *
 * The root verdict and the outcome receipt are read from the same slot: the
 * operation identity, the epoch and the receipt reference all come out of
 * `slot`, and the receipt itself is resolved by the slot's own index. The
 * stored reference is then compared with the position that index has in the
 * accepted offset system - block11_location plus the layout's outcome offset,
 * stepped by record size - together with the identity and the operation, so a
 * reference to some other non-zero place is refused rather than accepted for
 * being non-zero. Nothing is re-entered by the caller, so a verdict computed
 * for one slot cannot be applied to another.
 *
 * NORMAL means a normal CP drop whose root proves the candidate became current.
 * TAKEOVER_ACCEPTED is an accepted takeover with the same root requirement.
 * TAKEOVER_UNACCEPTED is an unaccepted takeover whose root proves the sealed
 * predecessor is still live. UNFINISHED means the slot left a reference
 * half-written or never built a candidate while the root agrees: unfinished
 * work to resolve, never permission to drop. PENDING means the root is proved
 * and the slot names no outcome yet, which is the state before the CP drop is
 * written; it is not a classification and not permission to skip the drop.
 * UNVAILABLE means the receipt or the root cannot be proved for this slot.
 *
 * Classification is not the drop: it says what the sealed evidence shows, not
 * that the dataplane released its pointers or that a takeover was proved
 * against the whole old composition. */
enum l3b_epoch_slot_verdict {
	L3B_EPOCH_SLOT_UNVAILABLE = 0,
	L3B_EPOCH_SLOT_UNFINISHED,
	// Root proved, the receipt record still blank and the slot names no
	// outcome: the drop has not been written. Not a classification, and the
	// root side of it stays undecided between MATCHED and MISMATCH.
	L3B_EPOCH_SLOT_PENDING,
	L3B_EPOCH_SLOT_NORMAL,
	L3B_EPOCH_SLOT_TAKEOVER_ACCEPTED,
	L3B_EPOCH_SLOT_TAKEOVER_UNACCEPTED,
};

static inline enum l3b_epoch_slot_verdict
l3b_epoch_slot_classify(
	const struct l3b_epoch_classification_input *input, uint64_t slot_index
) {
	if (input == NULL || input->slots == NULL || input->block11 == NULL ||
	    input->block11_layout == NULL || input->block11_location == 0 ||
	    input->block11_bytes == 0 || input->slot_count == 0 ||
	    input->epoch == 0 || input->domain_epoch != input->epoch ||
	    slot_index >= input->slot_count) {
		return L3B_EPOCH_SLOT_UNVAILABLE;
	}
	const struct l3b_mutation_v1 *slot = &input->slots[slot_index];
	if (slot->epoch != input->epoch) {
		return L3B_EPOCH_SLOT_UNVAILABLE;
	}
	if (!l3b_epoch_ref_complete(slot->candidate) ||
	    !l3b_epoch_ref_complete(slot->predecessor)) {
		return L3B_EPOCH_SLOT_UNFINISHED;
	}
	const enum l3b_epoch_root_verdict root = l3b_epoch_root_classify(
		input->view,
		input->profile,
		input->blocks,
		input->epoch,
		slot,
		input->slot_count
	);
	if (root == L3B_EPOCH_ROOT_UNFINISHED) {
		return L3B_EPOCH_SLOT_UNFINISHED;
	}
	if (root != L3B_EPOCH_ROOT_MATCHED && root != L3B_EPOCH_ROOT_MISMATCH) {
		return L3B_EPOCH_SLOT_UNVAILABLE;
	}
	// The slot names no outcome. That alone does not prove the receipt
	// write never started, so the record at this index is inspected: a
	// fully blank record is pending, while any written word is a started
	// write that has to be resolved rather than skipped. PENDING leaves the
	// root verdict undecided between MATCHED and MISMATCH on purpose; a
	// writer of the drop re-derives it from the CAS.
	if (slot->outcome_receipt.location == 0 &&
	    slot->outcome_receipt.identity == 0) {
		const struct l3b_outcome_receipt_v1 *blank =
			l3b_epoch_receipt_at(input, slot_index);
		if (blank == NULL) {
			return L3B_EPOCH_SLOT_UNVAILABLE;
		}
		if (blank->record.state != 0 || blank->record.format != 0 ||
		    blank->record.bytes != 0 || blank->operation != 0 ||
		    blank->record.allocation.identity != 0) {
			return L3B_EPOCH_SLOT_UNVAILABLE;
		}

		return L3B_EPOCH_SLOT_PENDING;
	}
	if (!l3b_epoch_ref_complete(slot->outcome_receipt) ||
	    slot->outcome_receipt.location == 0) {
		return L3B_EPOCH_SLOT_UNVAILABLE;
	}
	const struct l3b_outcome_receipt_v1 *receipt =
		l3b_epoch_slot_receipt(input, slot_index);
	if (receipt == NULL || !l3b_outcome_receipt_valid(receipt) ||
	    receipt->operation != slot->record.operation ||
	    receipt->record.allocation.identity !=
		    slot->outcome_receipt.identity) {
		return L3B_EPOCH_SLOT_UNVAILABLE;
	}
	switch (receipt->class) {
	case L3B_OUTCOME_NORMAL_DROP:
		return root == L3B_EPOCH_ROOT_MATCHED
			       ? L3B_EPOCH_SLOT_NORMAL
			       : L3B_EPOCH_SLOT_UNVAILABLE;
	case L3B_OUTCOME_ACCEPTED_TAKEOVER:
		return root == L3B_EPOCH_ROOT_MATCHED
			       ? L3B_EPOCH_SLOT_TAKEOVER_ACCEPTED
			       : L3B_EPOCH_SLOT_UNVAILABLE;
	case L3B_OUTCOME_UNACCEPTED_TAKEOVER:
		return root == L3B_EPOCH_ROOT_MISMATCH
			       ? L3B_EPOCH_SLOT_TAKEOVER_UNACCEPTED
			       : L3B_EPOCH_SLOT_UNVAILABLE;
	default:
		return L3B_EPOCH_SLOT_UNVAILABLE;
	}
}

/* One slot's classification, for callers that walk a whole closed epoch. */
struct l3b_epoch_slot_classification {
	uint64_t slot;
	enum l3b_epoch_slot_verdict verdict;
};

/* What walking every slot of a closed epoch produced.
 *
 * CLASSIFIED means every slot the epoch used was classified, no cell of the
 * epoch was left open or partial, and every record of an earlier epoch proved
 * itself terminal by its own evidence. The rows are classifications, not
 * settlement records.
 *
 * UNRESOLVED means closed recovery has work to parse: a record of this epoch or
 * of an earlier one is not terminal by its own evidence, or any cell is open or
 * partial - an unfinished reservation is unfinished work whatever epoch wrote
 * it. Rows and the row count are not an answer in that case.
 *
 * UNREADABLE means the walk cannot be trusted: a state outside the journal's
 * own enum, a used slot without an epoch, a slot carrying a later epoch, an
 * unknown cell stage, a row buffer too small, or missing inputs.
 *
 * UNDECIDED means the epoch used no slot and left no unfinished cell. It is not
 * permission: deciding that an empty journal is a safe journal belongs to the
 * caller's own evidence, and a later root says nothing about earlier records.
 *
 * None of these verdicts is the CP drop and none is permission to open the next
 * epoch: running the drop and reopening remain separate steps with their own
 * proofs.
 */
enum l3b_epoch_closed_verdict {
	L3B_EPOCH_CLOSED_UNDECIDED = 0,
	L3B_EPOCH_CLOSED_CLASSIFIED,
	L3B_EPOCH_CLOSED_UNRESOLVED,
	L3B_EPOCH_CLOSED_UNREADABLE,
};

static inline enum l3b_epoch_closed_verdict
l3b_epoch_classify_closed(
	const struct l3b_epoch_classification_input *input,
	struct l3b_epoch_slot_classification *rows,
	uint64_t row_capacity,
	uint64_t *row_count
) {
	if (input == NULL || rows == NULL || row_count == NULL) {
		return L3B_EPOCH_CLOSED_UNREADABLE;
	}
	*row_count = 0;
	uint64_t used = 0;
	for (uint64_t slot = 0; slot < input->slot_count; ++slot) {
		const struct l3b_mutation_v1 *entry = &input->slots[slot];
		const uint64_t state = entry->record.state;
		if (state > L3B_MUTATION_RETIRED) {
			return L3B_EPOCH_CLOSED_UNREADABLE;
		}
		if (state == L3B_MUTATION_UNUSED) {
			if (entry->epoch != 0) {
				return L3B_EPOCH_CLOSED_UNREADABLE;
			}
			continue;
		}
		if (entry->epoch == 0 || entry->epoch > input->epoch) {
			return L3B_EPOCH_CLOSED_UNREADABLE;
		}
		if (entry->epoch < input->epoch) {
			// A record of an earlier epoch is harmless only when
			// its own evidence says so: RETIRED alone is the
			// journal's belief, not the operation's proof.
			if (!l3b_epoch_slot_outcome_sealed(input, slot)) {
				return L3B_EPOCH_CLOSED_UNRESOLVED;
			}
			continue;
		}
		const enum l3b_epoch_slot_verdict verdict =
			l3b_epoch_slot_classify(input, slot);
		if (verdict == L3B_EPOCH_SLOT_UNVAILABLE ||
		    verdict == L3B_EPOCH_SLOT_UNFINISHED ||
		    verdict == L3B_EPOCH_SLOT_PENDING) {
			return L3B_EPOCH_CLOSED_UNRESOLVED;
		}
		if (used >= row_capacity) {
			return L3B_EPOCH_CLOSED_UNREADABLE;
		}
		rows[used].slot = slot;
		rows[used].verdict = verdict;
		++used;
	}
	switch (l3b_epoch_intent_check(input)) {
	case L3B_EPOCH_INTENT_UNREADABLE:
		return L3B_EPOCH_CLOSED_UNREADABLE;
	case L3B_EPOCH_INTENT_UNRESOLVED:
		return L3B_EPOCH_CLOSED_UNRESOLVED;
	case L3B_EPOCH_INTENT_SETTLED:
		break;
	}
	*row_count = used;

	return used == 0 ? L3B_EPOCH_CLOSED_UNDECIDED
			 : L3B_EPOCH_CLOSED_CLASSIFIED;
}

/* What the pre-drop check of a closed epoch asks.
 *
 * The CP drop is written after this check, so no slot of the closed epoch has
 * an outcome receipt yet. Requiring one here would demand the write this stage
 * is meant to precede, which is why the root side and the receipt side are two
 * stages and not one predicate.
 *
 * PROVED means every slot the epoch used reached a decided outcome at the
 * single CAS - the candidate became current, or the sealed predecessor is still
 * current - and no reservation cell was left open or partial. It does not say
 * which class the drop will carry, does not write the drop, and does not open
 * the next epoch.
 *
 * UNRESOLVED means the epoch still has work to parse: a slot whose root cannot
 * be decided, a half-written reference, or an unfinished reservation.
 *
 * UNREADABLE means the walk cannot be trusted at all.
 *
 * UNDECIDED means the epoch used no slot and left no unfinished cell; deciding
 * that an empty journal is a safe one belongs to the caller's own evidence. */
enum l3b_epoch_roots_verdict {
	L3B_EPOCH_ROOTS_UNDECIDED = 0,
	L3B_EPOCH_ROOTS_PROVED,
	L3B_EPOCH_ROOTS_UNRESOLVED,
	L3B_EPOCH_ROOTS_UNREADABLE,
};

struct l3b_epoch_root_row {
	uint64_t slot;
	enum l3b_epoch_root_verdict verdict;
};

static inline enum l3b_epoch_roots_verdict
l3b_epoch_precheck_closed(
	const struct l3b_epoch_classification_input *input,
	struct l3b_epoch_root_row *rows,
	uint64_t row_capacity,
	uint64_t *row_count
) {
	if (input == NULL || rows == NULL || row_count == NULL) {
		return L3B_EPOCH_ROOTS_UNREADABLE;
	}
	*row_count = 0;
	uint64_t used = 0;
	for (uint64_t slot = 0; slot < input->slot_count; ++slot) {
		const struct l3b_mutation_v1 *entry = &input->slots[slot];
		const uint64_t state = entry->record.state;
		if (state > L3B_MUTATION_RETIRED) {
			return L3B_EPOCH_ROOTS_UNREADABLE;
		}
		if (state == L3B_MUTATION_UNUSED) {
			if (entry->epoch != 0) {
				return L3B_EPOCH_ROOTS_UNREADABLE;
			}
			continue;
		}
		if (entry->epoch == 0 || entry->epoch > input->epoch) {
			return L3B_EPOCH_ROOTS_UNREADABLE;
		}
		if (entry->epoch < input->epoch) {
			// An earlier record is harmless only by its own sealed
			// evidence, and the drop of this epoch says nothing
			// about it.
			if (!l3b_epoch_slot_outcome_sealed(input, slot)) {
				return L3B_EPOCH_ROOTS_UNRESOLVED;
			}
			continue;
		}
		const enum l3b_epoch_root_verdict root =
			l3b_epoch_root_classify(
				input->view,
				input->profile,
				input->blocks,
				input->epoch,
				entry,
				input->slot_count
			);
		if (root == L3B_EPOCH_ROOT_UNFINISHED ||
		    root == L3B_EPOCH_ROOT_UNVAILABLE) {
			return L3B_EPOCH_ROOTS_UNRESOLVED;
		}
		if (used >= row_capacity) {
			return L3B_EPOCH_ROOTS_UNREADABLE;
		}
		rows[used].slot = slot;
		rows[used].verdict = root;
		++used;
	}
	switch (l3b_epoch_intent_check(input)) {
	case L3B_EPOCH_INTENT_UNREADABLE:
		return L3B_EPOCH_ROOTS_UNREADABLE;
	case L3B_EPOCH_INTENT_UNRESOLVED:
		return L3B_EPOCH_ROOTS_UNRESOLVED;
	case L3B_EPOCH_INTENT_SETTLED:
		break;
	}
	*row_count = used;

	return used == 0 ? L3B_EPOCH_ROOTS_UNDECIDED : L3B_EPOCH_ROOTS_PROVED;
}

/* What an interrupted completion means for recovery.
 *
 * complete() writes the reference words before the state word, so a stop
 * between the stores leaves OPEN with a partially or fully written reference.
 * Recovery cannot treat that as "nothing happened": the append returned, so a
 * record may already be written at the named location.
 *
 * The caller resolves that location in the area the cell names and reports what
 * it found. Absence must be *proved* in that exact area; a resolver that failed
 * is not proof of absence, so it is a distinct answer and it keeps the journal
 * closed instead of opening the next epoch.
 *
 *   COMPLETED   the record there is sealed, belongs to this operation and lies
 *               inside the area with a length that fits;
 *   UNFINISHED  the area was resolved, the cell's own position lies in it, and
 *               no sealed record is there: the range is the unsealed tail,
 *               excluded and never reused in place;
 *   UNRESOLVED  the position cannot be confirmed, the record could not be
 *               resolved, or its length does not fit the area: uncertainty, not
 *               absence;
 *   INVALID     the cell is not partial, the caller resolved another area, the
 *               record there belongs to another operation, or the reported
 *               result is not one of the three above.
 *
 * The predicate trusts what the caller supplies: the area, its size and the
 * pointer. It cannot prove that the pointer was obtained by resolving the
 * cell's location inside the verified area, and it cannot prove that the caller
 * walked the whole area before reporting absence. Both are the caller's
 * obligation. */
enum l3b_intent_partial_result {
	L3B_INTENT_PARTIAL_INVALID = 0,
	L3B_INTENT_PARTIAL_COMPLETED,
	L3B_INTENT_PARTIAL_UNFINISHED,
	L3B_INTENT_PARTIAL_UNRESOLVED,
};

enum l3b_intent_record_state {
	L3B_INTENT_RECORD_UNRESOLVED = 0,
	L3B_INTENT_RECORD_ABSENT,
	L3B_INTENT_RECORD_PRESENT,
};

static inline enum l3b_intent_partial_result
l3b_intent_resolve_partial(
	const struct l3b_journal_intent_v1 *intent,
	uint64_t resolved_area,
	uint64_t arena_bytes,
	enum l3b_intent_record_state record_state,
	const struct l3b_arena_record *record
) {
	if (l3b_intent_stage(intent) != L3B_INTENT_STAGE_PARTIAL ||
	    resolved_area != intent->area) {
		return L3B_INTENT_PARTIAL_INVALID;
	}
	/* The position must be confirmable before any answer is given. An
	 * absence reported for an area that does not contain the cell's own
	 * location says nothing about this reservation, so it is uncertainty,
	 * not a tail.
	 *
	 * The bound is strict: an append reserves a non-zero size and returns
	 * the start of the record, so a reservation always starts inside the
	 * area and never one past its last byte. `location == arena_bytes` is
	 * refused for the same reason a position beyond it is. */
	if (intent->location == 0 || arena_bytes == 0 ||
	    intent->location >= arena_bytes) {
		return L3B_INTENT_PARTIAL_UNRESOLVED;
	}
	switch (record_state) {
	case L3B_INTENT_RECORD_UNRESOLVED:
		return L3B_INTENT_PARTIAL_UNRESOLVED;
	case L3B_INTENT_RECORD_ABSENT:
		return L3B_INTENT_PARTIAL_UNFINISHED;
	case L3B_INTENT_RECORD_PRESENT:
		break;
	default:
		/* A result this predicate does not recognise cannot stand in
		 * for PRESENT: the caller has to name exactly what it found. */
		return L3B_INTENT_PARTIAL_INVALID;
	}
	if (record == NULL) {
		return L3B_INTENT_PARTIAL_UNRESOLVED;
	}
	if (record->state == 0 || record->format == 0) {
		return L3B_INTENT_PARTIAL_UNFINISHED;
	}
	if (record->operation != intent->operation) {
		return L3B_INTENT_PARTIAL_INVALID;
	}
	if (intent->identity != 0 &&
	    record->allocation.identity != intent->identity) {
		return L3B_INTENT_PARTIAL_INVALID;
	}
	if (record->bytes < sizeof(*record) ||
	    (uint64_t)record->bytes > arena_bytes - intent->location) {
		return L3B_INTENT_PARTIAL_UNRESOLVED;
	}

	return L3B_INTENT_PARTIAL_COMPLETED;
}

/* Report the unsealed tail of an interrupted reservation.
 *
 * l3b_role_arena_append moves the cursor before the caller writes the record
 * header (l3b_arena.h:287-308), so a stop in that window leaves the cursor
 * advanced over bytes that no header describes. The intent covers exactly that
 * window, because it is published before the append: an OPEN cell names the
 * cursor read immediately before it, and the range from that cursor up to the
 * current append offset is one reservation that never completed.
 *
 * l3b_role_arena_retire cannot release that range (l3b_arena.h:311-340): it
 * refuses any end other than the current append offset, and the live prefix
 * below it may still hold records a reader follows. So the tail is excluded,
 * never reclaimed in place; the arena is replaced when the epoch turns and the
 * old one is released only after settlement. */
static inline bool
l3b_intent_tail_range(
	const struct l3b_journal_intent_v1 *intent,
	uint64_t append_offset,
	uint64_t *start,
	uint64_t *end
) {
	if (intent == NULL || append_offset == 0 ||
	    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
		    L3B_INTENT_OPEN ||
	    intent->cursor == 0 || intent->cursor > append_offset ||
	    intent->location != 0 || intent->identity != 0) {
		return false;
	}
	if (start != NULL) {
		*start = intent->cursor;
	}
	if (end != NULL) {
		*end = append_offset;
	}

	return true;
}

/* Report the exact head reservation: the block-12 head index this operation
 * claimed and the publisher incarnation that claimed it.
 *
 * The head outlives O06 and is needed by O07, so its index cannot be derived
 * from the journal slot alone to be read later: it is recorded before the first
 * head byte changes. Neither a RETIRED journal slot nor `format == 0` permits
 * resetting that head, and an odd `sequence` does not authorise reuse either:
 * it proves the publish was interrupted, nothing more. A reset needs the closed
 * settlement to prove the former writer dead and no reader left, and the head's
 * lifetime stays as Design:259 states. */
static inline bool
l3b_intent_head_binding(
	const struct l3b_journal_intent_v1 *intent,
	uint64_t *head_index,
	uint64_t *head_incarnation
) {
	if (intent == NULL || intent->kind != L3B_INTENT_HEAD_PUBLISH ||
	    intent->cursor == 0 || intent->publisher_incarnation == 0 ||
	    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) ==
		    L3B_INTENT_FREE) {
		return false;
	}
	if (head_index != NULL) {
		*head_index = intent->cursor;
	}
	if (head_incarnation != NULL) {
		*head_incarnation = intent->publisher_incarnation;
	}

	return true;
}

/* Report whether a held recovery settlement still names this receipt.
 *
 * While any held epoch-recovery settlement names a receipt, that receipt cannot
 * be released: its evidence is the proof of the closed epoch, so recycling the
 * slot underneath it would leave the held record pointing at a stranger.
 *
 * Release order is fixed: the recovery record stops being held first, and only
 * then may the receipt it names be released. `l3b_receipt_releasable()` is the
 * gate a releasing caller must use, so the order cannot be inverted by
 * accident. A sealed receipt is never changed by this: only its release is
 * deferred. */
static inline bool
l3b_receipt_retained(
	const struct l3b_epoch_settlement_v1 *settlement,
	size_t entries,
	struct l3b_allocation_ref receipt
);

/* Report whether a receipt may be released now.
 *
 * False while a held recovery settlement still names it, so the recovery record
 * has to stop being held first. */
static inline bool
l3b_receipt_releasable(
	const struct l3b_epoch_settlement_v1 *settlement,
	size_t entries,
	struct l3b_allocation_ref receipt
);

/* What a held closed epoch says about one receipt.
 *
 * An absent record and a record that cannot be read are not "nothing is held":
 * they are unknown, and an unknown answer must not authorise a release. The
 * sealed record's own `entries` and `bytes` are used, so a caller cannot
 * shorten the list and a lying count cannot reach past the record. */
enum l3b_retention_verdict {
	L3B_RETENTION_UNKNOWN = 0,
	L3B_RETENTION_RETAINED,
	L3B_RETENTION_FREE,
};

static inline enum l3b_retention_verdict
l3b_receipt_retention_in_epoch(
	const struct l3b_epoch_recovery_v1 *recovery,
	struct l3b_allocation_ref receipt
) {
	if (recovery == NULL || receipt.location == 0 ||
	    receipt.identity == 0) {
		return L3B_RETENTION_UNKNOWN;
	}
	if (recovery->record.state == 0 ||
	    recovery->record.format != L3B_EPOCH_RECOVERY_FORMAT_V1 ||
	    recovery->record.bytes < sizeof(*recovery) ||
	    sizeof(*recovery) + (uint64_t)recovery->entries *
					sizeof(struct l3b_epoch_settlement_v1) >
		    recovery->record.bytes) {
		return L3B_RETENTION_UNKNOWN;
	}
	if (recovery->entries == 0) {
		return L3B_RETENTION_FREE;
	}

	return l3b_receipt_retained(
		       recovery->settlement, (size_t)recovery->entries, receipt
	       )
		       ? L3B_RETENTION_RETAINED
		       : L3B_RETENTION_FREE;
}

/* Report whether the receipt may be released while that closed epoch is held.
 *
 * Only a proved free answer allows it: an unknown record, or a list that cannot
 * be read, keeps the receipt where it is. */
static inline bool
l3b_receipt_releasable_in_epoch(
	const struct l3b_epoch_recovery_v1 *recovery,
	struct l3b_allocation_ref receipt
) {
	return l3b_receipt_retention_in_epoch(recovery, receipt) ==
	       L3B_RETENTION_FREE;
}

/* Report whether one closed epoch's settlement rows are well formed.
 *
 * At most one row per retained slot and never more rows than slots, which is
 * the M <= N bound for a single closure. It does not bound several retained
 * epochs at once: that needs its own count and is not claimed here. */
static inline bool
l3b_settlement_rows_valid(
	const struct l3b_epoch_settlement_v1 *settlement,
	size_t entries,
	size_t slot_count
) {
	if (settlement == NULL || slot_count == 0 || entries > slot_count) {
		return false;
	}
	for (size_t index = 0; index < entries; ++index) {
		if (settlement[index].record.location == 0 ||
		    settlement[index].record.identity == 0 ||
		    settlement[index].evidence.location == 0 ||
		    settlement[index].evidence.identity == 0) {
			return false;
		}
		for (size_t other = 0; other < index; ++other) {
			if (settlement[other].record.location ==
			    settlement[index].record.location) {
				return false;
			}
		}
	}

	return true;
}

/* Report whether a held recovery settlement still names this receipt.
 *
 * While any held epoch-recovery settlement names a receipt, that receipt cannot
 * be released: its evidence is the proof of the closed epoch, so recycling the
 * slot underneath it would leave the held record pointing at a stranger.
 *
 * Release order is fixed: the recovery record stops being held first, and only
 * then may the receipt it names be released. `l3b_receipt_releasable()` is the
 * gate a releasing caller must use, so the order cannot be inverted by
 * accident. A sealed receipt is never changed by this: only its release is
 * deferred. */
static inline bool
l3b_receipt_retained(
	const struct l3b_epoch_settlement_v1 *settlement,
	size_t entries,
	struct l3b_allocation_ref receipt
) {
	if (settlement == NULL || receipt.location == 0 ||
	    receipt.identity == 0) {
		return false;
	}
	for (size_t index = 0; index < entries; ++index) {
		if (settlement[index].evidence.location == receipt.location &&
		    settlement[index].evidence.identity == receipt.identity) {
			return true;
		}
	}

	return false;
}

static inline bool
l3b_receipt_releasable(
	const struct l3b_epoch_settlement_v1 *settlement,
	size_t entries,
	struct l3b_allocation_ref receipt
) {
	return !l3b_receipt_retained(settlement, entries, receipt);
}

/* Report an interrupted target-head publication.
 *
 * Publication stores an odd sequence, then the fields and the format, then the
 * even sequence (l3b_writer.h:595-611). It is neither a compare/exchange nor a
 * reservation, so a stop can leave the format already written: only the odd
 * sequence proves the publish never completed, and such a head is never reset
 * by its format. */
static inline bool
l3b_intent_head_interrupted(uint64_t sequence) {
	return sequence % 2 != 0;
}

/* The fields a D1 receipt seals, taken from the already frozen operation. */
struct l3b_d1_fields {
	uint64_t operation;
	uint64_t publisher_incarnation;
	uint64_t epoch;
	uint64_t request_kind;
	uint64_t target_identity;
	struct l3b_allocation_ref cohort;
	struct l3b_allocation_ref snapshot;
	const uint8_t *manifest_digest;
	uint32_t reserved_records;
	uint32_t record_bytes;
};

struct l3b_d2_fields {
	uint64_t operation;
	uint64_t epoch;
	struct l3b_allocation_ref predecessor;
	struct l3b_allocation_ref candidate;
	struct l3b_mutation_token_v1 accepted;
	uint64_t accepted_checksum;
	struct l3b_allocation_ref d1_receipt;
	uint64_t accepted_incarnation;
};

struct l3b_outcome_fields {
	uint64_t operation;
	uint64_t class;
	struct l3b_mutation_token_v1 accepted;
	uint64_t accepted_incarnation;
	uint64_t drop_sequence;
	struct l3b_allocation_ref takeover_proof;
	uint64_t takeover_incarnation;
	uint64_t takeover_operation;
};

/* Canonical checksum of a receipt, identical for the writer and the reader.
 *
 * Two words are cleared before hashing: the checksum itself and the record
 * state, because the writer seals the checksum before it stores the state. A
 * reader that clears the same two words recomputes the stored value exactly. */
static inline uint64_t
l3b_receipt_checksum(
	const uint8_t *bytes,
	size_t length,
	size_t checksum_offset,
	size_t state_offset
) {
	uint64_t checksum = UINT64_C(14695981039346656037);
	for (size_t index = 0; index < length; ++index) {
		const bool cleared =
			(index >= checksum_offset &&
			 index < checksum_offset + sizeof(uint64_t)) ||
			(index >= state_offset &&
			 index < state_offset + sizeof(uint64_t));
		const uint8_t byte = cleared ? 0 : bytes[index];
		checksum = (checksum ^ byte) * UINT64_C(1099511628211);
	}
	return checksum;
}

/* Report whether a class is one of the three sealed outcomes. */
static inline bool
l3b_outcome_class_valid(uint64_t class) {
	return class == L3B_OUTCOME_NORMAL_DROP ||
	       class == L3B_OUTCOME_ACCEPTED_TAKEOVER ||
	       class == L3B_OUTCOME_UNACCEPTED_TAKEOVER;
}

/* Report whether the takeover proof words match the class exactly.
 *
 * A normal drop carries no proof at all, so every proof word must be zero; a
 * takeover carries the whole proof, so no word may be zero. A partial proof is
 * refused in both directions, so a normal drop cannot carry an incomplete
 * takeover proof and a takeover cannot pass with a word missing. */
static inline bool
l3b_outcome_proof_shape(
	uint64_t class,
	struct l3b_allocation_ref proof,
	uint64_t incarnation,
	uint64_t operation
) {
	if (class == L3B_OUTCOME_NORMAL_DROP) {
		return proof.location == 0 && proof.identity == 0 &&
		       incarnation == 0 && operation == 0;
	}

	return proof.location != 0 && proof.identity != 0 && incarnation != 0 &&
	       operation != 0;
}

/* The epoch-recovery record a retaining supervisor writes before reopening.
 *
 * It is written after the old composition's exit is proved and after the CP
 * drop completed (Design §4.1), so it describes a closed epoch rather than
 * predicting one. `root_classification` is what recovery proved about the old
 * root, and the settlement rows are the terminal classification of that epoch's
 * journal records, one per settled slot. */
struct l3b_epoch_recovery_fields {
	uint64_t old_epoch;
	uint64_t next_epoch;
	struct l3b_allocation_ref roster;
	uint64_t slot_incarnations[2];
	uint64_t root_classification;
	const struct l3b_epoch_settlement_v1 *settlement;
	uint32_t entries;
};

/* Seal the epoch-recovery record over its settlement rows.
 *
 * An already sealed record is refused: the caller compares instead, so recovery
 * is written once per closed epoch and a repeat cannot replace it. The row
 * count is bounded by the journal slots of the epoch, which is what the slot
 * reserved. */
static inline bool
l3b_epoch_recovery_seal(
	struct l3b_epoch_recovery_v1 *recovery,
	const struct l3b_epoch_recovery_fields *fields,
	uint64_t slots
) {
	/* The complete record must fit its uint32_t byte count before any row
	 * is written. */
	if (recovery == NULL || fields == NULL ||
	    recovery->record.allocation.identity == 0 ||
	    recovery->record.state != 0 || slots == 0 ||
	    fields->old_epoch == 0 || fields->next_epoch <= fields->old_epoch ||
	    fields->roster.location == 0 || fields->roster.identity == 0 ||
	    fields->slot_incarnations[0] == 0 ||
	    fields->slot_incarnations[1] == 0 ||
	    fields->root_classification == 0 ||
	    (uint64_t)fields->entries > slots ||
	    (fields->entries != 0 && fields->settlement == NULL) ||
	    (uint64_t)fields->entries >
		    (UINT32_MAX - sizeof(*recovery)) /
			    sizeof(struct l3b_epoch_settlement_v1)) {
		return false;
	}
	const size_t bytes = sizeof(*recovery) +
			     (size_t)fields->entries *
				     sizeof(struct l3b_epoch_settlement_v1);
	recovery->old_epoch = fields->old_epoch;
	recovery->next_epoch = fields->next_epoch;
	recovery->roster = fields->roster;
	recovery->slot_incarnations[0] = fields->slot_incarnations[0];
	recovery->slot_incarnations[1] = fields->slot_incarnations[1];
	recovery->root_classification = fields->root_classification;
	recovery->entries = fields->entries;
	recovery->reserved = 0;
	for (size_t index = 0; index < fields->entries; ++index) {
		recovery->settlement[index] = fields->settlement[index];
	}
	recovery->record.format = L3B_EPOCH_RECOVERY_FORMAT_V1;
	recovery->record.bytes = (uint32_t)bytes;
	recovery->record.operation = fields->old_epoch;
	recovery->checksum = 0;
	recovery->checksum = l3b_receipt_checksum(
		(const uint8_t *)recovery,
		bytes,
		offsetof(struct l3b_epoch_recovery_v1, checksum),
		offsetof(struct l3b_epoch_recovery_v1, record.state)
	);
	__atomic_store_n(
		&recovery->record.state, L3B_RECEIPT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

/* Seal D1 over the inventory that is already frozen.
 *
 * The digest is copied, never referenced, so the receipt stays exact after the
 * manifest is retired. An already sealed receipt is refused here: the caller
 * compares instead, so a repeat returns the stored receipt and a conflict is
 * rejected rather than overwritten. */
static inline bool
l3b_d1_receipt_seal(
	struct l3b_d1_receipt_v1 *receipt, const struct l3b_d1_fields *fields
) {
	if (receipt == NULL || fields == NULL ||
	    receipt->record.allocation.identity == 0 ||
	    receipt->record.state != 0 || fields->operation == 0 ||
	    fields->epoch == 0 || fields->publisher_incarnation == 0 ||
	    fields->manifest_digest == NULL) {
		return false;
	}
	receipt->operation = fields->operation;
	receipt->publisher_incarnation = fields->publisher_incarnation;
	receipt->epoch = fields->epoch;
	receipt->request_kind = fields->request_kind;
	receipt->target_identity = fields->target_identity;
	receipt->cohort = fields->cohort;
	receipt->snapshot = fields->snapshot;
	for (size_t index = 0; index < sizeof(receipt->manifest_digest);
	     ++index) {
		receipt->manifest_digest[index] =
			fields->manifest_digest[index];
	}
	receipt->reserved_records = fields->reserved_records;
	receipt->record_bytes = fields->record_bytes;
	receipt->record.format = L3B_D1_RECEIPT_FORMAT_V1;
	receipt->record.bytes = sizeof(*receipt);
	receipt->record.operation = fields->operation;
	receipt->checksum = 0;
	receipt->checksum = l3b_receipt_checksum(
		(const uint8_t *)receipt,
		sizeof(*receipt),
		offsetof(struct l3b_d1_receipt_v1, checksum),
		offsetof(struct l3b_d1_receipt_v1, record.state)
	);
	__atomic_store_n(
		&receipt->record.state, L3B_RECEIPT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

/* Seal D2 with the exact result bytes the caller was answered with. */
static inline bool
l3b_d2_receipt_seal(
	struct l3b_d2_receipt_v1 *receipt, const struct l3b_d2_fields *fields
) {
	if (receipt == NULL || fields == NULL ||
	    receipt->record.allocation.identity == 0 ||
	    receipt->record.state != 0 || fields->operation == 0 ||
	    fields->epoch == 0) {
		return false;
	}
	receipt->operation = fields->operation;
	receipt->epoch = fields->epoch;
	receipt->predecessor = fields->predecessor;
	receipt->candidate = fields->candidate;
	receipt->accepted = fields->accepted;
	receipt->accepted_checksum = fields->accepted_checksum;
	receipt->d1_receipt = fields->d1_receipt;
	receipt->accepted_incarnation = fields->accepted_incarnation;
	receipt->record.format = L3B_D2_RECEIPT_FORMAT_V1;
	receipt->record.bytes = sizeof(*receipt);
	receipt->record.operation = fields->operation;
	receipt->checksum = 0;
	receipt->checksum = l3b_receipt_checksum(
		(const uint8_t *)receipt,
		sizeof(*receipt),
		offsetof(struct l3b_d2_receipt_v1, checksum),
		offsetof(struct l3b_d2_receipt_v1, record.state)
	);
	__atomic_store_n(
		&receipt->record.state, L3B_RECEIPT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

/* Seal the single outcome receipt in one of its three classes.
 *
 * A normal drop carries no takeover proof; both takeover classes require one,
 * because without it the fencing of the former owner is unproven. */
static inline bool
l3b_outcome_receipt_seal(
	struct l3b_outcome_receipt_v1 *receipt,
	const struct l3b_outcome_fields *fields
) {
	if (receipt == NULL || fields == NULL ||
	    receipt->record.allocation.identity == 0 ||
	    receipt->record.state != 0 || fields->operation == 0 ||
	    !l3b_outcome_class_valid(fields->class)) {
		return false;
	}
	if (!l3b_outcome_proof_shape(
		    fields->class,
		    fields->takeover_proof,
		    fields->takeover_incarnation,
		    fields->takeover_operation
	    )) {
		return false;
	}
	receipt->operation = fields->operation;
	receipt->class = fields->class;
	receipt->accepted = fields->accepted;
	receipt->accepted_incarnation = fields->accepted_incarnation;
	receipt->drop_sequence = fields->drop_sequence;
	receipt->takeover_proof = fields->takeover_proof;
	receipt->takeover_incarnation = fields->takeover_incarnation;
	receipt->takeover_operation = fields->takeover_operation;
	receipt->record.format = L3B_OUTCOME_RECEIPT_FORMAT_V1;
	receipt->record.bytes = sizeof(*receipt);
	receipt->record.operation = fields->operation;
	receipt->checksum = 0;
	receipt->checksum = l3b_receipt_checksum(
		(const uint8_t *)receipt,
		sizeof(*receipt),
		offsetof(struct l3b_outcome_receipt_v1, checksum),
		offsetof(struct l3b_outcome_receipt_v1, record.state)
	);
	__atomic_store_n(
		&receipt->record.state, L3B_RECEIPT_SEALED, __ATOMIC_RELEASE
	);

	return true;
}

/* Declared here because the repeat path below must run the canonical check. */
static inline bool
l3b_outcome_receipt_valid(const struct l3b_outcome_receipt_v1 *receipt);

/* Report whether a sealed outcome receipt is exactly this confirmation.
 *
 * Every sealed word is compared, not only the operation and the class: the same
 * operation repeated with another accepted token, incarnation, drop sequence or
 * takeover proof is a conflict and must be refused, never treated as a repeat.
 * The caller returns the stored receipt only when this is true. */
static inline bool
l3b_outcome_receipt_agrees(
	const struct l3b_outcome_receipt_v1 *receipt,
	const struct l3b_outcome_fields *fields
) {
	if (receipt == NULL || fields == NULL || fields->operation == 0 ||
	    !l3b_outcome_receipt_valid(receipt)) {
		return false;
	}

	return receipt->operation == fields->operation &&
	       receipt->class == fields->class &&
	       receipt->accepted.epoch == fields->accepted.epoch &&
	       receipt->accepted.identity == fields->accepted.identity &&
	       receipt->accepted_incarnation == fields->accepted_incarnation &&
	       receipt->drop_sequence == fields->drop_sequence &&
	       receipt->takeover_proof.location ==
		       fields->takeover_proof.location &&
	       receipt->takeover_proof.identity ==
		       fields->takeover_proof.identity &&
	       receipt->takeover_incarnation == fields->takeover_incarnation &&
	       receipt->takeover_operation == fields->takeover_operation;
}

/* Verify a sealed D1 by recomputing the canonical checksum.
 *
 * The reader uses the same cleared words as the writer, so a record whose
 * checksum, state or payload was touched after sealing is refused. */
static inline bool
l3b_d1_receipt_valid(const struct l3b_d1_receipt_v1 *receipt) {
	if (receipt == NULL ||
	    receipt->record.format != L3B_D1_RECEIPT_FORMAT_V1 ||
	    receipt->record.bytes != sizeof(*receipt) ||
	    receipt->record.state != L3B_RECEIPT_SEALED ||
	    receipt->operation == 0 || receipt->epoch == 0) {
		return false;
	}

	return receipt->checksum ==
	       l3b_receipt_checksum(
		       (const uint8_t *)receipt,
		       sizeof(*receipt),
		       offsetof(struct l3b_d1_receipt_v1, checksum),
		       offsetof(struct l3b_d1_receipt_v1, record.state)
	       );
}

static inline bool
l3b_d2_receipt_valid(const struct l3b_d2_receipt_v1 *receipt) {
	if (receipt == NULL ||
	    receipt->record.format != L3B_D2_RECEIPT_FORMAT_V1 ||
	    receipt->record.bytes != sizeof(*receipt) ||
	    receipt->record.state != L3B_RECEIPT_SEALED ||
	    receipt->operation == 0 || receipt->epoch == 0) {
		return false;
	}

	return receipt->checksum ==
	       l3b_receipt_checksum(
		       (const uint8_t *)receipt,
		       sizeof(*receipt),
		       offsetof(struct l3b_d2_receipt_v1, checksum),
		       offsetof(struct l3b_d2_receipt_v1, record.state)
	       );
}

static inline bool
l3b_outcome_receipt_valid(const struct l3b_outcome_receipt_v1 *receipt) {
	if (receipt == NULL ||
	    receipt->record.format != L3B_OUTCOME_RECEIPT_FORMAT_V1 ||
	    receipt->record.bytes != sizeof(*receipt) ||
	    receipt->record.state != L3B_RECEIPT_SEALED ||
	    receipt->operation == 0 ||
	    !l3b_outcome_class_valid(receipt->class)) {
		return false;
	}
	if (!l3b_outcome_proof_shape(
		    receipt->class,
		    receipt->takeover_proof,
		    receipt->takeover_incarnation,
		    receipt->takeover_operation
	    )) {
		return false;
	}

	return receipt->checksum ==
	       l3b_receipt_checksum(
		       (const uint8_t *)receipt,
		       sizeof(*receipt),
		       offsetof(struct l3b_outcome_receipt_v1, checksum),
		       offsetof(struct l3b_outcome_receipt_v1, record.state)
	       );
}

/* Prove a takeover by the exit of the old roster, not by the recovery record.
 *
 * Design §4.1:303-310 fixes the order: the old roster's exit is proved first,
 * then the CP drop completes, and only then is the epoch recovery written. So
 * the recovery record is a later artifact and cannot be the pre-proof of the
 * drop it describes.
 *
 * This predicate covers the enrolment half only: the domain gate closed at the
 * exact old epoch and every slot of the fixed roster having left it
 * (`l3b_gate_drained`). The receipt's reference names one exact roster cell,
 * the one the former publisher held: its index must be inside the roster and
 * the incarnation stored there must be the receipt's `takeover_incarnation`, so
 * the proof names that publisher and not any cell of the same shape.
 *
 * The exit itself cannot be inferred here: a cleared slot can also come from an
 * ordinary leave, so enrolment state alone is not exit proof. The exact proof
 * is InstanceOwner.ProveExit(), which checks the launch pidfds of the full old
 * composition (authority/instance_linux.go), and the caller must have called it
 * before sealing the drop.
 *
 * `old_epoch` is supplied by the caller and is not bound to the epoch in which
 * the former owner actually held its slot: the drained roster no longer records
 * it and the receipt carries no epoch word. So this predicate accepts any gate
 * that stands closed at the epoch it is given. Binding the two is open, and the
 * journal slot's `epoch` is the carrier that would do it.
 *
 * What remains outside this slice: the handoff comparison of the roster
 * composition, and the publisher path that would enforce the order exit -> drop
 * -> recovery. */
static inline bool
l3b_outcome_takeover_proved(
	const struct l3b_outcome_receipt_v1 *receipt,
	const struct l3b_domain_gate *gate,
	const struct l3b_enrollment_slot *roster,
	size_t slot_count,
	uint64_t old_epoch
) {
	if (receipt == NULL || gate == NULL || roster == NULL ||
	    old_epoch == 0 || !l3b_outcome_receipt_valid(receipt) ||
	    receipt->class == L3B_OUTCOME_NORMAL_DROP) {
		return false;
	}
	if (receipt->takeover_proof.location >= slot_count ||
	    roster[receipt->takeover_proof.location].incarnation !=
		    receipt->takeover_incarnation ||
	    receipt->takeover_proof.identity != receipt->takeover_incarnation) {
		return false;
	}
	if (!l3b_gate_drained(gate, old_epoch, roster, slot_count)) {
		return false;
	}

	return receipt->takeover_operation == receipt->operation;
}
