package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>
#include "modules/l3b/dataplane/l3b_receipts.h"

struct block11_fixture {
	struct l3b_role_arena *arena;
	struct l3b_block11_layout layout;
	uint64_t slots;
	unsigned long bytes;
};

static struct block11_fixture *block11_fixture_new(
	unsigned long mutation_slots, unsigned long epoch_recoveries
) {
	struct block11_fixture *fixture = calloc(1, sizeof(*fixture));
	if (fixture == NULL) {
		return NULL;
	}
	struct l3b_block11_capacity capacity = {
		.mutation_slots = mutation_slots,
		.epoch_recoveries = epoch_recoveries,
	};
	if (!l3b_block11_layout(&capacity, &fixture->layout)) {
		free(fixture);
		return NULL;
	}
	if (fixture->layout.total_bytes > SIZE_MAX) {
		free(fixture);
		return NULL;
	}
	fixture->bytes = (unsigned long)fixture->layout.total_bytes;
	fixture->slots = mutation_slots;
	fixture->arena = calloc(1, fixture->bytes);
	if (fixture->arena == NULL) {
		free(fixture);
		return NULL;
	}
	struct l3b_pool_claim claim = {0};
	claim.allocation.location = 1;
	claim.allocation.identity = 1;
	if (!l3b_role_arena_init(
		    fixture->arena, &claim, L3B_BLOCK11_ARENA_ROLE,
		    L3B_BLOCK11_ARENA_FORMAT, fixture->bytes
	    ) ||
	    !l3b_block11_fits(&fixture->layout, fixture->arena->bytes)) {
		free(fixture->arena);
		free(fixture);
		return NULL;
	}

	return fixture;
}

static void block11_fixture_free(struct block11_fixture *fixture) {
	if (fixture == NULL) {
		return;
	}
	free(fixture->arena);
	free(fixture);
}

static uint8_t *block11_fixture_base(struct block11_fixture *fixture);

static struct l3b_journal_intent_v1 *block11_fixture_intent(
	struct block11_fixture *fixture, unsigned long long reference
) {
	return l3b_block11_intent(
		block11_fixture_base(fixture), &fixture->layout, 0, reference,
		fixture->slots
	);
}

static int block11_fixture_intent_publish(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long epoch, unsigned long long operation,
	unsigned long long incarnation, unsigned long long kind,
	unsigned long long area, unsigned long long cursor
) {
	return l3b_intent_publish(
		       block11_fixture_intent(fixture, reference), epoch,
		       operation, incarnation, kind, area, cursor
	       )
		       ? 1
		       : 0;
}

static int block11_fixture_intent_owned_by(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long epoch, unsigned long long operation,
	unsigned long long incarnation
) {
	return l3b_intent_owned_by(
		       block11_fixture_intent(fixture, reference), epoch,
		       operation, incarnation
	       )
		       ? 1
		       : 0;
}

static int block11_fixture_intent_complete(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long location, unsigned long long identity
) {
	return l3b_intent_complete(
		       block11_fixture_intent(fixture, reference), location,
		       identity
	       )
		       ? 1
		       : 0;
}

static unsigned long long block11_fixture_intent_stage(
	struct block11_fixture *fixture, unsigned long long reference
) {
	return (unsigned long long)l3b_intent_stage(
		block11_fixture_intent(fixture, reference)
	);
}

// Write one word of a cell directly, so a caller can present a state the
// helpers never produce on purpose, such as a completion interrupted between
// its two stores.
static int block11_fixture_intent_poke(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long field, unsigned long long value
) {
	struct l3b_journal_intent_v1 *intent =
		block11_fixture_intent(fixture, reference);
	if (intent == NULL) {
		return 0;
	}
	switch (field) {
	case 6:
		intent->location = value;
		break;
	case 7:
		intent->identity = value;
		break;
	default:
		return 0;
	}

	return 1;
}

static int block11_fixture_intent_open_by(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long epoch, unsigned long long operation,
	unsigned long long incarnation, unsigned long long *cursor
) {
	uint64_t got = 0;
	const int ok = l3b_intent_open(
		block11_fixture_intent(fixture, reference), epoch, operation,
		incarnation, NULL, NULL, &got
	);
	*cursor = got;

	return ok;
}

static int block11_fixture_intent_done_by(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long epoch, unsigned long long operation,
	unsigned long long incarnation, unsigned long long *location,
	unsigned long long *identity
) {
	uint64_t got_location = 0;
	uint64_t got_identity = 0;
	const int ok = l3b_intent_done(
		block11_fixture_intent(fixture, reference), epoch, operation,
		incarnation, NULL, NULL, NULL, &got_location, &got_identity
	);
	*location = got_location;
	*identity = got_identity;

	return ok;
}

// Build a synthetic recovery record and ask what it says about the receipt:
// 0 unknown (absent or unreadable), 1 retained, 2 free.
static unsigned long long block11_fixture_retention_verdict(
	int present, int sealed, unsigned long long row_count,
	unsigned long long location, unsigned long long identity
) {
	if (row_count > 8) {
		return 0;
	}
	union {
		struct l3b_epoch_recovery_v1 recovery;
		uint8_t raw[sizeof(struct l3b_epoch_recovery_v1) +
			    8 * sizeof(struct l3b_epoch_settlement_v1)];
	} blob = {0};
	blob.recovery.entries = (uint32_t)row_count;
	for (unsigned long long index = 0; index < row_count; ++index) {
		blob.recovery.settlement[index].record.location = 4096 + index;
		blob.recovery.settlement[index].record.identity = 1 + index;
		blob.recovery.settlement[index].class = 1;
		blob.recovery.settlement[index].evidence.location =
			1000 + 8 * index;
		blob.recovery.settlement[index].evidence.identity = 10 + index;
	}
	if (sealed) {
		blob.recovery.record.format = L3B_EPOCH_RECOVERY_FORMAT_V1;
		blob.recovery.record.bytes =
			sizeof(struct l3b_epoch_recovery_v1) +
			(uint32_t)(row_count *
				   sizeof(struct l3b_epoch_settlement_v1));
		blob.recovery.record.state = 1;
	}
	const struct l3b_allocation_ref receipt = {
		.location = location,
		.identity = identity,
	};

	return (unsigned long long)l3b_receipt_retention_in_epoch(
		present ? &blob.recovery : NULL, receipt
	);
}
// Resolve an interrupted completion: record_state is 0 unresolved, 1 absent,
// 2 present; area and arena_bytes describe the area the caller searched.
static unsigned long long block11_fixture_intent_resolve_partial(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long resolved_area, unsigned long long arena_bytes,
	unsigned long long record_state, int sealed,
	unsigned long long operation, unsigned long long identity
) {
	struct l3b_arena_record record = {0};
	record.format = sealed ? 1 : 0;
	record.state = sealed ? 1 : 0;
	record.bytes = sealed ? (unsigned int)sizeof(record) : 0;
	record.operation = operation;
	record.allocation.identity = identity;
	// Values outside the three known ones are passed through unchanged, so a
	// caller can present a result the predicate must refuse.
	const enum l3b_intent_record_state state =
		record_state == 0 ? L3B_INTENT_RECORD_UNRESOLVED
		: record_state == 1 ? L3B_INTENT_RECORD_ABSENT
		: record_state == 2 ? L3B_INTENT_RECORD_PRESENT
				    : (enum l3b_intent_record_state)record_state;

	return (unsigned long long)l3b_intent_resolve_partial(
		block11_fixture_intent(fixture, reference), resolved_area,
		arena_bytes, state, &record
	);
}

static int block11_fixture_intent_tail_range(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long append_offset, unsigned long long *start,
	unsigned long long *end
) {
	uint64_t guard_start = 0;
	uint64_t guard_end = 0;
	const int proved = l3b_intent_tail_range(
		block11_fixture_intent(fixture, reference), append_offset,
		&guard_start, &guard_end
	)
				   ? 1
				   : 0;
	*start = guard_start;
	*end = guard_end;

	return proved;
}

static int block11_fixture_intent_head_binding(
	struct block11_fixture *fixture, unsigned long long reference,
	unsigned long long *head_index, unsigned long long *incarnation
) {
	uint64_t guard_index = 0;
	uint64_t guard_incarnation = 0;
	const int bound = l3b_intent_head_binding(
		block11_fixture_intent(fixture, reference), &guard_index,
		&guard_incarnation
	)
				  ? 1
				  : 0;
	*head_index = guard_index;
	*incarnation = guard_incarnation;

	return bound;
}

static unsigned long long block11_fixture_intent_field(
	struct block11_fixture *fixture, unsigned long long reference, int field
) {
	struct l3b_journal_intent_v1 *intent =
		block11_fixture_intent(fixture, reference);
	if (intent == NULL) {
		return 0;
	}
	switch (field) {
	case 0:
		return intent->epoch;
	case 1:
		return intent->operation;
	case 2:
		return intent->publisher_incarnation;
	case 3:
		return intent->kind;
	case 4:
		return intent->area;
	case 5:
		return intent->cursor;
	case 6:
		return intent->location;
	case 7:
		return intent->identity;
	case 8:
		return intent->state;
	default:
		return 0;
	}
}

// The retention predicate is exercised over a synthetic held settlement array:
// entry i names the evidence (1000 + 8*i, 10 + i), so a caller can name an exact
// entry and one that is not present.
static int block11_fixture_receipt_retained(
	unsigned long long entries, unsigned long long location,
	unsigned long long identity
) {
	if (entries > 8) {
		return 0;
	}
	struct l3b_epoch_settlement_v1 settlement[8];
	for (unsigned long long index = 0; index < entries; ++index) {
		settlement[index].record.location = 4096 + index;
		settlement[index].record.identity = 1 + index;
		settlement[index].class = 1;
		settlement[index].evidence.location = 1000 + 8 * index;
		settlement[index].evidence.identity = 10 + index;
	}
	const struct l3b_allocation_ref receipt = {
		.location = location,
		.identity = identity,
	};

	return l3b_receipt_retained(settlement, (size_t)entries, receipt) ? 1 : 0;
}

// Mirror the release gate over the same synthetic array.
static int block11_fixture_receipt_releasable(
	struct block11_fixture *fixture, unsigned long long entries,
	unsigned long long location, unsigned long long identity
) {
	(void)fixture;
	if (entries > 8) {
		return 0;
	}
	struct l3b_epoch_settlement_v1 settlement[8];
	for (unsigned long long index = 0; index < entries; ++index) {
		settlement[index].record.location = 4096 + index;
		settlement[index].record.identity = 1 + index;
		settlement[index].class = 1;
		settlement[index].evidence.location = 1000 + 8 * index;
		settlement[index].evidence.identity = 10 + index;
	}
	const struct l3b_allocation_ref receipt = {
		.location = location,
		.identity = identity,
	};

	return l3b_receipt_releasable(settlement, (size_t)entries, receipt)
		       ? 1
		       : 0;
}

// Report whether the rows are well formed: optionally repeat the last slot so a
// second row on the same slot can be presented.
static int block11_fixture_settlement_rows_valid(
	unsigned long long entries, unsigned long long slot_count, int duplicate
) {
	if (entries > 8) {
		return 0;
	}
	struct l3b_epoch_settlement_v1 settlement[8];
	for (unsigned long long index = 0; index < entries; ++index) {
		settlement[index].record.location = 4096 + index;
		settlement[index].record.identity = 1 + index;
		settlement[index].class = 1;
		settlement[index].evidence.location = 1000 + 8 * index;
		settlement[index].evidence.identity = 10 + index;
	}
	if (duplicate && entries > 0) {
		settlement[entries - 1].record.location =
			settlement[0].record.location;
	}

	return l3b_settlement_rows_valid(
		       settlement, (size_t)entries, (size_t)slot_count
	       )
		       ? 1
		       : 0;
}

// Entry of the synthetic held settlement array, by index.
static unsigned long long block11_fixture_settlement_evidence(
	unsigned long long index, int half
) {
	if (index > 8) {
		return 0;
	}

	return half == 0 ? 1000 + 8 * index : 10 + index;
}

static int block11_fixture_intent_interrupted(unsigned long long sequence) {
	return l3b_intent_head_interrupted(sequence) ? 1 : 0;
}

static unsigned long long block11_fixture_field(
	struct block11_fixture *fixture, int field
) {
	if (fixture == NULL) {
		return 0;
	}
	switch (field) {
	case 0:
		return fixture->layout.d1_offset;
	case 1:
		return fixture->layout.d2_offset;
	case 2:
		return fixture->layout.outcome_offset;
	case 3:
		return fixture->layout.recovery_offset;
	case 4:
		return fixture->layout.total_bytes;
	case 5:
		return fixture->arena->bytes;
	case 6:
		return fixture->arena->role;
	case 7:
		return fixture->arena->format;
	default:
		return 0;
	}
}

static uint8_t *block11_fixture_base(struct block11_fixture *fixture) {
	return (uint8_t *)fixture->arena;
}

static int block11_fixture_seal_d1(struct block11_fixture *fixture) {
	struct l3b_d1_receipt_v1 *receipt =
		l3b_block11_d1(
			block11_fixture_base(fixture), &fixture->layout, 0,
			fixture->slots
		);
	if (receipt == NULL) {
		return 0;
	}
	receipt->record.allocation.identity = 101;
	static const uint8_t digest[32] = {[0] = 0xaa, [31] = 0xbb};
	const struct l3b_d1_fields fields = {
		.operation = 7001,
		.publisher_incarnation = 17,
		.epoch = 3,
		.request_kind = 18,
		.target_identity = 500,
		.cohort = {.location = 64, .identity = 65},
		.snapshot = {.location = 96, .identity = 97},
		.manifest_digest = digest,
		.reserved_records = 4,
		.record_bytes = 512,
	};

	return l3b_d1_receipt_seal(receipt, &fields) ? 1 : 0;
}

static int block11_fixture_seal_d2(struct block11_fixture *fixture) {
	struct l3b_d2_receipt_v1 *receipt =
		l3b_block11_d2(
			block11_fixture_base(fixture), &fixture->layout, 0,
			fixture->slots
		);
	if (receipt == NULL) {
		return 0;
	}
	receipt->record.allocation.identity = 102;
	const struct l3b_d2_fields fields = {
		.operation = 7001,
		.epoch = 3,
		.predecessor = {.location = 32, .identity = 33},
		.candidate = {.location = 64, .identity = 65},
		.accepted = {.epoch = 3, .identity = 9001},
		.accepted_checksum = 0xfeed,
		.d1_receipt = {.location = 40, .identity = 101},
		.accepted_incarnation = 9002,
	};

	return l3b_d2_receipt_seal(receipt, &fields) ? 1 : 0;
}

static struct l3b_outcome_fields block11_outcome_build(
	unsigned long long operation, unsigned long long class,
	unsigned long long epoch, unsigned long long identity,
	unsigned long long incarnation, unsigned long long drop_sequence,
	unsigned long long proof_location, unsigned long long proof_identity,
	unsigned long long takeover_incarnation,
	unsigned long long takeover_operation
) {
	const struct l3b_outcome_fields fields = {
		.operation = operation,
		.class = class,
		.accepted = {.epoch = epoch, .identity = identity},
		.accepted_incarnation = incarnation,
		.drop_sequence = drop_sequence,
		.takeover_proof = {
			.location = proof_location,
			.identity = proof_identity,
		},
		.takeover_incarnation = takeover_incarnation,
		.takeover_operation = takeover_operation,
	};

	return fields;
}

static struct l3b_outcome_fields block11_outcome_fields(
	unsigned long long class, unsigned long long drop_sequence
) {
	const int takeover = class != L3B_OUTCOME_NORMAL_DROP;

	return block11_outcome_build(
		7001, class, 3, 9001, 9002, drop_sequence, takeover ? 2 : 0,
		takeover ? 19 : 0, takeover ? 19 : 0, takeover ? 7001 : 0
	);
}

// Seal with the class and the proof the caller gives, so a forbidden
// combination can be presented and proved refused rather than auto-corrected.
static int block11_fixture_seal_outcome_explicit(
	struct block11_fixture *fixture, unsigned long long operation,
	unsigned long long class, unsigned long long epoch,
	unsigned long long identity, unsigned long long incarnation,
	unsigned long long drop_sequence, unsigned long long proof_location,
	unsigned long long proof_identity,
	unsigned long long takeover_incarnation,
	unsigned long long takeover_operation
) {
	struct l3b_outcome_receipt_v1 *receipt =
		l3b_block11_outcome(
			block11_fixture_base(fixture), &fixture->layout, 0,
			fixture->slots
		);
	if (receipt == NULL) {
		return 0;
	}
	receipt->record.allocation.identity = 103;
	const struct l3b_outcome_fields fields = block11_outcome_build(
		operation, class, epoch, identity, incarnation, drop_sequence,
		proof_location, proof_identity, takeover_incarnation,
		takeover_operation
	);

	return l3b_outcome_receipt_seal(receipt, &fields) ? 1 : 0;
}

static int block11_fixture_seal_outcome(
	struct block11_fixture *fixture, unsigned long long class
) {
	return block11_fixture_seal_outcome_explicit(
		fixture, 7001, class, 3, 9001, 9002, 11,
		class == L3B_OUTCOME_NORMAL_DROP ? 0 : 128,
		class == L3B_OUTCOME_NORMAL_DROP ? 0 : 129,
		class == L3B_OUTCOME_NORMAL_DROP ? 0 : 19,
		class == L3B_OUTCOME_NORMAL_DROP ? 0 : 7001
	);
}

static int block11_fixture_outcome_agrees(
	struct block11_fixture *fixture, unsigned long long class,
	unsigned long long drop_sequence
) {
	const struct l3b_outcome_fields fields =
		block11_outcome_fields(class, drop_sequence);

	return l3b_outcome_receipt_agrees(
		       l3b_block11_outcome(
			       block11_fixture_base(fixture), &fixture->layout, 0,
			       fixture->slots
		       ),
		       &fields
	       )
		       ? 1
		       : 0;
}

static int block11_fixture_outcome_agrees_explicit(
	struct block11_fixture *fixture, unsigned long long operation,
	unsigned long long class, unsigned long long epoch,
	unsigned long long identity, unsigned long long incarnation,
	unsigned long long drop_sequence, unsigned long long proof_location,
	unsigned long long proof_identity,
	unsigned long long takeover_incarnation,
	unsigned long long takeover_operation
) {
	const struct l3b_outcome_fields fields = block11_outcome_build(
		operation, class, epoch, identity, incarnation, drop_sequence,
		proof_location, proof_identity, takeover_incarnation,
		takeover_operation
	);

	return l3b_outcome_receipt_agrees(
		       l3b_block11_outcome(
			       block11_fixture_base(fixture), &fixture->layout, 0,
			       fixture->slots
		       ),
		       &fields
	       )
		       ? 1
		       : 0;
}

// Read one word of the stored outcome receipt, so a caller can prove the
// record is unchanged after a repeat instead of trusting a boolean.
// Build the roster exit and ask the outcome receipt whether it proves the
// takeover: the gate closed at the old epoch, every slot having left it, and the
// named slot carrying the former publisher's incarnation.
// The gate epoch and the epoch handed to the predicate are separate arguments,
// so a caller can present a gate that does not stand at the epoch being claimed.
static int block11_fixture_takeover_proved(
	struct block11_fixture *fixture, unsigned long long gate_epoch,
	unsigned long long old_epoch, unsigned long long slot_count, int closed,
	int drained
) {
	const struct l3b_outcome_receipt_v1 *receipt = l3b_block11_outcome(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);
	if (old_epoch == 0 || slot_count == 0 || slot_count > 8) {
		return 0;
	}
	struct l3b_domain_gate gate = {0};
	gate.state = closed ? (gate_epoch | L3B_GATE_CLOSED_BIT) : gate_epoch;
	struct l3b_enrollment_slot roster[8];
	for (unsigned long long index = 0; index < slot_count; ++index) {
		roster[index].held_epoch = drained ? 0 : old_epoch;
		roster[index].incarnation = index == 2 ? 19 : 10 + index;
	}

	return l3b_outcome_takeover_proved(
		       receipt, &gate, roster, (size_t)slot_count, old_epoch
	       )
		       ? 1
		       : 0;
}

static unsigned long long block11_fixture_outcome_field(
	struct block11_fixture *fixture, int field
) {
	const struct l3b_outcome_receipt_v1 *receipt = l3b_block11_outcome(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);
	if (receipt == NULL) {
		return 0;
	}
	switch (field) {
	case 0:
		return receipt->operation;
	case 1:
		return receipt->class;
	case 2:
		return receipt->accepted.epoch;
	case 3:
		return receipt->accepted.identity;
	case 4:
		return receipt->accepted_incarnation;
	case 5:
		return receipt->drop_sequence;
	case 6:
		return receipt->takeover_proof.location;
	case 7:
		return receipt->takeover_proof.identity;
	case 8:
		return receipt->takeover_incarnation;
	case 9:
		return receipt->takeover_operation;
	case 10:
		return receipt->checksum;
	case 11:
		return receipt->record.state;
	default:
		return 0;
	}
}

static void block11_fixture_corrupt_outcome_checksum(
	struct block11_fixture *fixture
) {
	struct l3b_outcome_receipt_v1 *receipt = l3b_block11_outcome(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);
	if (receipt != NULL) {
		receipt->checksum ^= 1;
	}
}

static int block11_fixture_valid(struct block11_fixture *fixture, int which) {
	uint8_t *base = block11_fixture_base(fixture);
	switch (which) {
	case 0:
		return l3b_d1_receipt_valid(l3b_block11_d1(
			       base, &fixture->layout, 0, fixture->slots
		       ))
			       ? 1
			       : 0;
	case 1:
		return l3b_d2_receipt_valid(l3b_block11_d2(
			       base, &fixture->layout, 0, fixture->slots
		       ))
			       ? 1
			       : 0;
	case 2:
		return l3b_outcome_receipt_valid(l3b_block11_outcome(
			       base, &fixture->layout, 0, fixture->slots
		       ))
			       ? 1
			       : 0;
	default:
		return 0;
	}
}

static void block11_fixture_corrupt_d1_checksum(
	struct block11_fixture *fixture
) {
	struct l3b_d1_receipt_v1 *receipt = l3b_block11_d1(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);
	if (receipt != NULL) {
		receipt->checksum ^= 1;
	}
}

static unsigned long long block11_fixture_state(
	struct block11_fixture *fixture, int which
) {
	uint8_t *base = block11_fixture_base(fixture);
	switch (which) {
	case 0: {
		struct l3b_d1_receipt_v1 *receipt =
			l3b_block11_d1(base, &fixture->layout, 0, fixture->slots);
		return receipt == NULL ? 0 : receipt->record.state;
	}
	case 1: {
		struct l3b_d2_receipt_v1 *receipt =
			l3b_block11_d2(base, &fixture->layout, 0, fixture->slots);
		return receipt == NULL ? 0 : receipt->record.state;
	}
	case 2: {
		struct l3b_outcome_receipt_v1 *receipt =
			l3b_block11_outcome(
				base, &fixture->layout, 0, fixture->slots
			);
		return receipt == NULL ? 0 : receipt->record.state;
	}
	default:
		return 0;
	}
}

static unsigned long long block11_fixture_d2_token(
	struct block11_fixture *fixture, int half
) {
	struct l3b_d2_receipt_v1 *receipt = l3b_block11_d2(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);
	if (receipt == NULL) {
		return 0;
	}

	return half == 0 ? receipt->accepted.epoch : receipt->accepted.identity;
}

static unsigned long long block11_fixture_d2_incarnation(
	struct block11_fixture *fixture
) {
	struct l3b_d2_receipt_v1 *receipt = l3b_block11_d2(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);

	return receipt == NULL ? 0 : receipt->accepted_incarnation;
}

static unsigned long long block11_fixture_d1_digest_byte(
	struct block11_fixture *fixture, int index
) {
	struct l3b_d1_receipt_v1 *receipt = l3b_block11_d1(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);
	if (receipt == NULL) {
		return 0;
	}

	return receipt->manifest_digest[index];
}

static unsigned long long block11_fixture_outcome_class(
	struct block11_fixture *fixture
) {
	struct l3b_outcome_receipt_v1 *receipt = l3b_block11_outcome(
		block11_fixture_base(fixture), &fixture->layout, 0,
		fixture->slots
	);

	return receipt == NULL ? 0 : receipt->class;
}
*/
import "C"

// Intent kinds and states, mirroring the sealed enum in l3b_receipts.h.
const (
	KindNone          = uint64(C.L3B_INTENT_NONE)
	KindAppend        = uint64(C.L3B_INTENT_APPEND)
	KindHeadPublish   = uint64(C.L3B_INTENT_HEAD_PUBLISH)
	KindRegistryClaim = uint64(C.L3B_INTENT_REGISTRY_CLAIM)
	IntentFree        = uint64(C.L3B_INTENT_FREE)
	IntentOpen        = uint64(C.L3B_INTENT_OPEN)
	IntentDone        = uint64(C.L3B_INTENT_DONE)
)

// Sealed receipt state and the three outcome classes.
const (
	ReceiptUnsealed           = uint64(0)
	ReceiptSealed             = uint64(C.L3B_RECEIPT_SEALED)
	OutcomeNormalDrop         = uint64(C.L3B_OUTCOME_NORMAL_DROP)
	OutcomeAcceptedTakeover   = uint64(C.L3B_OUTCOME_ACCEPTED_TAKEOVER)
	OutcomeUnacceptedTakeover = uint64(C.L3B_OUTCOME_UNACCEPTED_TAKEOVER)
)

// Block11Fixture is a provisioned block-11 extent with the seal path attached.
// It exists so the receipt writers are exercised by a real caller instead of
// only by the layout arithmetic.
type Block11Fixture struct {
	native *C.struct_block11_fixture
}

// NewBlock11Fixture provisions one block-11 extent and attaches the role arena.
// It returns nil when the capacity, the layout or the arena is refused.
func NewBlock11Fixture(mutationSlots, epochRecoveries uint64) *Block11Fixture {
	native := C.block11_fixture_new(
		C.ulong(mutationSlots), C.ulong(epochRecoveries),
	)
	if native == nil {
		return nil
	}

	return &Block11Fixture{native: native}
}

// Close releases the fixture.
func (m *Block11Fixture) Close() {
	C.block11_fixture_free(m.native)
	m.native = nil
}

// IntentPublish publishes the intent of one reservation: the journal slot, the
// reference index it will become, and the exact owner triple.
func (m *Block11Fixture) IntentPublish(
	reference uint32, epoch, operation, incarnation, kind, area, cursor uint64,
) bool {
	return C.block11_fixture_intent_publish(
		m.native, C.ulonglong(reference), C.ulonglong(epoch),
		C.ulonglong(operation), C.ulonglong(incarnation),
		C.ulonglong(kind), C.ulonglong(area), C.ulonglong(cursor),
	) != 0
}

// IntentOwnedBy reports whether this operation owns the cell, whatever its
// state. A cell of an earlier occupant of the same slot fails here.
func (m *Block11Fixture) IntentOwnedBy(reference uint32, epoch, operation, incarnation uint64) bool {
	return C.block11_fixture_intent_owned_by(
		m.native, C.ulonglong(reference), C.ulonglong(epoch),
		C.ulonglong(operation), C.ulonglong(incarnation),
	) != 0
}

// IntentComplete records the exact reference of one published reservation.
func (m *Block11Fixture) IntentComplete(reference uint32, location, identity uint64) bool {
	return C.block11_fixture_intent_complete(
		m.native, C.ulonglong(reference), C.ulonglong(location),
		C.ulonglong(identity),
	) != 0
}

// IntentOpenBy reads a cell as an open reservation of the given owner.
func (m *Block11Fixture) IntentOpenBy(reference uint32, epoch, operation, incarnation uint64) (uint64, bool) {
	var cursor C.ulonglong
	ok := C.block11_fixture_intent_open_by(
		m.native, C.ulonglong(reference), C.ulonglong(epoch),
		C.ulonglong(operation), C.ulonglong(incarnation), &cursor,
	) != 0

	return uint64(cursor), ok
}

// IntentDoneBy reads a completed cell as this owner's reservation.
func (m *Block11Fixture) IntentDoneBy(reference uint32, epoch, operation, incarnation uint64) (uint64, uint64, bool) {
	var location, identity C.ulonglong
	ok := C.block11_fixture_intent_done_by(
		m.native, C.ulonglong(reference), C.ulonglong(epoch),
		C.ulonglong(operation), C.ulonglong(incarnation), &location,
		&identity,
	) != 0

	return uint64(location), uint64(identity), ok
}

// ReceiptRetentionInEpoch reports what a synthetic recovery record says about the
// receipt: 0 unknown (absent or unreadable), 1 retained, 2 free.
func ReceiptRetentionInEpoch(present, sealed bool, rowCount, location, identity uint64) uint64 {
	presentFlag := 0
	if present {
		presentFlag = 1
	}
	sealedFlag := 0
	if sealed {
		sealedFlag = 1
	}

	return uint64(C.block11_fixture_retention_verdict(
		C.int(presentFlag), C.int(sealedFlag), C.ulonglong(rowCount),
		C.ulonglong(location), C.ulonglong(identity),
	))
}

// PartialResolution is one resolution of the location an interrupted completion
// names: the area searched, its size, and what the resolver found there.
type PartialResolution struct {
	Area       uint64
	ArenaBytes uint64
	State      uint64 // 0 unresolved, 1 absent, 2 present
	Sealed     bool
	Operation  uint64
	Identity   uint64
}

// IntentResolvePartial reports what an interrupted completion means: 0 invalid,
// 1 completed, 2 unfinished, 3 unresolved.
func (m *Block11Fixture) IntentResolvePartial(reference uint32, resolution PartialResolution) uint64 {
	sealedFlag := 0
	if resolution.Sealed {
		sealedFlag = 1
	}

	return uint64(C.block11_fixture_intent_resolve_partial(
		m.native, C.ulonglong(reference), C.ulonglong(resolution.Area),
		C.ulonglong(resolution.ArenaBytes), C.ulonglong(resolution.State),
		C.int(sealedFlag), C.ulonglong(resolution.Operation),
		C.ulonglong(resolution.Identity),
	))
}

// IntentStage reports the exact stage of a cell: 0 invalid, 1 free, 2 open,
// 3 partial reference, 4 done.
func (m *Block11Fixture) IntentStage(reference uint32) uint64 {
	return uint64(C.block11_fixture_intent_stage(
		m.native, C.ulonglong(reference),
	))
}

// IntentPoke writes one reference word of a cell directly, to present a state
// the helpers never produce on purpose.
func (m *Block11Fixture) IntentPoke(reference uint32, field int, value uint64) bool {
	return C.block11_fixture_intent_poke(
		m.native, C.ulonglong(reference), C.ulonglong(field),
		C.ulonglong(value),
	) != 0
}

// IntentTailRange reports the unsealed range of an interrupted reservation: the
// cursor stored before the append and the current append offset.
func (m *Block11Fixture) IntentTailRange(reference uint32, appendOffset uint64) (uint64, uint64, bool) {
	var out [2]C.ulonglong
	proved := C.block11_fixture_intent_tail_range(
		m.native, C.ulonglong(reference), C.ulonglong(appendOffset),
		&out[0], &out[1],
	) != 0

	return uint64(out[0]), uint64(out[1]), proved
}

// IntentHeadBinding reports the block-12 head index and the publisher incarnation
// of a head reservation.
func (m *Block11Fixture) IntentHeadBinding(reference uint32) (uint64, uint64, bool) {
	var out [2]C.ulonglong
	bound := C.block11_fixture_intent_head_binding(
		m.native, C.ulonglong(reference), &out[0], &out[1],
	) != 0

	return uint64(out[0]), uint64(out[1]), bound
}

// IntentField reports one intent word of one reservation: 0 epoch,
// 1 operation, 2 publisher incarnation, 3 kind, 4 area, 5 cursor, 6 location,
// 7 identity, 8 state.
func (m *Block11Fixture) IntentField(reference uint32, field int) uint64 {
	return uint64(C.block11_fixture_intent_field(
		m.native, C.ulonglong(reference), C.int(field),
	))
}

// ReceiptRetained reports whether a held recovery settlement still names the
// given receipt. The array is synthetic: entry i names (1000+8i, 10+i).
func ReceiptRetained(entries, location, identity uint64) bool {
	return C.block11_fixture_receipt_retained(
		C.ulonglong(entries), C.ulonglong(location), C.ulonglong(identity),
	) != 0
}

// ReceiptReleasable reports whether the receipt may be released now.
func ReceiptReleasable(entries, location, identity uint64) bool {
	return C.block11_fixture_receipt_releasable(
		nil, C.ulonglong(entries), C.ulonglong(location),
		C.ulonglong(identity),
	) != 0
}

// SettlementRowsValid reports whether the rows are well formed for one closure:
// at most one row per slot and never more rows than slots.
func SettlementRowsValid(entries, slotCount uint64, duplicate bool) bool {
	duplicateFlag := 0
	if duplicate {
		duplicateFlag = 1
	}

	return C.block11_fixture_settlement_rows_valid(
		C.ulonglong(entries), C.ulonglong(slotCount),
		C.int(duplicateFlag),
	) != 0
}

// SettlementEvidence is the evidence reference of the synthetic held array.
func SettlementEvidence(index uint32, half int) uint64 {
	return uint64(C.block11_fixture_settlement_evidence(
		C.ulonglong(index), C.int(half),
	))
}

// HeadInterrupted reports an interrupted target-head publication.
func HeadInterrupted(sequence uint64) bool {
	return C.block11_fixture_intent_interrupted(C.ulonglong(sequence)) != 0
}

// Field reports one layout or arena word: 0 d1, 1 d2, 2 outcome, 3 recovery,
// 4 total, 5 arena bytes, 6 arena role, 7 arena format.
func (m *Block11Fixture) Field(index int) uint64 {
	return uint64(C.block11_fixture_field(m.native, C.int(index)))
}

// SealD1 seals the first D1 receipt.
func (m *Block11Fixture) SealD1() bool {
	return C.block11_fixture_seal_d1(m.native) != 0
}

// SealD2 seals the first D2 receipt.
func (m *Block11Fixture) SealD2() bool {
	return C.block11_fixture_seal_d2(m.native) != 0
}

// SealOutcome seals the first outcome receipt in one of the three classes.
func (m *Block11Fixture) SealOutcome(class uint64) bool {
	return C.block11_fixture_seal_outcome(m.native, C.ulonglong(class)) != 0
}

// OutcomeWords is one outcome confirmation, word for word. A caller supplies it
// explicitly so a forbidden combination can be presented and refused instead of
// being corrected by the fixture.
type OutcomeWords struct {
	Operation           uint64
	Class               uint64
	Epoch               uint64
	Identity            uint64
	Incarnation         uint64
	DropSequence        uint64
	ProofLocation       uint64
	ProofIdentity       uint64
	TakeoverIncarnation uint64
	TakeoverOperation   uint64
}

// SealOutcomeExplicit seals the given words exactly as supplied.
func (m *Block11Fixture) SealOutcomeExplicit(words OutcomeWords) bool {
	return C.block11_fixture_seal_outcome_explicit(
		m.native, C.ulonglong(words.Operation), C.ulonglong(words.Class),
		C.ulonglong(words.Epoch), C.ulonglong(words.Identity),
		C.ulonglong(words.Incarnation), C.ulonglong(words.DropSequence),
		C.ulonglong(words.ProofLocation), C.ulonglong(words.ProofIdentity),
		C.ulonglong(words.TakeoverIncarnation),
		C.ulonglong(words.TakeoverOperation),
	) != 0
}

// OutcomeAgreesExplicit reports whether the sealed receipt equals these words.
func (m *Block11Fixture) OutcomeAgreesExplicit(words OutcomeWords) bool {
	return C.block11_fixture_outcome_agrees_explicit(
		m.native, C.ulonglong(words.Operation), C.ulonglong(words.Class),
		C.ulonglong(words.Epoch), C.ulonglong(words.Identity),
		C.ulonglong(words.Incarnation), C.ulonglong(words.DropSequence),
		C.ulonglong(words.ProofLocation), C.ulonglong(words.ProofIdentity),
		C.ulonglong(words.TakeoverIncarnation),
		C.ulonglong(words.TakeoverOperation),
	) != 0
}

// GateState is the domain gate as a caller presents it: the epoch it stands at
// and whether admission is closed.
type GateState struct {
	Epoch  uint64
	Closed bool
}

// TakeoverProved reports whether the roster exit proves the sealed receipt's
// takeover: the gate closed at the old epoch, every slot having left it, and the
// slot the receipt names carrying the former publisher's incarnation.
func (m *Block11Fixture) TakeoverProved(gate GateState, oldEpoch, slotCount uint64, drained bool) bool {
	closedFlag := 0
	if gate.Closed {
		closedFlag = 1
	}
	drainedFlag := 0
	if drained {
		drainedFlag = 1
	}

	return C.block11_fixture_takeover_proved(
		m.native, C.ulonglong(gate.Epoch), C.ulonglong(oldEpoch),
		C.ulonglong(slotCount), C.int(closedFlag), C.int(drainedFlag),
	) != 0
}

// OutcomeField reports one stored outcome word: 0 operation, 1 class,
// 2 epoch, 3 identity, 4 incarnation, 5 drop sequence, 6 proof location,
// 7 proof identity, 8 takeover incarnation, 9 takeover operation, 10 checksum,
// 11 state.
func (m *Block11Fixture) OutcomeField(field int) uint64 {
	return uint64(C.block11_fixture_outcome_field(m.native, C.int(field)))
}

// OutcomeSnapshot returns every stored outcome word, so a caller can compare the
// record before and after a repeat instead of trusting a boolean.
func (m *Block11Fixture) OutcomeSnapshot() [12]uint64 {
	var words [12]uint64
	for field := range words {
		words[field] = m.OutcomeField(field)
	}

	return words
}

// OutcomeAgrees reports whether the sealed outcome is exactly this
// confirmation, which is the condition for returning the stored receipt.
func (m *Block11Fixture) OutcomeAgrees(class, dropSequence uint64) bool {
	return C.block11_fixture_outcome_agrees(
		m.native, C.ulonglong(class), C.ulonglong(dropSequence),
	) != 0
}

// CorruptOutcomeChecksum flips one bit of the sealed outcome checksum.
func (m *Block11Fixture) CorruptOutcomeChecksum() {
	C.block11_fixture_corrupt_outcome_checksum(m.native)
}

// Valid reports whether the stored receipt passes the canonical checksum: 0 D1,
// 1 D2, 2 outcome.
func (m *Block11Fixture) Valid(which int) bool {
	return C.block11_fixture_valid(m.native, C.int(which)) != 0
}

// CorruptD1Checksum flips one bit of the sealed D1 checksum.
func (m *Block11Fixture) CorruptD1Checksum() {
	C.block11_fixture_corrupt_d1_checksum(m.native)
}

// State reports the sealed state word: 0 D1, 1 D2, 2 outcome.
func (m *Block11Fixture) State(which int) uint64 {
	return uint64(C.block11_fixture_state(m.native, C.int(which)))
}

// D2Token reports the stored result token: half 0 is the epoch, half 1 the
// identity.
func (m *Block11Fixture) D2Token(half int) uint64 {
	return uint64(C.block11_fixture_d2_token(m.native, C.int(half)))
}

// D2Incarnation reports the stored result incarnation, the other half of the
// AcceptedVersion pair.
func (m *Block11Fixture) D2Incarnation() uint64 {
	return uint64(C.block11_fixture_d2_incarnation(m.native))
}

// D1DigestByte reports one byte of the copied manifest digest.
func (m *Block11Fixture) D1DigestByte(index int) uint64 {
	return uint64(C.block11_fixture_d1_digest_byte(m.native, C.int(index)))
}

// OutcomeClass reports the sealed outcome class.
func (m *Block11Fixture) OutcomeClass() uint64 {
	return uint64(C.block11_fixture_outcome_class(m.native))
}
