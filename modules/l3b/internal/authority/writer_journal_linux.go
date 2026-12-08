package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>
#include "modules/l3b/dataplane/l3b_catalogue.h"
#include "modules/l3b/dataplane/l3b_accepted_record.h"
#include "modules/l3b/dataplane/l3b_module_config_v2.h"
#include "modules/l3b/dataplane/l3b_receipts.h"
#include "modules/l3b/dataplane/l3b_journal.h"
#include "modules/l3b/dataplane/l3b_publisher_v2_ready.h"
#include "writer_domain.h"
// D1 adoption request built in Go and passed to go_journal_adopt_d1. The
// caller sets incarnation to 0; the receipt and cohort checks decide.
struct go_d1_request {
	uint64_t incarnation;
	uint64_t index;
	uint64_t operation;
	uint64_t receipt_index;
	uint64_t receipt_location;
	uint64_t receipt_identity;
	uint64_t cohort_location;
	uint64_t cohort_identity;
};

// Resolve one sealed receipt of block 11 through one computed layout.

// The layout is derived from the provisioned capacity, the extent is resolved
// from the caller's own block table, and the index is bounded by the same
// capacity, so a receipt is only ever read from the array that owns it.
static uint8_t *
go_block11_base(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	struct l3b_block11_layout *layout
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || layout == NULL || profile->blocks <= 11 ||
	    !l3b_block11_layout(capacity, layout) ||
	    !l3b_block11_fits(layout, blocks[11].bytes)) {
		return NULL;
	}
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view,
		profile,
		blocks,
		11,
		L3B_BLOCK11_ARENA_ROLE,
		L3B_BLOCK11_ARENA_FORMAT
	);
	return arena == NULL ? NULL : (uint8_t *)arena;
}

// The sealed candidate has to be the one this record reserved.
static bool
go_sealed_candidate(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_mutation_v1 *record
) {
	const struct l3b_accepted_snapshot_v1 *sealed = l3b_mutation_snapshot(
		view, profile, blocks, record->candidate,
		record->record.operation
	);
	return l3b_mutation_candidate_matches(record, sealed);
}

// One admitted writer of the exact epoch, resolved from the caller's mapping.
// Whether this exact participant still holds its own enrollment.
//
// This is the participant's own roster record, not the gate and not the writer
// word: it survives both closures and is cleared by Leave. Journal reads and the
// normal drop need only this; writes additionally need the open gate and the
// admitting writer word, and the three are never conflated.
static bool
go_slot_held(
	const struct l3b_instance_view *view,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view == NULL || view->layout == NULL || view->slots == NULL ||
	    slot >= view->slot_count || epoch == 0 || incarnation == 0) {
		return false;
	}

	return __atomic_load_n(
		       &view->slots[slot].incarnation, __ATOMIC_SEQ_CST
	       ) == incarnation &&
	       __atomic_load_n(
		       &view->slots[slot].held_epoch, __ATOMIC_SEQ_CST
	       ) == epoch;
}

// Whether the exact epoch still admits new claims and enrollments.
static bool
go_gate_open(const struct l3b_instance_view *view, uint64_t epoch) {
	return view != NULL && view->layout != NULL && epoch != 0 &&
	       l3b_gate_open_epoch(&view->authority->gate) == epoch;
}

// Mapping-relative offsets of the receipt cells.
//
// A reference names a cell by its offset from the start of the instance mapping
// and by its identity, never by the address the mapping happens to have. The
// caller's location, the record's references and the arena root all use this
// convention, so two participants with different mappings agree on the same cell.
static bool
go_d1_offset(
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t slots,
	uint64_t *out
) {
	if (blocks == NULL || layout == NULL || out == NULL || index >= slots) {
		return false;
	}
	*out = blocks[11].offset + layout->d1_offset +
	       index * sizeof(struct l3b_d1_receipt_v1);

	return true;
}

static bool
go_d2_offset(
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t slots,
	uint64_t *out
) {
	if (blocks == NULL || layout == NULL || out == NULL || index >= slots) {
		return false;
	}
	*out = blocks[11].offset + layout->d2_offset +
	       index * sizeof(struct l3b_d2_receipt_v1);

	return true;
}

static bool
go_outcome_offset(
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_layout *layout,
	uint64_t index,
	uint64_t slots,
	uint64_t *out
) {
	if (blocks == NULL || layout == NULL || out == NULL || index >= slots) {
		return false;
	}
	*out = blocks[11].offset + layout->outcome_offset +
	       index * sizeof(struct l3b_outcome_receipt_v1);

	return true;
}

// One admitted writer of the exact epoch, resolved from the caller's mapping.
//
// A write needs all three facts at once: this participant still holds slot 0, the
// epoch gate is open, and the writer domain admits. A held slot with a closed gate
// or a closed word is not a writer.
static struct l3b_mutation_v1 *
go_admitted_record(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation
) {
	if (view == NULL || profile == NULL || blocks == NULL || epoch == 0 ||
	    incarnation == 0) {
		return NULL;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !go_slot_held(view, 0, epoch, incarnation) ||
	    !go_gate_open(view, epoch) || !l3b_writer_admitted(domain)) {
		return NULL;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	if (record == NULL || record->record.operation != operation) {
		return NULL;
	}

	return record;
}

static bool
go_journal_seal(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t manifest_location,
	uint64_t manifest_identity
) {
	struct l3b_mutation_v1 *record = go_admitted_record(
		view, profile, blocks, epoch, incarnation, index, operation
	);
	if (record == NULL) {
		return false;
	}

	return l3b_mutation_seal(
		record, index, view, profile, blocks,
		(struct l3b_allocation_ref){
			.location = manifest_location,
			.identity = manifest_identity,
		}
	);
}

// Resolve the D1 receipt named by a reference inside the provisioned array.
//
// The reference is a mapping-relative offset plus an identity. A reference into
// the middle of a receipt or into another array is not a receipt, and the check
// does not depend on where this mapping landed.
static struct l3b_d1_receipt_v1 *
go_d1_by_ref(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	struct l3b_allocation_ref ref
) {
	if (ref.location == 0 || ref.identity == 0 || capacity == NULL) {
		return NULL;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL || ref.location < blocks[11].offset) {
		return NULL;
	}
	const uint64_t per = sizeof(struct l3b_d1_receipt_v1);
	const uint64_t in_block = ref.location - blocks[11].offset;
	if (in_block < layout.d1_offset) {
		return NULL;
	}
	const uint64_t offset = in_block - layout.d1_offset;
	if (offset % per != 0 || offset / per >= capacity->mutation_slots) {
		return NULL;
	}
	struct l3b_d1_receipt_v1 *receipt = (void *)(base + in_block);
	if (receipt->record.allocation.identity != ref.identity) {
		return NULL;
	}

	return receipt;
}

// The absolute mapping offset of one operation-manifest cell.
//
// The reference a record carries is an absolute offset, the layout is in-block,
// and the offset is derived here once so no caller repeats the arithmetic.
static bool
go_manifest_offset(
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_layout *layout,
	uint64_t slot,
	uint64_t slots,
	uint64_t *offset
) {
	if (blocks == NULL || layout == NULL || offset == NULL || slot >= slots) {
		return false;
	}
	const uint64_t step = (uint64_t)L3B_MANIFEST_CELL_BYTES;
	if (slot > (UINT64_MAX - layout->manifest_offset) / step) {
		return false;
	}
	const uint64_t in_block = layout->manifest_offset + slot * step;
	if (in_block > UINT64_MAX - blocks[11].offset) {
		return false;
	}
	*offset = blocks[11].offset + in_block;

	return true;
}

// Claim the manifest cell of one reserved journal slot.
//
// The identity comes from the instance-wide high-water mark, so the cell is
// named before any manifest exists. A cell is claimed once: another claim of the
// same cell is refused, and the cell is exactly the one its slot owns.
static bool
go_manifest_claim(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t *identity,
	uint64_t *location
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || identity == NULL || location == NULL ||
	    epoch == 0 || incarnation == 0 || operation == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return false;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain) || !go_gate_open(view, epoch)) {
		return false;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	if (record == NULL || record->record.operation != operation ||
	    l3b_mutation_state(record) != L3B_MUTATION_RESERVED) {
		return false;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return false;
	}
	struct l3b_arena_record *cell = l3b_block11_manifest(
		base, &layout, index, capacity->mutation_slots
	);
	uint64_t offset = 0;
	if (cell == NULL ||
	    !go_manifest_offset(
		    blocks, &layout, index, capacity->mutation_slots, &offset
	    ) ||
	    __atomic_load_n(&cell->allocation.identity, __ATOMIC_SEQ_CST) !=
		    0) {
		return false;
	}
	const uint64_t reserved =
		l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (reserved == 0) {
		return false;
	}
	cell->format = 0;
	cell->bytes = 0;
	cell->operation = 0;
	__atomic_store_n(&cell->state, 0, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&cell->allocation.identity, reserved, __ATOMIC_RELEASE
	);
	*identity = reserved;
	*location = offset;

	return true;
}

// Write the canonical manifest into its cell and publish SEALED.
//
// The cell is addressed by the slot index and by the exact pair the record will
// carry: another location, another identity or another operation is refused. The
// body is written before the state, so a visible cell is a complete one. An exact
// repeat of the same bytes writes nothing and spends no identity; it only
// publishes the phase if the previous attempt stopped before doing so.
static int
go_manifest_seal(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t ref_location,
	uint64_t ref_identity,
	const uint8_t *payload,
	uint64_t payload_bytes
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || payload == NULL || payload_bytes == 0 ||
	    payload_bytes > L3B_MANIFEST_MAX_PAYLOAD || epoch == 0 ||
	    incarnation == 0 || operation == 0 || ref_location == 0 ||
	    ref_identity == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain) || !go_gate_open(view, epoch)) {
		return 0;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	if (record == NULL || record->record.operation != operation) {
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return 0;
	}
	struct l3b_arena_record *cell = l3b_block11_manifest(
		base, &layout, index, capacity->mutation_slots
	);
	uint64_t expected = 0;
	if (cell == NULL ||
	    !go_manifest_offset(
		    blocks, &layout, index, capacity->mutation_slots, &expected
	    ) ||
	    expected != ref_location ||
	    __atomic_load_n(&cell->allocation.identity, __ATOMIC_SEQ_CST) !=
		    ref_identity) {
		return 0;
	}
	const uint64_t state = l3b_mutation_state(record);
	const struct l3b_allocation_ref ref = {
		.location = ref_location, .identity = ref_identity
	};
	const uint8_t *body = (const uint8_t *)(cell + 1);
	const uint64_t cell_state =
		__atomic_load_n(&cell->state, __ATOMIC_SEQ_CST);
	if (cell_state == L3B_MANIFEST_SEALED) {
		// An exact repeat is the same bytes in the same cell of the same
		// operation; anything else is a second manifest and is refused.
		if (cell->format != L3B_MANIFEST_FORMAT_V1 ||
		    cell->bytes != sizeof(*cell) + payload_bytes ||
		    cell->operation != operation ||
		    memcmp(body, payload, payload_bytes) != 0) {
			return 0;
		}
		if (state == L3B_MUTATION_RESERVED) {
			return l3b_mutation_seal(
				       record, index, view, profile, blocks, ref
			       )
				       ? 1
				       : 0;
		}

		return state >= L3B_MUTATION_SEALED &&
		       state <= L3B_MUTATION_CP_DROPPED;
	}
	if (cell_state != 0 || state != L3B_MUTATION_RESERVED) {
		return 0;
	}
	memcpy((uint8_t *)(cell + 1), payload, payload_bytes);
	cell->format = L3B_MANIFEST_FORMAT_V1;
	cell->bytes = sizeof(*cell) + (uint32_t)payload_bytes;
	cell->operation = operation;
	__atomic_store_n(&cell->state, L3B_MANIFEST_SEALED, __ATOMIC_RELEASE);
	if (!l3b_mutation_seal(record, index, view, profile, blocks, ref)) {
		return 0;
	}

	return 1;
}

// Copy the sealed manifest of one slot out of its exact cell.
//
// The caller names the pair it expects; a cell at another location, an identity
// that belongs to another occupant, a foreign format, a length outside the
// frozen bound or a cell that is not sealed is refused.
static int
go_manifest_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t index,
	uint64_t ref_location,
	uint64_t ref_identity,
	uint8_t *payload,
	uint64_t payload_capacity,
	uint64_t *payload_bytes
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || payload == NULL || payload_bytes == NULL ||
	    ref_location == 0 || ref_identity == 0) {
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return 0;
	}
	struct l3b_arena_record *cell = l3b_block11_manifest(
		base, &layout, index, capacity->mutation_slots
	);
	uint64_t expected = 0;
	if (cell == NULL ||
	    !go_manifest_offset(
		    blocks, &layout, index, capacity->mutation_slots, &expected
	    ) ||
	    expected != ref_location ||
	    __atomic_load_n(&cell->allocation.identity, __ATOMIC_SEQ_CST) !=
		    ref_identity ||
	    cell->format != L3B_MANIFEST_FORMAT_V1 ||
	    cell->bytes <= sizeof(*cell) ||
	    cell->bytes > sizeof(*cell) + L3B_MANIFEST_MAX_PAYLOAD ||
	    cell->operation == 0 ||
	    __atomic_load_n(&cell->state, __ATOMIC_ACQUIRE) !=
		    L3B_MANIFEST_SEALED) {
		return 0;
	}
	const uint64_t body_bytes = cell->bytes - sizeof(*cell);
	if (payload_capacity < body_bytes) {
		return 0;
	}
	memcpy(payload, (const uint8_t *)(cell + 1), body_bytes);
	*payload_bytes = body_bytes;

	return 1;
}

// Copy the manifest digest a sealed D1 receipt carries.
//
// The receipt is resolved by its own exact reference, so the digest compared
// before the compare/exchange is the one the receipt actually holds.
static int
go_d1_manifest_digest(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t ref_location,
	uint64_t ref_identity,
	uint8_t *digest
) {
	if (digest == NULL) {
		return 0;
	}
	const struct l3b_allocation_ref ref = {
		.location = ref_location, .identity = ref_identity
	};
	const struct l3b_d1_receipt_v1 *receipt =
		go_d1_by_ref(view, profile, blocks, capacity, ref);
	if (receipt == NULL || !l3b_d1_receipt_valid(receipt)) {
		return 0;
	}
	memcpy(digest, receipt->manifest_digest, sizeof(receipt->manifest_digest));

	return 1;
}

// Resolve the working cohort of this launch.
//
// The cohort is not read from the operation: it is the dataplane's block-7
// roster, proved to be the permanent claim of the dataplane slot, to name this
// epoch and this incarnation, and to declare exactly the composition the
// protected profile sized the block for. A caller that supplies another pair
// cannot make D1 name it.
static bool
go_working_cohort_ref(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 || location == NULL ||
	    identity == NULL || profile->blocks <= L3B_PUBLISHER_V2_READY_BLOCK) {
		return false;
	}
	const struct l3b_layout_extent extent =
		blocks[L3B_PUBLISHER_V2_READY_BLOCK];
	if (extent.bytes > SIZE_MAX) {
		return false;
	}
	const struct l3b_publisher_v2_roster *roster = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		extent.offset,
		(size_t)extent.bytes,
		_Alignof(struct l3b_publisher_v2_roster_header)
	);
	if (roster == NULL) {
		return false;
	}
	const uint64_t incarnation =
		__atomic_load_n(&roster->header.incarnation, __ATOMIC_SEQ_CST);
	uint32_t workers = 0;
	if (!l3b_publisher_v2_roster_bound(
		    roster, view, profile, blocks, epoch, incarnation
	    ) ||
	    !l3b_publisher_v2_roster_names(
		    roster, extent.bytes, epoch, incarnation, &workers
	    ) ||
	    // The protected profile sized this block exactly for the composition:
	    // a longer extent means the profile and the roster disagree.
	    extent.bytes != l3b_publisher_v2_roster_bytes(workers)) {
		return false;
	}
	*location = extent.offset;
	*identity = __atomic_load_n(
		&roster->header.allocation.identity, __ATOMIC_SEQ_CST
	);

	return *identity != 0;
}

// Seal D1 over the inventory that is already frozen in the manifest.
//
// This is the publisher's step, not a fixture: the cell is the exact one of this
// slot, the digest is the one the writer computed from the manifest bytes, and
// the phase is still RESERVED. The receipt body is sealed before the phase can
// name it.
static int
go_d1_seal(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t ref_location,
	uint64_t ref_identity,
	uint64_t cohort_location,
	uint64_t cohort_identity,
	uint64_t candidate_location,
	uint64_t candidate_identity,
	const uint8_t *digest,
	uint32_t reserved_records,
	uint32_t record_bytes
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || digest == NULL || epoch == 0 ||
	    incarnation == 0 || operation == 0 || ref_location == 0 ||
	    ref_identity == 0 || cohort_location == 0 ||
	    cohort_identity == 0 || candidate_location == 0 ||
	    candidate_identity == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain) || !go_gate_open(view, epoch)) {
		return 0;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	// D1 is sealed after the manifest: the phase is SEALED and the receipt names
	// the inventory that is already frozen in the cell.
	if (record == NULL || record->record.operation != operation ||
	    l3b_mutation_state(record) != L3B_MUTATION_SEALED ||
	    record->manifest.location == 0) {
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return 0;
	}
	struct l3b_d1_receipt_v1 *receipt = l3b_block11_d1(
		base, &layout, index, capacity->mutation_slots
	);
	uint64_t expected = 0;
	if (receipt == NULL ||
	    !go_d1_offset(
		    blocks, &layout, index, capacity->mutation_slots, &expected
	    ) ||
	    expected != ref_location ||
	    __atomic_load_n(
		    &receipt->record.allocation.identity, __ATOMIC_SEQ_CST
	    ) != ref_identity ||
	    __atomic_load_n(&receipt->record.state, __ATOMIC_SEQ_CST) != 0) {
		return 0;
	}
	// D1 names the working cohort, not one the caller chose: the block-7 roster
	// is resolved and proved here, so a receipt over another pair is never
	// sealed.
	uint64_t cohort_from_roster_location = 0;
	uint64_t cohort_from_roster_identity = 0;
	if (!go_working_cohort_ref(
		    view, profile, blocks, epoch, &cohort_from_roster_location,
		    &cohort_from_roster_identity
	    ) ||
	    cohort_from_roster_location != cohort_location ||
	    cohort_from_roster_identity != cohort_identity) {
		return 0;
	}
	struct l3b_d1_fields fields;
	memset(&fields, 0, sizeof(fields));
	fields.operation = operation;
	fields.publisher_incarnation = incarnation;
	fields.epoch = epoch;
	fields.request_kind = record->request_kind;
	fields.target_identity = record->target_identity;
	fields.cohort.location = cohort_location;
	fields.cohort.identity = cohort_identity;
	fields.snapshot.location = candidate_location;
	fields.snapshot.identity = candidate_identity;
	fields.manifest_digest = digest;
	fields.reserved_records = reserved_records;
	fields.record_bytes = record_bytes;

	return l3b_d1_receipt_seal(receipt, &fields) ? 1 : 0;
}

// The D1 body has to name this record and its sealed candidate.
static bool
go_d1_matches_record(
	const struct l3b_d1_receipt_v1 *receipt,
	const struct l3b_mutation_v1 *record
) {
	return receipt != NULL && l3b_d1_receipt_valid(receipt) &&
	       receipt->operation == record->record.operation &&
	       receipt->publisher_incarnation == record->publisher_incarnation &&
	       receipt->epoch == record->epoch &&
	       receipt->request_kind == record->request_kind &&
	       receipt->target_identity == record->target_identity &&
	       receipt->snapshot.location == record->candidate.location &&
	       receipt->snapshot.identity == record->candidate.identity;
}

// Resolve the exact sealed D1 receipt and adopt it.
//
// Epoch and a non-zero pair prove nothing about the cohort: the receipt body is
// read from block 11 and compared against the journal record, the expected
// cohort and the sealed candidate before the phase moves. On any mismatch the
// record is left as it was and no root compare/exchange happens.
static bool
go_journal_adopt_d1(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	const struct go_d1_request *request
) {
	if (request == NULL || capacity == NULL) {
		return false;
	}
	struct l3b_mutation_v1 *record = go_admitted_record(
		view, profile, blocks, epoch, request->incarnation,
		request->index, request->operation
	);
	if (record == NULL) {
		return false;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return false;
	}
	uint64_t receipt_offset = 0;
	struct l3b_d1_receipt_v1 *receipt = l3b_block11_d1(
		base, &layout, request->receipt_index,
		capacity->mutation_slots
	);
	if (receipt == NULL ||
	    !go_d1_offset(
		    blocks, &layout, request->receipt_index,
		    capacity->mutation_slots, &receipt_offset
	    ) ||
	    receipt_offset != request->receipt_location ||
	    !l3b_d1_receipt_valid(receipt) ||
	    receipt->record.allocation.identity != request->receipt_identity ||
	    receipt->operation != record->record.operation ||
	    receipt->publisher_incarnation != record->publisher_incarnation ||
	    receipt->epoch != record->epoch ||
	    receipt->request_kind != record->request_kind ||
	    receipt->target_identity != record->target_identity ||
	    receipt->snapshot.location != record->candidate.location ||
	    receipt->snapshot.identity != record->candidate.identity ||
	    receipt->cohort.location != request->cohort_location ||
	    receipt->cohort.identity != request->cohort_identity ||
	    !go_sealed_candidate(view, profile, blocks, record)) {
		return false;
	}
	const struct l3b_mutation_d1 adoption = {
		.receipt =
			{
				.location = request->receipt_location,
				.identity = request->receipt_identity,
			},
		.cohort =
			{
				.location = request->cohort_location,
				.identity = request->cohort_identity,
			},
	};

	return l3b_mutation_adopt_d1(record, request->index, &adoption);
}

struct go_d2_result {
	uint64_t epoch;
	uint64_t identity;
	uint64_t incarnation;
};

// Read the checksum of one sealed accepted snapshot. Defined with the other
// receipt helpers below and declared here, because the prepared records check
// needs it before that definition.
static bool
go_candidate_checksum(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	uint64_t *checksum
);

// Verify the sealed records a prepared operation has to carry.
//
// This is the check made before the compare/exchange, so it must not require the
// record's accepted token: that token is exactly what the prepared D2 is going
// to be answered with, and the record still holds an empty result. What is
// required is the D1 receipt resolved by the record's own reference, the sealed
// candidate, and D2 at the exact cell of this journal slot naming this
// operation, this epoch, the record's predecessor, candidate and D1 reference,
// with a non-zero sealed token and incarnation. Returns 1 and fills the sealed
// result, or 0 when any of them is not there.
static int
go_prepared_records(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	const struct l3b_mutation_v1 *record,
	uint64_t epoch,
	uint64_t index,
	uint64_t operation,
	struct go_d2_result *out
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || record == NULL || out == NULL || epoch == 0) {
		return 0;
	}
	const struct l3b_d1_receipt_v1 *d1 =
		go_d1_by_ref(view, profile, blocks, capacity, record->d1_receipt);
	if (!go_d1_matches_record(d1, record)) {
		return 0;
	}
	// The manifest reference is not resolved here: substituting the candidate
	// snapshot for the full manifest would assert a composition nobody approved.
	// What is proved is that the record still names the sealed candidate.
	if (!go_sealed_candidate(view, profile, blocks, record) ||
	    record->manifest.location == 0) {
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return 0;
	}
	uint64_t expected = 0;
	struct l3b_d2_receipt_v1 *d2 = l3b_block11_d2(
		base, &layout, index, capacity->mutation_slots
	);
	if (d2 == NULL ||
	    !go_d2_offset(
		    blocks, &layout, index, capacity->mutation_slots, &expected
	    ) ||
	    !l3b_d2_receipt_valid(d2) ||
	    d2->record.operation != operation || d2->epoch != epoch ||
	    d2->record.allocation.identity == 0 ||
	    !l3b_mutation_ref_equal(d2->predecessor, record->predecessor) ||
	    !l3b_mutation_ref_equal(d2->candidate, record->candidate) ||
	    !l3b_mutation_ref_equal(d2->d1_receipt, record->d1_receipt) ||
	    d2->accepted.epoch == 0 || d2->accepted.identity == 0 ||
	    d2->accepted_incarnation == 0) {
		return 0;
	}
	// The receipt records the checksum of the candidate it answers for. That
	// value is only evidence when it is the checksum of the exact sealed
	// candidate this record names, read here from the record and from block 0/13,
	// never taken from the receipt's own word.
	uint64_t candidate_checksum = 0;
	if (!go_candidate_checksum(
		    view, profile, blocks, record->candidate, &candidate_checksum
	    ) ||
	    d2->accepted_checksum != candidate_checksum) {
		return 0;
	}
	out->epoch = d2->accepted.epoch;
	out->identity = d2->accepted.identity;
	out->incarnation = d2->accepted_incarnation;

	return 1;
}

// Read the confirmed result of an operation the record already accepted.
//
// The sealed records are the ones the CAS was prepared with, and the sealed
// token must be the token the record was actually answered with. Anything else
// is unresolved evidence, not a refusal.
static int
go_confirmed_result(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	const struct l3b_mutation_v1 *record,
	uint64_t epoch,
	uint64_t index,
	uint64_t operation,
	struct go_d2_result *out
) {
	if (go_prepared_records(
		    view, profile, blocks, capacity, record, epoch, index,
		    operation, out
	    ) != 1) {
		return 0;
	}
	if (out->epoch != record->accepted.epoch ||
	    out->identity != record->accepted.identity) {
		return 0;
	}

	return 1;
}

// The one exact normal-drop expectation of a record, used by both the writer
// and the read-back so the two cannot drift.
static struct l3b_outcome_fields
go_journal_drop_fields(
	const struct l3b_mutation_v1 *record,
	uint64_t index,
	const struct go_d2_result *sealed
) {
	return (struct l3b_outcome_fields){
		.operation = record->record.operation,
		.class = L3B_OUTCOME_NORMAL_DROP,
		.accepted = {sealed->epoch, sealed->identity},
		.accepted_incarnation = sealed->incarnation,
		.drop_sequence = index + 1,
		.takeover_proof = {.location = 0, .identity = 0},
		.takeover_incarnation = 0,
		.takeover_operation = 0,
	};
}

// Whether a sealed outcome receipt is exactly this record's normal drop.
static bool
go_journal_drop_matches(
	const struct l3b_outcome_receipt_v1 *receipt,
	const struct l3b_mutation_v1 *record,
	uint64_t index,
	const struct go_d2_result *sealed
) {
	if (receipt == NULL || !l3b_outcome_receipt_valid(receipt)) {
		return false;
	}
	const struct l3b_outcome_fields fields =
		go_journal_drop_fields(record, index, sealed);

	return l3b_outcome_receipt_agrees(receipt, &fields);
}

// The next journal index of this writer, or UINT64_MAX when the domain cannot
// be resolved. The stop reads it before the drop walk to release a plan that
// never took its slot.
static uint64_t
go_journal_next_index(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks
) {
	if (view == NULL || profile == NULL || blocks == NULL) {
		return UINT64_MAX;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL) {
		return UINT64_MAX;
	}

	return l3b_journal_sequence(domain);
}

// Seal the normal drop of every accepted operation of this stopped writer.
//
// Returns 1 when every slot settled, 0 when the caller's mapping or arguments do
// not address this writer at all, and 2 when the stop cannot be proved - a phase
// that is not an accepted operation, evidence that does not agree with the sealed
// records, or an identity that cannot be reserved. The two refusals are kept
// apart so a caller can name the cause instead of reporting one generic failure.
//
// It runs after the admission word was confirmed zero and before the enrollment
// is released, so the per-slot checks still see the slot, the incarnation and the
// epoch. For each appended slot the sealed D2 is re-read through the confirmed
// result path (which binds predecessor, candidate and D1 to the record), the
// outcome receipt of the exact cell is sealed as NORMAL_DROP of that operation
// and accepted token, and only then is the drop published in the journal. A slot
// whose evidence does not agree is left undropped and reported.
static int
go_journal_drop_all(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || epoch == 0 || incarnation == 0 ||
	    profile->blocks <= 11 || !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return 0;
	}
	// A drop is written by a writer that no longer admits; an open word here
	// would be a stop that never closed its admission.
	uint64_t word = 0;
	if (!l3b_writer_domain_state(domain, &word) || word != 0) {
		return 2;
	}
	const uint64_t sequence = l3b_journal_sequence(domain);
	if (sequence > domain->mutation_slots) {
		return 2;
	}
	if (sequence == 0) {
		return 1;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		// The journal is not empty, so an arena that cannot be proved is an
		// unproven stop - not a clean refusal. A refusal here would claim the
		// writer never accepted anything, which this state does not show.
		return 2;
	}
	for (uint64_t index = 0; index < sequence; ++index) {
		struct l3b_mutation_v1 *record =
			l3b_journal_resolve_record(arena, domain, index);
		if (record == NULL) {
			return 2;
		}
		const uint64_t operation = record->record.operation;
		const uint64_t phase = l3b_mutation_state(record);
		// An operation that already dropped is only read: the sealed cell and
		// the stored reference have to agree exactly, and nothing may allocate
		// an identity or seal a receipt on that path.
		if (phase == L3B_MUTATION_CP_DROPPED) {
			uint64_t repeat_offset = 0;
			const struct l3b_outcome_receipt_v1 *repeat =
				l3b_block11_outcome(
					base, &layout, index,
					capacity->mutation_slots
				);
			struct go_d2_result repeat_sealed;
			if (repeat == NULL ||
			    !go_outcome_offset(
				    blocks, &layout, index,
				    capacity->mutation_slots, &repeat_offset
			    ) ||
			    go_confirmed_result(
				    view, profile, blocks, capacity, record,
				    epoch, index, operation, &repeat_sealed
			    ) != 1 ||
			    !go_journal_drop_matches(
				    repeat, record, index, &repeat_sealed
			    ) ||
			    record->outcome_receipt.location != repeat_offset ||
			    record->outcome_receipt.identity !=
				    repeat->record.allocation.identity ||
			    !l3b_mutation_record_cp_drop(
				    record, index, operation,
				    (struct l3b_allocation_ref){
					    repeat_offset,
					    repeat->record.allocation.identity
				    }
			    )) {
				return 2;
			}
			continue;
		}
		if (phase != L3B_MUTATION_ACCEPTED) {
			// A prepared answer with a written token does not make D1_ADOPTED
			// an accepted operation, and an earlier phase proves nothing.
			return 2;
		}
		struct go_d2_result sealed;
		if (go_confirmed_result(
			    view, profile, blocks, capacity, record, epoch, index,
			    operation, &sealed
		    ) != 1) {
			return 2;
		}
		uint64_t outcome_offset = 0;
		struct l3b_outcome_receipt_v1 *receipt = l3b_block11_outcome(
			base, &layout, index, capacity->mutation_slots
		);
		if (receipt == NULL ||
		    !go_outcome_offset(
			    blocks, &layout, index, capacity->mutation_slots,
			    &outcome_offset
		    )) {
			return 2;
		}
		const struct l3b_outcome_fields fields =
			go_journal_drop_fields(record, index, &sealed);
		if (__atomic_load_n(&receipt->record.state, __ATOMIC_SEQ_CST) ==
		    0) {
			if (receipt->record.allocation.identity == 0) {
				const uint64_t identity =
					l3b_allocation_reserve_ids(
						&view->authority
							 ->identity_high_water,
						1
					);
				if (identity == 0) {
					return 2;
				}
				receipt->record.allocation.identity =
					identity;
			}
			if (!l3b_outcome_receipt_seal(receipt, &fields)) {
				return 2;
			}
		} else if (!go_journal_drop_matches(receipt, record, index, &sealed)) {
			// A sealed outcome of another class or another result is not
			// this drop: it is not overwritten here.
			return 2;
		}
		const struct l3b_allocation_ref outcome = {
			outcome_offset, receipt->record.allocation.identity
		};
		if (!l3b_mutation_record_cp_drop(
			    record, index, operation, outcome
		    )) {
			return 2;
		}
	}

	return 1;
}

// Report whether every appended operation settled as an exact normal drop.
//
// The same resolution as the writer above, but read-only: the phase has to be
// CP_DROPPED, the sealed D2 has to bind predecessor, candidate and D1 to the
// record, the outcome has to name the record's own cell and be a NORMAL_DROP of
// the same operation, token and incarnation.
static bool
go_journal_cp_dropped_read(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || epoch == 0 || incarnation == 0 ||
	    profile->blocks <= 11) {
		return false;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return false;
	}
	const uint64_t sequence = l3b_journal_sequence(domain);
	if (sequence > domain->mutation_slots) {
		return false;
	}
	if (sequence == 0) {
		return true;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return false;
	}
	for (uint64_t index = 0; index < sequence; ++index) {
		const struct l3b_mutation_v1 *record =
			l3b_journal_resolve_record(arena, domain, index);
		if (record == NULL ||
		    l3b_mutation_state(record) != L3B_MUTATION_CP_DROPPED) {
			return false;
		}
		const uint64_t operation = record->record.operation;
		struct go_d2_result sealed;
		if (go_confirmed_result(
			    view, profile, blocks, capacity, record, epoch, index,
			    operation, &sealed
		    ) != 1) {
			return false;
		}
		uint64_t outcome_offset = 0;
		const struct l3b_outcome_receipt_v1 *receipt =
			l3b_block11_outcome(
				base, &layout, index, capacity->mutation_slots
			);
		if (receipt == NULL ||
		    !go_outcome_offset(
			    blocks, &layout, index, capacity->mutation_slots,
			    &outcome_offset
		    ) ||
		    !go_journal_drop_matches(receipt, record, index, &sealed) ||
		    record->outcome_receipt.location != outcome_offset ||
		    record->outcome_receipt.identity !=
			    receipt->record.allocation.identity) {
			return false;
		}
	}

	return true;
}

// Claim the block-11 receipt arena for this control-plane assignment.
//
// The arena is the one the receipt arrays live in, so it is claimed and sealed
// before any cell exists: the claim cell of block 11 names this slot and the
// arena records the exact extent the layout needs. A block already claimed, a
// foreign epoch or another participant is refused before any identity is spent.
static bool
go_receipt_arena_claim(
	const struct l3b_instance_view *view,
	struct l3b_enrollment_slot *held,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	const struct l3b_block11_capacity *capacity
) {
	if (view == NULL || view->layout == NULL || held == NULL ||
	    profile == NULL || blocks == NULL || capacity == NULL ||
	    epoch == 0 || incarnation == 0 ||
	    slot != L3B_GUEST_CONTROLPLANE_SLOT || slot >= view->slot_count ||
	    held != &view->slots[slot] ||
	    __atomic_load_n(&held->incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&held->held_epoch, __ATOMIC_SEQ_CST) != epoch ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    !l3b_instance_profile_has_pool(profile)) {
		return false;
	}
	struct l3b_block11_layout layout;
	if (!l3b_block11_layout(capacity, &layout)) {
		return false;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return false;
	}
	const struct l3b_pool_block *extent = &pool.blocks[11];
	if (extent->storage.bytes > UINT32_MAX ||
	    !l3b_block11_fits(&layout, extent->storage.bytes) ||
	    __atomic_load_n(&extent->claim, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	const uint64_t locator = l3b_instance_claim_location(profile, slot, 11);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL || claim->allocation.location != 0 ||
	    claim->allocation.identity != 0 || claim->participant != 0 ||
	    claim->operation != 0) {
		return false;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 2
	);
	if (identity == 0) {
		return false;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.slot = slot,
		.cell = 11,
		.block = 11,
		.epoch = epoch,
		.incarnation = incarnation,
		.operation = identity + 1,
		.allocation = {extent->storage.offset, identity},
	};
	*claim = (struct l3b_pool_claim){
		attempt.allocation, incarnation, attempt.operation
	};
	struct l3b_role_arena *arena =
		(void *)l3b_instance_claim_block(view, profile, pool, &attempt);
	if (arena == NULL ||
	    !l3b_role_arena_seal(
		    arena, claim, L3B_BLOCK11_ARENA_ROLE,
		    L3B_BLOCK11_ARENA_FORMAT, extent->storage.bytes
	    )) {
		return false;
	}

	return true;
}

// Claim one receipt cell of block 11.
//
// The cell is addressed by the pinned layout and its identity is taken from the
// instance-wide high-water mark, so a cell can be prepared before any manifest or
// snapshot exists. A cell is claimed once: one that already names an allocation
// is not re-addressed, and a partial claim leaves no identity behind.
static bool
go_receipt_claim(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint32_t kind,
	uint64_t *identity,
	uint64_t *location
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || identity == NULL || location == NULL ||
	    epoch == 0 || incarnation == 0 || operation == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return false;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain) || !go_gate_open(view, epoch)) {
		return false;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	// A cell belongs to a reserved operation of this writer: the journal slot
	// has to name it, so a cell can never be prepared for an operation the
	// journal has not reserved.
	if (record == NULL || record->record.operation != operation ||
	    l3b_mutation_state(record) != L3B_MUTATION_RESERVED) {
		return false;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return false;
	}
	struct l3b_arena_record *cell = NULL;
	uint64_t offset = 0;
	switch (kind) {
	case 0:
		cell = (struct l3b_arena_record *)l3b_block11_d1(
			base, &layout, index, capacity->mutation_slots
		);
		if (!go_d1_offset(
			    blocks, &layout, index, capacity->mutation_slots,
			    &offset
		    )) {
			return false;
		}
		break;
	case 1:
		cell = (struct l3b_arena_record *)l3b_block11_d2(
			base, &layout, index, capacity->mutation_slots
		);
		if (!go_d2_offset(
			    blocks, &layout, index, capacity->mutation_slots,
			    &offset
		    )) {
			return false;
		}
		break;
	case 2:
		cell = (struct l3b_arena_record *)l3b_block11_outcome(
			base, &layout, index, capacity->mutation_slots
		);
		if (!go_outcome_offset(
			    blocks, &layout, index, capacity->mutation_slots,
			    &offset
		    )) {
			return false;
		}
		break;
	default:
		return false;
	}
	if (cell == NULL ||
	    __atomic_load_n(&cell->allocation.identity, __ATOMIC_SEQ_CST) !=
		    0) {
		return false;
	}
	const uint64_t reserved = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 1
	);
	if (reserved == 0) {
		return false;
	}
	cell->format = 0;
	cell->bytes = 0;
	cell->operation = 0;
	__atomic_store_n(&cell->state, 0, __ATOMIC_SEQ_CST);
	__atomic_store_n(
		&cell->allocation.identity, reserved, __ATOMIC_RELEASE
	);
	*identity = reserved;
	*location = offset;

	return true;
}

// Read the checksum of one sealed accepted snapshot.
//
// The receipt records the checksum of the candidate it answers for, and that
// value is read from the sealed snapshot itself, never from the caller.
static bool
go_candidate_checksum(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	uint64_t *checksum
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    checksum == NULL || ref.location == 0 || ref.identity == 0) {
		return false;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		ref.location,
		sizeof(*prefix),
		_Alignof(struct l3b_accepted_snapshot_v1)
	);
	if (prefix == NULL ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_ACCEPTED_SNAPSHOT_SEALED ||
	    prefix->allocation.identity != ref.identity) {
		return false;
	}
	const struct l3b_accepted_snapshot_v1 *snapshot =
		l3b_accepted_snapshot_resolve_exact(
			view, profile, blocks, ref, prefix->operation
		);
	if (snapshot == NULL) {
		return false;
	}
	*checksum = snapshot->checksum;

	return true;
}

// Resolve the incarnation of the object an accepted result names.
//
// Returns 1 with the incarnation when the accepted snapshot row carries that
// identity and its exact sealed record proves the value, 0 when no row carries
// the identity, and -1 when a row carries it but does not prove the value. The
// caller treats a named but unproved row as missing evidence; an identity that
// names no row is a result outside the snapshot, which this receipt cannot read
// as an object.
static int
go_accepted_object_incarnation(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_mutation_v1 *record,
	uint64_t accepted_identity,
	uint64_t *incarnation
) {
	if (view == NULL || profile == NULL || blocks == NULL || record == NULL ||
	    accepted_identity == 0 || incarnation == NULL) {
		return -1;
	}
	const struct l3b_accepted_snapshot_v1 *candidate =
		l3b_mutation_snapshot(
			view, profile, blocks, record->candidate,
			record->record.operation
		);
	if (candidate == NULL) {
		return -1;
	}
	const size_t services = candidate->service_count;
	const size_t virtual_services = candidate->virtual_service_count;
	const size_t module_configs = candidate->module_config_count;
	if (services > SIZE_MAX - virtual_services ||
	    services + virtual_services > SIZE_MAX - module_configs) {
		return -1;
	}
	const size_t total = services + virtual_services + module_configs;
	const uint64_t operation = record->record.operation;
	bool named = false;
	for (size_t at = 0; at < total; ++at) {
		const struct l3b_accepted_snapshot_row *row = &candidate->rows[at];
		if (row->record.identity != accepted_identity) {
			continue;
		}
		if (named) {
			return -1;
		}
		named = true;
		// The row's segment is the candidate's claim, not evidence of the
		// record's kind: a row put in the wrong segment is refused by
		// acceptance later, while this receipt still has to answer the
		// object its identity names. The sealed record's own format decides.
		uint64_t value = 0;
		unsigned resolved = 0;
		const struct l3b_accepted_service_v1 *service =
			l3b_accepted_service_resolve_exact(
				view, profile, blocks, row->record, operation
			);
		if (service != NULL) {
			value = service->incarnation;
			++resolved;
		}
		const struct l3b_accepted_virtual_service_v1 *version =
			l3b_accepted_virtual_service_resolve_exact(
				view, profile, blocks, row->record, operation
			);
		if (version != NULL) {
			value = version->incarnation;
			++resolved;
		}
		const struct l3b_accepted_module_config_v1 *config =
			l3b_accepted_module_config_resolve_exact(
				view, profile, blocks, row->record, operation
			);
		if (config != NULL) {
			value = config->incarnation;
			++resolved;
		}
		if (resolved != 1 || value == 0) {
			return -1;
		}
		*incarnation = value;
	}

	return named ? 1 : 0;
}

// Seal the D2 receipt of one adopted operation from its own journal record.
//
// The receipt answers with the record's own predecessor, candidate and D1
// receipt, so it cannot describe another composition. The cell has to be the one
// the claim of this slot wrote, and the phase has to be adopted: a receipt sealed
// earlier would answer for a state nobody adopted.
static int
go_d2_seal(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t cell_location,
	uint64_t cell_identity,
	uint64_t accepted_epoch,
	uint64_t accepted_identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || epoch == 0 || incarnation == 0 ||
	    operation == 0 || cell_location == 0 || cell_identity == 0 ||
	    accepted_epoch == 0 || accepted_identity == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain) || !go_gate_open(view, epoch)) {
		return 0;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	if (record == NULL || record->record.operation != operation ||
	    l3b_mutation_state(record) != L3B_MUTATION_D1_ADOPTED) {
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return 0;
	}
	uint64_t offset = 0;
	struct l3b_d2_receipt_v1 *receipt = l3b_block11_d2(
		base, &layout, index, capacity->mutation_slots
	);
	if (receipt == NULL ||
	    !go_d2_offset(
		    blocks, &layout, index, capacity->mutation_slots, &offset
	    ) ||
	    offset != cell_location ||
	    __atomic_load_n(
		    &receipt->record.allocation.identity, __ATOMIC_SEQ_CST
	    ) != cell_identity) {
		return 0;
	}
	uint64_t accepted_checksum = 0;
	if (!go_candidate_checksum(
		    view, profile, blocks, record->candidate, &accepted_checksum
	    )) {
		return 0;
	}
	// The accepted result names an object row: read its incarnation from that
	// exact sealed record. A result whose identity names no row of the snapshot
	// has no object incarnation there (a delete removes its row), so the receipt
	// keeps the publisher identity it always carried instead of inventing one.
	uint64_t accepted_incarnation = incarnation;
	switch (go_accepted_object_incarnation(
		view, profile, blocks, record, accepted_identity,
		&accepted_incarnation
	)) {
	case 1:
		break;
	case 0:
		accepted_incarnation = incarnation;
		break;
	default:
		return 0;
	}
	const struct l3b_d2_fields fields = {
		.operation = operation,
		.epoch = epoch,
		.predecessor = record->predecessor,
		.candidate = record->candidate,
		.accepted = {accepted_epoch, accepted_identity},
		.accepted_checksum = accepted_checksum,
		.d1_receipt = record->d1_receipt,
		.accepted_incarnation = accepted_incarnation,
	};

	return l3b_d2_receipt_seal(receipt, &fields) ? 1 : 0;
}

// Record the CP drop only for the exact sealed NORMAL_DROP of this operation.
//
// The drop runs after the writer word is closed, so it needs the held slot but no
// admitting word and no open gate. It still has to name the same operation, the
// same result and the same records as the answer: the outcome receipt is resolved
// by its own exact cell and compared with the one verified D2.
static int
go_journal_cp_drop(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t receipt_index,
	uint64_t receipt_location,
	uint64_t receipt_identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || epoch == 0 || incarnation == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return 0;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	// A record that already dropped this operation is an exact repeat: the
	// phase must not be read as "not accepted", and the repeat is decided by
	// l3b_mutation_record_cp_drop on the same outcome reference.
	if (record == NULL || record->record.operation != operation ||
	    l3b_mutation_state(record) < L3B_MUTATION_ACCEPTED ||
	    receipt_index != index) {
		// The drop belongs to this slot's own cell: another index would settle
		// one operation with another operation's evidence, and the read-back at
		// stop would then reject what this path accepted.
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_block11_base(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		// The operation, the phase and the index already matched, so an arena
		// that cannot be proved is missing evidence, not bad input: the same
		// state makes the orderly stop report uncertainty.
		return 2;
	}
	uint64_t outcome_offset = 0;
	struct l3b_outcome_receipt_v1 *receipt = l3b_block11_outcome(
		base, &layout, receipt_index, capacity->mutation_slots
	);
	if (receipt == NULL ||
	    !go_outcome_offset(
		    blocks, &layout, receipt_index, capacity->mutation_slots,
		    &outcome_offset
	    ) ||
	    outcome_offset != receipt_location ||
	    receipt->record.allocation.identity != receipt_identity) {
		return 0;
	}
	// The same expectation the stop writes and reads: operation, class, the
	// sealed token with its own incarnation, and the drop number.
	//
	// The phase and the cell already matched, so a sealed result that cannot be
	// read is not bad input: it is an unsettled operation, and the caller must
	// not retry the acceptance because of it.
	struct go_d2_result sealed;
	if (go_confirmed_result(
		    view, profile, blocks, capacity, record, epoch, index,
		    operation, &sealed
	    ) != 1) {
		return 2;
	}
	if (!go_journal_drop_matches(receipt, record, index, &sealed)) {
		return 2;
	}

	return l3b_mutation_record_cp_drop(
		       record, index, operation,
		       (struct l3b_allocation_ref){
			       .location = receipt_location,
			       .identity = receipt_identity,
		       }
	       )
		       ? 1
		       : 0;
}

// Whether the guarded root is exactly the record's predecessor.
//
// The guard holds the published location still, so the comparison is made against
// what the guard pinned, not against a second read of a root another publisher
// can move. The record at that location is then checked by the exact accepted
// snapshot resolver: claim, role, format, declared size, checksum and rows all
// have to hold, and its identity has to be the predecessor's.
static bool
go_root_is_predecessor(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_root_guard *guard,
	const struct l3b_mutation_v1 *record
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    guard == NULL || record == NULL ||
	    record->predecessor.location == 0 ||
	    record->predecessor.identity == 0 ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) !=
		    record->predecessor.location) {
		return false;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		record->predecessor.location,
		sizeof(*prefix),
		_Alignof(struct l3b_arena_record)
	);
	if (prefix == NULL ||
	    prefix->allocation.identity != record->predecessor.identity) {
		return false;
	}
	const struct l3b_allocation_ref ref = {
		record->predecessor.location, prefix->allocation.identity
	};

	return l3b_accepted_snapshot_resolve_exact(
		       view, profile, blocks, ref, prefix->operation
	       ) != NULL;
}

// Prove the exact effect of one ModuleConfig create under the held guard.
//
// Everything is read from the sealed records and the request's own expected
// bytes: nothing comes from the permit admission or a caller's stage output.
// The predecessor and the candidate are the resolved snapshots the acceptance
// already holds, so the comparison cannot run against a root that moved.
//
// The proof covers: one reserved role-5 record and one dependency; the new row
// is that record with this operation's name and identity; every other row and
// revision is byte for byte the predecessor's and only the module-config
// revision advances by one without wrapping; the dependency is the exact
// virtual-service row the link names, in the predecessor and therefore in the
// unchanged candidate section too; the sealed record resolves through the
// exact role-5 resolver, carries the request's export and link byte for byte,
// and names a virtual service at that exact incarnation; the record's target
// head resolves to its exact block-12 slot, bound to this config incarnation,
// still UNUSED with sequence zero and an empty target; and no new head store
// happens here at all.
static bool
go_journal_module_config_effect(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_role_arena *arena,
	struct l3b_writer_domain_v1 *domain,
	const struct l3b_mutation_v1 *record,
	const struct l3b_accepted_snapshot_v1 *candidate,
	const struct l3b_accepted_snapshot_v1 *predecessor,
	const struct l3b_accepted_snapshot_row *added,
	const uint8_t *export,
	uint64_t export_bytes,
	const struct l3b_accepted_name *link_name,
	uint64_t link_incarnation
) {
	if (view == NULL || profile == NULL || blocks == NULL || arena == NULL ||
	    domain == NULL || record == NULL || candidate == NULL ||
	    predecessor == NULL || added == NULL || export == NULL ||
	    export_bytes == 0 || link_name == NULL ||
	    !l3b_accepted_name_valid(link_name) || link_incarnation == 0 ||
	    record->reserved_count != 1 || record->dependency_count != 1 ||
	    !l3b_mutation_ref_equal(added->record, record->refs[0]) ||
	    added->record.identity != record->target_identity) {
		return false;
	}
	// The candidate keeps the other sections byte for byte and advances only
	// the module-config revision, by exactly one and without wrapping.
	if (candidate->service_count != predecessor->service_count ||
	    candidate->virtual_service_count !=
		    predecessor->virtual_service_count ||
	    candidate->module_config_count !=
		    predecessor->module_config_count + 1 ||
	    candidate->service_revision != predecessor->service_revision ||
	    candidate->virtual_service_revision !=
		    predecessor->virtual_service_revision ||
	    predecessor->module_config_revision == UINT64_MAX ||
	    candidate->module_config_revision !=
		    predecessor->module_config_revision + 1) {
		return false;
	}
	const uint64_t kept = predecessor->service_count +
			      predecessor->virtual_service_count;
	if (memcmp(candidate->rows, predecessor->rows,
		   kept * sizeof(candidate->rows[0])) != 0 ||
	    memcmp(candidate->rows + kept,
		   predecessor->rows + kept,
		   predecessor->module_config_count *
			   sizeof(candidate->rows[0])) != 0) {
		return false;
	}
	// The dependency names the exact virtual-service row the link resolves
	// against: the predecessor's row, which the unchanged candidate section
	// still holds.
	const struct l3b_accepted_snapshot_row *vs_row = NULL;
	if (l3b_mutation_row_named(
		    predecessor, L3B_SNAPSHOT_VIRTUAL_SERVICE, link_name, &vs_row
	    ) != L3B_ROW_FOUND ||
	    !l3b_mutation_ref_equal(record->refs[1], vs_row->record)) {
		return false;
	}
	const struct l3b_module_config_record_v1 *module =
		l3b_module_config_record_resolve(
			view, profile, blocks, record->refs[0]
		);
	if (module == NULL ||
	    module->record.operation != record->record.operation ||
	    l3b_accepted_name_compare(&module->name, &added->name) != 0) {
		return false;
	}
	// The stored link and body are the request's own, byte for byte: the
	// expected link's reference is the row just resolved, never a value the
	// caller supplied.
	const struct l3b_module_config_link_v1 expected = {
		.name = *link_name,
		.incarnation = link_incarnation,
		.virtual_service = vs_row->record,
	};
	const struct l3b_module_config_link_v1 *stored =
		(const void *)((const uint8_t *)module + module->links_offset);
	if (memcmp(stored, &expected, sizeof(expected)) != 0 ||
	    !l3b_module_config_link_vs_valid(
		    view, profile, blocks, stored
	    )) {
		return false;
	}
	if (module->export_bytes != export_bytes ||
	    memcmp((const uint8_t *)module + module->export_offset,
		   export, (size_t)export_bytes) != 0) {
		return false;
	}
	// The target head the record carries resolves to its exact block-12 slot.
	// The slot identity is the reference's own identity minus one, so a head
	// of another slot, another incarnation or any activity is a refusal.
	const uint64_t head_index = module->target_head.identity - 1;
	const uint64_t heads_base = blocks[L3B_WRITER_DOMAIN_BLOCK].offset +
				    domain->target_heads_offset;
	if (head_index >= domain->target_heads ||
	    module->target_head.location !=
		    heads_base + head_index * sizeof(struct l3b_target_head_v1)) {
		return false;
	}
	const struct l3b_target_head_v1 *head = l3b_target_head_slot(
		arena, domain, head_index
	);
	if (head == NULL ||
	    head->record.format != L3B_TARGET_HEAD_FORMAT_V1 ||
	    head->record.allocation.identity != 0 ||
	    head->record.bytes != sizeof(*head) ||
	    head->record.operation != 0 ||
	    head->record.state != 0 ||
	    head->slot_identity != head_index + 1 ||
	    head->module_config_incarnation != module->incarnation ||
	    head->sequence != 0 ||
	    head->state != L3B_TARGET_HEAD_UNUSED ||
	    head->target.location != 0 || head->target.identity != 0) {
		return false;
	}

	return true;
}

// Accept one prepared operation, or report what is already recorded.
//
// Returns 1 for the exact accepted result, 0 when the operation is provably not
// accepted, and 2 when the evidence does not settle it. The guard is taken
// before anything is decided, so the classification is not made against a root
// another publisher can still move: a predecessor that cannot be proved live is
// uncertainty, never a refusal, and a proven acceptance without a usable sealed
// answer is 2 as well. There is no second compare/exchange.
static int
go_journal_accept(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	const struct l3b_enrollment_slot *slot,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t result_epoch,
	uint64_t result_identity,
	uint64_t permit_required,
	uint64_t permit_kind,
	uint64_t permit_instance,
	const char *permit_name,
	uint64_t permit_name_bytes,
	const uint8_t *permit_token,
	uint64_t permit_token_bytes,
	uint64_t permit_absence_start,
	uint64_t permit_absence_end,
	uint64_t module_config_effect,
	const uint8_t *module_export,
	uint64_t module_export_bytes,
	const char *module_link_name,
	uint64_t module_link_name_bytes,
	uint64_t module_link_incarnation
) {
	if (view == NULL || slot == NULL || slot != view->slots ||
	    capacity == NULL || epoch == 0 || incarnation == 0 ||
	    result_epoch == 0 || result_identity == 0 ||
	    !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain) || !go_gate_open(view, epoch)) {
		return 0;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	if (record == NULL || record->record.operation != operation) {
		return 0;
	}
	size_t count = 0;
	struct l3b_root_guard *guard =
		(void *)l3b_layout_guards(view->layout, &count);
	if (guard == NULL || count == 0 ||
	    l3b_root_acquire_once(&view->authority->catalogue, guard) !=
		    L3B_ROOT_ACQUIRED) {
		// Nothing is proved without the guard, so this is not a refusal that
		// invites a retry.
		return 2;
	}
	const bool unaccepted =
		go_root_is_predecessor(view, profile, blocks, guard, record);
	const uint64_t stored_epoch =
		__atomic_load_n(&record->accepted.epoch, __ATOMIC_SEQ_CST);
	const uint64_t stored_identity =
		__atomic_load_n(&record->accepted.identity, __ATOMIC_SEQ_CST);
	const bool exact = stored_epoch == result_epoch &&
			   stored_identity == result_identity;
	const uint64_t phase = l3b_mutation_state(record);
	if (phase >= L3B_MUTATION_ACCEPTED) {
		struct go_d2_result sealed;
		const int confirmed =
			exact &&
			go_confirmed_result(
				view, profile, blocks, capacity, record, epoch,
				index, operation, &sealed
			) == 1;
		l3b_root_guard_release(guard);

		return confirmed ? 1 : 2;
	}
	if (phase != L3B_MUTATION_D1_ADOPTED) {
		l3b_root_guard_release(guard);

		return unaccepted ? 0 : 2;
	}
	struct go_d2_result sealed;
	if (go_prepared_records(
		    view, profile, blocks, capacity, record, epoch, index,
		    operation, &sealed
	    ) != 1 ||
	    sealed.epoch != result_epoch || sealed.identity != result_identity) {
		l3b_root_guard_release(guard);

		return unaccepted ? 0 : 2;
	}
	// The candidate is resolved before the admission is decided, because the
	// acceptance would resolve it too: a check that ran before that proof would not
	// be the last thing before the CAS.
	const struct l3b_accepted_snapshot_v1 *candidate = l3b_mutation_snapshot(
		view, profile, blocks, record->candidate, record->record.operation
	);
	if (!l3b_mutation_candidate_matches(record, candidate)) {
		l3b_root_guard_release(guard);

		return unaccepted ? 0 : 2;
	}
	// Admission is decided here, on the last protected boundary before the single
	// CAS: the permit is checked with the clock read at this instant, and nothing is
	// written. The effect is the acceptance below — the candidate that names this
	// object becomes the root — so a permit is never made spent by a create that the
	// CAS did not accept, and no shared word says otherwise.
	if (permit_required != 0 || permit_kind != 0) {
		struct l3b_accepted_name name = {0};
		uint64_t now = 0;
		if (permit_required == 0 || permit_kind == 0 ||
		    permit_name == NULL || permit_name_bytes == 0 ||
		    permit_name_bytes > sizeof(name.bytes) ||
		    permit_token == NULL ||
		    permit_token_bytes != L3B_PERMIT_TOKEN_BYTES) {
			l3b_root_guard_release(guard);

			return 0;
		}
		// A module config create is proved only against the exact live guarded
		// predecessor. A root that has moved on leaves the acceptance
		// unproved, which is unavailable rather than a known refusal.
		if (permit_kind == 3u && !unaccepted) {
			l3b_root_guard_release(guard);

			return 2;
		}
		name.length = (uint8_t)permit_name_bytes;
		memcpy(name.bytes, permit_name, (size_t)permit_name_bytes);
		// The admitted name has to be the row of ITS OWN kind whose record is exactly
		// this operation's target: the sealed candidate is what says which object this
		// create publishes, and a row of another kind is not that object.
		//
		// The third catalogue kind (PermitKindModuleConfig) is proved through the
		// segment helpers, so absence and unprovability stay apart, and its effect
		// proof runs after the pair was proved absent and before the clock.
		struct l3b_accepted_name module_link = {0};
		const struct l3b_accepted_snapshot_row *added = NULL;
		const struct l3b_accepted_snapshot_row *rows = candidate->rows;
		uint64_t rows_count = 0;
		bool named = false;
		if (permit_kind == L3B_CATALOGUE_SERVICE) {
			rows_count = candidate->service_count;
		} else if (permit_kind == L3B_CATALOGUE_VIRTUAL_SERVICE) {
			rows += candidate->service_count;
			rows_count = candidate->virtual_service_count;
		} else if (permit_kind == 3u) {
			if (module_config_effect == 0 || module_export == NULL ||
			    module_export_bytes == 0 ||
			    module_link_name == NULL ||
			    module_link_name_bytes == 0 ||
			    module_link_name_bytes > sizeof(module_link.bytes)) {
				l3b_root_guard_release(guard);

				return 0;
			}
			module_link.length = (uint8_t)module_link_name_bytes;
			memcpy(module_link.bytes,
			       module_link_name,
			       (size_t)module_link_name_bytes);
			switch (l3b_mutation_row_named(
				candidate, L3B_SNAPSHOT_MODULE_CONFIG, &name,
				&added
			)) {
			case L3B_ROW_FOUND:
				named = added->record.identity == result_identity;
				break;
			case L3B_ROW_ABSENT:
				break;
			default:
				l3b_root_guard_release(guard);

				return 0;
			}
			rows = NULL;
			rows_count = 0;
		} else {
			l3b_root_guard_release(guard);

			return 0;
		}
		for (uint64_t row = 0; row < rows_count; ++row) {
			if (memcmp(&rows[row].name, &name, sizeof(name)) == 0 &&
			    rows[row].record.identity == result_identity) {
				named = true;

				break;
			}
		}
		// The permit is valid only while the name is still absent from the accepted
		// predecessor this operation replaces. That is the accepted effect of the
		// pair itself: a create accepted for this name makes every older grant of it
		// dead, while a create of ANY OTHER name leaves this one untouched.
		const struct l3b_arena_record *predecessor_prefix = l3b_layout_resolve(
			view->layout, L3B_LAYOUT_POOLS,
			record->predecessor.location, sizeof(*predecessor_prefix),
			_Alignof(struct l3b_accepted_snapshot_v1)
		);
		const struct l3b_accepted_snapshot_v1 *predecessor =
			predecessor_prefix == NULL
				? NULL
				: l3b_mutation_snapshot(
					  view, profile, blocks,
					  record->predecessor,
					  predecessor_prefix->operation
				  );
		if (predecessor == NULL) {
			l3b_root_guard_release(guard);

			return unaccepted ? 0 : 2;
		}
		const struct l3b_accepted_snapshot_row *older = predecessor->rows;
		uint64_t older_count = 0;
		if (permit_kind == L3B_CATALOGUE_SERVICE) {
			older_count = predecessor->service_count;
		} else if (permit_kind == L3B_CATALOGUE_VIRTUAL_SERVICE) {
			older += predecessor->service_count;
			older_count = predecessor->virtual_service_count;
		} else {
			older += predecessor->service_count +
				 predecessor->virtual_service_count;
			older_count = predecessor->module_config_count;
		}
		bool present = false;
		if (permit_kind == 3u) {
			const struct l3b_accepted_snapshot_row *older_row = NULL;
			switch (l3b_mutation_row_named(
				predecessor, L3B_SNAPSHOT_MODULE_CONFIG, &name,
				&older_row
			)) {
			case L3B_ROW_FOUND:
				present = true;
				break;
			default:
				break;
			}
		} else {
			for (uint64_t row = 0; row < older_count; ++row) {
				if (memcmp(&older[row].name, &name, sizeof(name)) == 0) {
					present = true;

					break;
				}
			}
		}
		// The exact module-config effect is proved here, under the guard, after
		// the pair was proved still absent and before the clock is read: the
		// permit check stays the last protected action before the single CAS.
		// The requirement is the module kind's own: a service or virtual
		// service create has no module-config effect to prove.
		const bool module_effect = permit_kind != 3u ||
					   go_journal_module_config_effect(
						   view, profile, blocks, arena,
						   domain, record, candidate,
						   predecessor, added, module_export,
						   module_export_bytes, &module_link,
						   module_link_incarnation
					   );
		// The clock is read at the last instant: after the pair was proved still
		// absent from the predecessor and with nothing but the acceptance left.
		if (present || !named || !module_effect ||
		    !l3b_accepted_name_valid(&name) ||
		    !l3b_writer_monotonic_ms(&now) ||
		    l3b_permit_check(
			    arena, domain, permit_token, (size_t)permit_token_bytes,
			    permit_kind, &name, permit_instance, epoch,
			    permit_absence_start, permit_absence_end, now
		    ) != L3B_PERMIT_ACCEPTED) {
			l3b_root_guard_release(guard);

			return 0;
		}
	}
	const struct l3b_mutation_token_v1 result = {
		.epoch = result_epoch,
		.identity = result_identity,
	};
	const bool accepted = l3b_mutation_accept(
		record, index, view, profile, blocks, domain, epoch, guard,
		result
	);
	const uint64_t after = l3b_mutation_state(record);
	// The guard pins the record, not the catalogue: the classification also
	// reads where the root points now, so an acceptance is proved by the
	// published candidate and a refusal by the unchanged predecessor.
	const uint64_t root_after = __atomic_load_n(
		&view->authority->catalogue.location, __ATOMIC_SEQ_CST
	);
	const bool stillUnaccepted =
		go_root_is_predecessor(view, profile, blocks, guard, record);
	const uint64_t after_epoch =
		__atomic_load_n(&record->accepted.epoch, __ATOMIC_SEQ_CST);
	const uint64_t after_identity =
		__atomic_load_n(&record->accepted.identity, __ATOMIC_SEQ_CST);
	if (after >= L3B_MUTATION_ACCEPTED) {
		const int confirmed =
			root_after == record->candidate.location &&
			after_epoch == result_epoch &&
			after_identity == result_identity &&
			go_confirmed_result(
				view, profile, blocks, capacity, record, epoch,
				index, operation, &sealed
			) == 1;
		l3b_root_guard_release(guard);

		return confirmed ? 1 : 2;
	}
	l3b_root_guard_release(guard);
	if (accepted) {
		// The root moved but the phase did not: the result may or may not be
		// the one recorded.
		return 2;
	}
	if (root_after == record->predecessor.location && stillUnaccepted &&
	    after_epoch == 0 && after_identity == 0) {
		return 0;
	}

	return 2;
}

// Answer with the sealed original result of an accepted operation.
static int
go_journal_d2(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	struct go_d2_result *out
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || out == NULL || epoch == 0 ||
	    incarnation == 0 || !go_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_mutation_arena(view, profile, blocks);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation) {
		return 0;
	}
	struct l3b_mutation_v1 *record =
		l3b_journal_resolve_record(arena, domain, index);
	if (record == NULL || record->record.operation != operation) {
		return 0;
	}
	const uint64_t phase = l3b_mutation_state(record);
	if (phase < L3B_MUTATION_ACCEPTED) {
		// Before the CAS nothing is decided, but the root may already have
		// moved without the phase being recorded: then the outcome is
		// uncertain and the answer must not look like a plain refusal.
		if (phase == L3B_MUTATION_D1_ADOPTED) {
			// A plain refusal needs the exact predecessor proved live under
			// the guard; a root that merely looks unchanged, or a guard that
			// cannot be taken, leaves the outcome uncertain.
			size_t count = 0;
			struct l3b_root_guard *guard =
				(void *)l3b_layout_guards(view->layout, &count);
			if (guard == NULL || count == 0 ||
			    l3b_root_acquire_once(
				    &view->authority->catalogue, guard
			    ) != L3B_ROOT_ACQUIRED) {
				return 2;
			}
			const bool unaccepted = go_root_is_predecessor(
				view, profile, blocks, guard, record
			);
			l3b_root_guard_release(guard);
			if (!unaccepted) {
				return 2;
			}
		}

		return 0;
	}
	if (go_confirmed_result(
		    view, profile, blocks, capacity, record, epoch, index,
		    operation, out
	    ) != 1) {
		// The operation is accepted, so a missing or unusable sealed answer is
		// unresolved evidence: the records are kept and nothing is retried.
		return 2;
	}

	return 1;
}


*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"google.golang.org/protobuf/proto"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Journal phases, in the order the writer domain advances them.
const (
	JournalUnused      = 0
	JournalReserved    = 1
	JournalSealed      = 2
	JournalD1Adopted   = 3
	JournalAccepted    = 4
	JournalCPDropped   = 5
	JournalDrained     = 6
	JournalRetired     = 7
	journalRefCapacity = 32
)

var (
	// ErrJournalUnbound means block 12 is not a claimed writer arena of this
	// participant.
	ErrJournalUnbound = errors.New("l3b journal: writer arena is not bound")
	// ErrJournalEmpty means the slot was never reserved.
	ErrJournalEmpty = errors.New("l3b journal: empty slot")
	// ErrJournalCorrupt means the record does not prove it belongs here.
	ErrJournalCorrupt = errors.New("l3b journal: corrupt record")
	// ErrJournalRefused means the phase transition was refused by its own
	// precondition, not by a broken mapping.
	ErrJournalRefused = errors.New("l3b journal: transition refused")
	// ErrJournalClosed means the writer domain is not admitting writes.
	ErrJournalClosed = errors.New("l3b journal: writer domain is not admitting")
	// ErrJournalUnavailable means the evidence and the record do not agree, or
	// acceptance happened but its phase was not recorded. The records are kept,
	// no second compare/exchange is attempted and the operation is not repeated.
	ErrJournalUnavailable = errors.New("l3b journal: state unavailable")
)

// MutationToken is the accepted result: the epoch the operation ran in and the
// identity the caller is answered with.
type MutationToken struct {
	Epoch    uint64
	Identity uint64
}

// JournalRequest is one operation reservation.
type JournalRequest struct {
	Operation   uint64
	Publisher   uint64
	Epoch       uint64
	RequestKind uint64
	Target      uint64
	Predecessor AllocationRef
	Candidate   AllocationRef
	Reserved    []AllocationRef
	Dependency  []AllocationRef
}

// D1Adoption names one sealed D1 receipt of block 11 and the cohort the launch
// expects.
//
// The receipt body is read from block 11 and compared against the journal record,
// this cohort and the sealed candidate; only then is the phase advanced.
type D1Adoption struct {
	Receipt AllocationRef
	Cohort  AllocationRef
	Index   uint64
}

// CPDrop names one sealed outcome receipt of block 11.
type CPDrop struct {
	Receipt AllocationRef
	Index   uint64
}

// JournalRecord is one consistent read of a slot.
type JournalRecord struct {
	Operation      uint64
	Phase          uint64
	Publisher      uint64
	Epoch          uint64
	RequestKind    uint64
	Target         uint64
	Predecessor    AllocationRef
	Candidate      AllocationRef
	Manifest       AllocationRef
	D1Receipt      AllocationRef
	Accepted       MutationToken
	OutcomeReceipt AllocationRef
	Reserved       []AllocationRef
	Dependency     []AllocationRef
}

func nativeRef(ref AllocationRef) C.struct_l3b_allocation_ref {
	return C.struct_l3b_allocation_ref{
		location: C.uint64_t(ref.Location),
		identity: C.uint64_t(ref.Identity),
	}
}

func nativeBlock11Capacity(capacity Block11Capacity) C.struct_l3b_block11_capacity {
	return C.struct_l3b_block11_capacity{
		mutation_slots:   C.uint64_t(capacity.MutationSlots),
		epoch_recoveries: C.uint64_t(capacity.EpochRecoveries),
	}
}

func allocationRef(ref C.struct_l3b_allocation_ref) AllocationRef {
	return AllocationRef{Location: uint64(ref.location), Identity: uint64(ref.identity)}
}

func allocationRefs(first *C.struct_l3b_allocation_ref, count uint64) []AllocationRef {
	out := make([]AllocationRef, count)
	if count == 0 {
		return out
	}
	for index, native := range unsafe.Slice(first, int(count)) {
		out[index] = allocationRef(native)
	}

	return out
}

// nativeRefs copies a reference slice into C memory for the duration of one call;
// the request points at it, so it cannot live in Go memory.
func nativeRefs(refs []AllocationRef) (*C.struct_l3b_allocation_ref, func(), bool) {
	if len(refs) == 0 {
		return nil, func() {}, true
	}
	storage := C.calloc(1, C.size_t(len(refs))*C.size_t(C.sizeof_struct_l3b_allocation_ref))
	if storage == nil {
		return nil, func() {}, false
	}
	native := unsafe.Slice((*C.struct_l3b_allocation_ref)(storage), len(refs))
	for index, ref := range refs {
		native[index] = nativeRef(ref)
	}

	return &native[0], func() { C.free(storage) }, true
}

// withJournal runs one journal operation against this participant's own claimed
// block 12 while the participant lock is held.
//
// requireAdmitted is set for every path that has to refuse at this Go entry
// before touching the journal: the writer domain must admit writes at its exact
// open word, so a closed writer cannot keep appending while the epoch gate is
// still open. The acceptance path does not set it, because its own
// compare/exchange entry checks the writer admission in C under the same held
// lock: a closed admission still refuses a new acceptance there, and settlement
// never gains a right to accept. Reads and the normal CP drop do not set it
// either: they run after admission was closed.
func (m *InstanceParticipant) withJournal(
	epoch uint64, requireAdmitted bool,
	operation func(*C.struct_l3b_role_arena, *C.struct_l3b_writer_domain_v1) error,
) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	// The caller has to be the control plane in its own enrollment, and that is
	// read under the lock rather than from a snapshot taken before it.
	if state.slot == nil ||
		state.slotIndex != uint32(PublisherV2ControlplaneSlot) ||
		state.incarnation == 0 {
		return ErrJournalUnbound
	}
	domain, err := state.writerDomainLocked(epoch, requireAdmitted)
	if err != nil {
		return err
	}
	if requireAdmitted && !bool(C.l3b_writer_admitted(domain)) {
		return ErrJournalClosed
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	defer pins.Unpin()
	arena := C.l3b_mutation_arena(
		&state.view, &state.profile.native, &state.profile.blocks[0],
	)
	if arena == nil {
		return ErrJournalUnbound
	}

	return operation(arena, domain)
}

// journalRecordLocked resolves one record under the held lock.
func journalRecordLocked(
	arena *C.struct_l3b_role_arena,
	domain *C.struct_l3b_writer_domain_v1,
	index uint64,
) (*C.struct_l3b_mutation_v1, error) {
	slot := C.l3b_journal_slot(arena, domain, C.uint64_t(index))
	if slot == nil {
		return nil, ErrJournalCorrupt
	}
	if index >= uint64(C.l3b_journal_sequence(domain)) &&
		bool(C.l3b_mutation_blank(slot)) {
		return nil, ErrJournalEmpty
	}
	record := C.l3b_journal_resolve_record(arena, domain, C.uint64_t(index))
	if record == nil {
		return nil, ErrJournalCorrupt
	}

	return record, nil
}

// withJournalMapping pins the participant mapping for a shim that resolves block
// 11 and block 12 from the caller's own view.
func (m *InstanceParticipant) withJournalMapping(
	operation func(
		*C.struct_l3b_instance_view, *C.struct_l3b_instance_profile,
		*C.struct_l3b_layout_extent, *C.struct_l3b_block11_capacity,
		C.uint64_t,
	) bool,
) bool {
	state := m.state
	if state == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	// The participant, the pinned capacity and the incarnation are read under
	// the same lock the write uses: a participant that left, or a mapping whose
	// capacity was never pinned, cannot be addressed by a later call.
	if state.slot == nil || state.profile == nil ||
		state.slotIndex != uint32(PublisherV2ControlplaneSlot) ||
		state.incarnation == 0 || state.block11.MutationSlots == 0 ||
		state.block11.EpochRecoveries == 0 {
		return false
	}
	capacity := nativeBlock11Capacity(state.block11)
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	pins.Pin(&capacity)
	defer pins.Unpin()

	return operation(
		&state.view, &state.profile.native, &state.profile.blocks[0],
		&capacity, C.uint64_t(state.incarnation),
	)
}

// PinBlock11Capacity fixes the block-11 capacity this participant verifies
// receipts with.
//
// The capacity is a property of the launch, not of one request: pinning it once
// keeps a later caller from addressing a different layout for the same mapping.
func (m *InstanceParticipant) PinBlock11Capacity(capacity Block11Capacity) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}
	if capacity.MutationSlots == 0 || capacity.EpochRecoveries == 0 {
		return ErrJournalRefused
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	// The capacity is a property of the verified attach, not of one request: a
	// second pin could re-address receipts this participant already verified.
	if state.block11.MutationSlots != 0 || state.block11.EpochRecoveries != 0 {
		if state.block11 != capacity {
			return ErrJournalRefused
		}

		return nil
	}
	state.block11 = capacity

	return nil
}

// ReceiptKind names one receipt array of block 11.
type ReceiptKind uint32

// The three receipt arrays of one journal slot.
const (
	ReceiptD1 ReceiptKind = iota
	ReceiptD2
	ReceiptOutcome
)

// ReceiptCell is the cell a claim bound: its mapping offset and its identity.
// It is the same pair as AllocationRef; the layer passes both names to the same
// calls, so the identity is declared once rather than converted at every site.
type ReceiptCell = AllocationRef

// ClaimReceiptArena claims and seals the block-11 receipt arena.
//
// The receipt arrays live inside that arena, so it is claimed before any cell:
// the claim names this control-plane slot, and the arena records the exact
// extent the pinned capacity needs. A second claim, a foreign epoch or another
// participant is refused before any identity is spent.
func (m *InstanceParticipant) ClaimReceiptArena(epoch uint64) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.slot == nil || state.profile == nil ||
		state.slotIndex != uint32(PublisherV2ControlplaneSlot) ||
		state.incarnation == 0 || state.block11.MutationSlots == 0 ||
		state.block11.EpochRecoveries == 0 {
		return ErrJournalUnbound
	}
	capacity := nativeBlock11Capacity(state.block11)
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	pins.Pin(&capacity)
	defer pins.Unpin()
	if !bool(C.go_receipt_arena_claim(
		&state.view,
		state.slot,
		&state.profile.native,
		&state.profile.blocks[0],
		C.size_t(state.slotIndex),
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
		&capacity,
	)) {
		return ErrJournalRefused
	}

	return nil
}

// ClaimReceiptCell claims one receipt cell of block 11 for this journal slot.
//
// The identity comes from the instance-wide high-water mark, so a cell can be
// prepared before any manifest or snapshot exists. A cell is claimed once: the
// same cell again, or a kind outside the three arrays, is refused.
func (m *InstanceParticipant) ClaimReceiptCell(
	epoch, index, operation uint64, kind ReceiptKind,
) (ReceiptCell, error) {
	var cell ReceiptCell
	var identity, location C.uint64_t
	claimed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return bool(C.go_receipt_claim(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint32_t(kind), &identity, &location,
		))
	})
	if !claimed {
		return cell, ErrJournalRefused
	}
	cell.Identity = uint64(identity)
	cell.Location = uint64(location)

	return cell, nil
}

// JournalNextIndex answers the slot the next append of this epoch will take.
//
// It is what a caller needs to prove a reservation before it publishes one: the
// plan names the slot, and the append below has to take exactly that slot. The
// sequence is read with the writer domain held and admitted, so the answer is the
// same one the append will see.
func (m *InstanceParticipant) JournalNextIndex(epoch uint64) (uint64, error) {
	var index uint64
	err := m.withJournal(epoch, true,
		func(_ *C.struct_l3b_role_arena, domain *C.struct_l3b_writer_domain_v1) error {
			index = uint64(C.l3b_journal_sequence(domain))

			return nil
		})
	if err != nil {
		return 0, err
	}

	return index, nil
}

// JournalAppendAt reserves one exact journal slot for one operation.
//
// A reservation published for a slot is only meaningful if the record takes that
// same slot: otherwise the planned cells and the record would describe different
// operations. The sequence is compared inside the same protected append, so a
// slot that moved is refused before any record is written.
func (m *InstanceParticipant) JournalAppendAt(
	epoch, index uint64, request JournalRequest,
) error {
	if len(request.Reserved)+len(request.Dependency) > journalRefCapacity {
		return ErrJournalRefused
	}
	refs := make([]AllocationRef, 0, len(request.Reserved)+len(request.Dependency))
	refs = append(refs, request.Reserved...)
	refs = append(refs, request.Dependency...)
	native, release, ok := nativeRefs(refs)
	if !ok {
		return ErrJournalRefused
	}
	defer release()

	return m.withJournal(epoch, true, func(arena *C.struct_l3b_role_arena, domain *C.struct_l3b_writer_domain_v1) error {
		if uint64(C.l3b_journal_sequence(domain)) != index {
			return ErrJournalRefused
		}
		reservation := C.struct_l3b_mutation_request{
			operation:             C.uint64_t(request.Operation),
			publisher_incarnation: C.uint64_t(request.Publisher),
			epoch:                 C.uint64_t(request.Epoch),
			request_kind:          C.uint64_t(request.RequestKind),
			target_identity:       C.uint64_t(request.Target),
			predecessor:           nativeRef(request.Predecessor),
			candidate:             nativeRef(request.Candidate),
			refs:                  native,
			reserved_count:        C.uint32_t(len(request.Reserved)),
			dependency_count:      C.uint32_t(len(request.Dependency)),
		}
		if C.l3b_journal_append(arena, domain, &reservation) == nil {
			return ErrJournalRefused
		}

		return nil
	})
}

// JournalAppend reserves the next journal slot for one operation.
//
// It returns the slot index, which is the record's own identity. The write runs
// only while the epoch gate is open and the writer domain still admits.
func (m *InstanceParticipant) JournalAppend(epoch uint64, request JournalRequest) (uint64, error) {
	if len(request.Reserved)+len(request.Dependency) > journalRefCapacity {
		return 0, ErrJournalRefused
	}
	refs := make([]AllocationRef, 0, len(request.Reserved)+len(request.Dependency))
	refs = append(refs, request.Reserved...)
	refs = append(refs, request.Dependency...)
	native, release, ok := nativeRefs(refs)
	if !ok {
		return 0, ErrJournalRefused
	}
	defer release()
	var index uint64
	err := m.withJournal(epoch, true, func(arena *C.struct_l3b_role_arena, domain *C.struct_l3b_writer_domain_v1) error {
		reservation := C.struct_l3b_mutation_request{
			operation:             C.uint64_t(request.Operation),
			publisher_incarnation: C.uint64_t(request.Publisher),
			epoch:                 C.uint64_t(request.Epoch),
			request_kind:          C.uint64_t(request.RequestKind),
			target_identity:       C.uint64_t(request.Target),
			predecessor:           nativeRef(request.Predecessor),
			candidate:             nativeRef(request.Candidate),
			refs:                  native,
			reserved_count:        C.uint32_t(len(request.Reserved)),
			dependency_count:      C.uint32_t(len(request.Dependency)),
		}
		if C.l3b_journal_append(arena, domain, &reservation) == nil {
			return ErrJournalRefused
		}
		index = uint64(C.l3b_journal_sequence(domain)) - 1

		return nil
	})
	if err != nil {
		return 0, err
	}

	return index, nil
}

// JournalSealManifest records the sealed manifest and publishes SEALED.
//
// The sealed candidate has to resolve before the phase moves: the record may not
// name an inventory that is not there.
func (m *InstanceParticipant) JournalSealManifest(
	epoch, index, operation uint64, manifest AllocationRef,
) error {
	sealed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, _ *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return bool(C.go_journal_seal(
			view, profile, blocks, C.uint64_t(epoch),
			incarnation, C.uint64_t(index),
			C.uint64_t(operation), C.uint64_t(manifest.Location),
			C.uint64_t(manifest.Identity),
		))
	})
	if !sealed {
		return ErrJournalRefused
	}

	return nil
}

// JournalAdoptD1 adopts the exact sealed D1 receipt of block 11.
//
// The receipt body is read from block 11 and compared against the record, the
// expected cohort and the sealed candidate; a mismatch leaves the phase at SEALED.
func (m *InstanceParticipant) JournalAdoptD1(epoch, index, operation uint64, adoption D1Adoption) error {
	request := C.struct_go_d1_request{
		incarnation:      0,
		index:            C.uint64_t(index),
		operation:        C.uint64_t(operation),
		receipt_index:    C.uint64_t(adoption.Index),
		receipt_location: C.uint64_t(adoption.Receipt.Location),
		receipt_identity: C.uint64_t(adoption.Receipt.Identity),
		cohort_location:  C.uint64_t(adoption.Cohort.Location),
		cohort_identity:  C.uint64_t(adoption.Cohort.Identity),
	}
	adopted := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		request.incarnation = incarnation

		return bool(C.go_journal_adopt_d1(
			view, profile, blocks, capacity, C.uint64_t(epoch), &request,
		))
	})
	if !adopted {
		return ErrJournalRefused
	}

	return nil
}

// SealD2Receipt seals the D2 receipt of one adopted operation.
//
// The receipt answers with the record's own predecessor, candidate and D1
// receipt, and with the checksum of the sealed candidate, so it cannot describe
// another composition. It is written after D1 is adopted and before the single
// compare/exchange, and the accepted token is the result this publisher will
// answer with.
func (m *InstanceParticipant) SealD2Receipt(
	epoch, index, operation uint64, cell ReceiptCell, accepted MutationToken,
) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}

	return m.withJournal(epoch, false, func(
		arena *C.struct_l3b_role_arena,
		domain *C.struct_l3b_writer_domain_v1,
	) error {
		if state.block11.MutationSlots == 0 || state.block11.EpochRecoveries == 0 {
			return ErrJournalUnbound
		}
		capacity := nativeBlock11Capacity(state.block11)
		var pins runtime.Pinner
		pins.Pin(&capacity)
		defer pins.Unpin()
		if C.go_d2_seal(
			&state.view,
			&state.profile.native,
			&state.profile.blocks[0],
			&capacity,
			C.uint64_t(epoch),
			C.uint64_t(state.incarnation),
			C.uint64_t(index),
			C.uint64_t(operation),
			C.uint64_t(cell.Location),
			C.uint64_t(cell.Identity),
			C.uint64_t(accepted.Epoch),
			C.uint64_t(accepted.Identity),
		) == 0 {
			return ErrJournalRefused
		}

		return nil
	})
}

// ProveRequestAdmission proves the admission carries the values inside the exact
// request bytes of one sealed request kind.
//
// The decoder is fixed HERE and chosen by the sealed kind of the operation, so the
// accepting side reads the name and the permit itself instead of trusting a function
// the caller supplied. The bytes are the same ones whose digest the acceptance has
// just compared with the manifest, so a value that is not in this request cannot be
// admitted.
func ProveRequestAdmission(
	kind uint64, normalized []byte, admission PermitAdmission,
) error {
	var name string
	var permit []byte
	switch kind {
	case PublisherV2RequestKindCreateService:
		var request l3bpb.CreateServiceRequest
		if err := proto.Unmarshal(normalized, &request); err != nil {
			return fmt.Errorf("re-read the service create request: %w", err)
		}
		name, permit = request.GetName(), request.GetPermit()
	case PublisherV2RequestKindCreateVirtualService:
		var request l3bpb.CreateVirtualServiceRequest
		if err := proto.Unmarshal(normalized, &request); err != nil {
			return fmt.Errorf("re-read the virtual service create request: %w", err)
		}
		name, permit = request.GetVs().GetName(), request.GetPermit()
	case PublisherV2RequestKindCreateModuleConfig:
		var request l3bpb.CreateModuleConfigRequest
		if err := proto.Unmarshal(normalized, &request); err != nil {
			return fmt.Errorf("re-read the module config create request: %w", err)
		}
		name, permit = request.GetConfig().GetName(), request.GetPermit()
	default:
		// No other sealed kind carries a permit, so nothing can be admitted here.
		return ErrJournalRefused
	}
	if admission.Name == "" || name != admission.Name ||
		len(permit) != len(admission.Token) || !bytes.Equal(permit, admission.Token) {
		return ErrJournalRefused
	}

	return nil
}

// PermitAdmission is the create permit that has to be live at the acceptance.
//
// A create always passes one: the permit is the admission of the request, and an
// acceptance without it would publish a create nobody permitted. The check runs
// inside the acceptance, on the last protected boundary before the single CAS, and
// answers the same predicate a consumption would; it does not consume, because the
// accepted transition is what makes the grant stale for the next create of the same
// name and kind.
type PermitAdmission struct {
	Instance uint64
	Kind     uint64
	Name     string
	Token    []byte
	// AbsenceStart and AbsenceEnd are the interval of the exact pair this grant was
	// issued for. The acceptance proves the pair is still absent from the predecessor
	// it replaces; the interval is not compared with the root, so a create of another
	// name does not weaken this grant.
	AbsenceStart uint64
	AbsenceEnd   uint64
}

// JournalAcceptMutation publishes the exact candidate through the single root
// compare/exchange and records the accepted result before the phase.
//
// The entry carries the normalized request itself instead of trusting an earlier
// check, and everything it proves runs under one continuous protection of this
// operation: the record, the manifest bytes, the adopted D1 receipt and the
// compare/exchange are read and used inside the same held lock. That protection
// is not the writer allowance and does not replace it: the admission of the
// writer domain is checked by the compare/exchange entry itself, so a closed
// admission refuses a new acceptance even when every link holds, and settlement
// is not an acceptance. A record that never reached D1 cannot reach the CAS from
// here either, and a manifest of another cohort, bytes the adopted D1 did not
// seal, or another request digest are refused before the exchange.
func (m *InstanceParticipant) JournalAcceptMutation(
	epoch, index, operation uint64, normalizedRequest []byte, result MutationToken,
	admission *PermitAdmission,
) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}
	status := 0
	var violation error
	// The exact expected body and link of a ModuleConfig create, derived from
	// the normalized request inside the protected section below.
	var moduleExport []byte
	var moduleLinkName []byte
	var moduleLinkIncarnation uint64
	moduleEffect := false
	err := m.withJournal(epoch, false, func(
		arena *C.struct_l3b_role_arena,
		domain *C.struct_l3b_writer_domain_v1,
	) error {
		if state.block11.MutationSlots == 0 || state.block11.EpochRecoveries == 0 {
			return ErrJournalUnbound
		}
		record, err := journalRecordLocked(arena, domain, index)
		if err != nil {
			return err
		}
		observed := journalRecordView(record)
		if observed.Operation != operation ||
			observed.Phase < JournalD1Adopted {
			violation = ErrJournalRefused

			return nil
		}
		view := &state.view
		profile := &state.profile.native
		blocks := &state.profile.blocks[0]
		capacity := nativeBlock11Capacity(state.block11)
		var pins runtime.Pinner
		pins.Pin(&capacity)
		defer pins.Unpin()
		payload, err := manifestPayloadLocked(
			view, profile, blocks, &capacity, observed, index,
		)
		if err != nil {
			violation = err

			return nil
		}
		manifest, err := ParseOperationManifest(payload)
		if err != nil {
			violation = err

			return nil
		}
		if err := manifestMatchesRecord(manifest, observed); err != nil {
			violation = err

			return nil
		}
		if manifest.RequestDigest != RequestDigest(normalizedRequest) {
			violation = ErrManifestRequest

			return nil
		}
		// Whether an admission is required is decided by the SEALED request kind of
		// this operation, not by the caller's choice: a create is admitted only with
		// its permit, and an update passes none.
		permitRequired := manifest.RequestKind == PublisherV2RequestKindCreateService ||
			manifest.RequestKind == PublisherV2RequestKindCreateVirtualService ||
			manifest.RequestKind == PublisherV2RequestKindCreateModuleConfig
		if permitRequired != (admission != nil) {
			violation = ErrJournalRefused

			return nil
		}
		if permitRequired {
			// The admission is proved from the request bytes themselves, here, inside
			// the protected section: the values the caller passed are not taken on
			// trust, they are read back out of the bytes whose digest this acceptance
			// has just compared with the manifest.
			if err := ProveRequestAdmission(
				manifest.RequestKind, normalizedRequest, *admission,
			); err != nil {
				violation = err

				return nil
			}
			// The permit kind is the catalogue kind of the sealed request kind, so an
			// admission for a virtual service cannot be spent on a service create or
			// the other way round.
			expectedKind := uint64(PermitKindService)
			if manifest.RequestKind == PublisherV2RequestKindCreateVirtualService {
				expectedKind = uint64(PermitKindVirtualService)
			}
			if manifest.RequestKind == PublisherV2RequestKindCreateModuleConfig {
				expectedKind = uint64(PermitKindModuleConfig)
			}
			if admission.Kind != expectedKind {
				violation = ErrJournalRefused

				return nil
			}
			if manifest.RequestKind == PublisherV2RequestKindCreateModuleConfig {
				// The permit effect is sealed from the request's own bytes:
				// the expected body and link are decoded here, after the
				// digest was compared with the manifest, and never taken from
				// the admission or a caller's stage output.
				var request l3bpb.CreateModuleConfigRequest
				if err := proto.Unmarshal(normalizedRequest, &request); err != nil {
					violation = fmt.Errorf(
						"re-read the module config create request: %w", err,
					)

					return nil
				}
				// The sealed request runs the same envelope validator the
				// direct create ran: unknown outer fields are a refusal here
				// too, not bytes the digest covers and the effect ignores.
				if err := request.Validate(); err != nil {
					violation = ErrJournalRefused

					return nil
				}
				members := request.GetConfig().GetBindings().GetMembers()
				if len(members) != 1 ||
					len(members[0].GetIncarnation()) != 8 ||
					binary.BigEndian.Uint64(members[0].GetIncarnation()) == 0 ||
					len(members[0].GetName()) == 0 ||
					len(members[0].GetName()) > 79 {
					violation = ErrJournalRefused

					return nil
				}
				export, err := l3bpb.EncodeModuleConfigExport(request.GetConfig())
				if err != nil || len(export) == 0 {
					violation = ErrJournalRefused

					return nil
				}
				moduleExport = export
				moduleLinkName = []byte(members[0].GetName())
				moduleLinkIncarnation = binary.BigEndian.Uint64(
					members[0].GetIncarnation(),
				)
				moduleEffect = true
			}
		}
		var cohortLocation, cohortIdentity C.uint64_t
		if !bool(C.go_working_cohort_ref(
			view, profile, blocks, C.uint64_t(epoch),
			&cohortLocation, &cohortIdentity,
		)) {
			violation = ErrCohortUnproven

			return nil
		}
		if manifest.Cohort != (AllocationRef{
			Location: uint64(cohortLocation), Identity: uint64(cohortIdentity),
		}) {
			violation = ErrCohortUnproven

			return nil
		}
		var sealed [32]byte
		if C.go_d1_manifest_digest(
			view, profile, blocks, &capacity,
			C.uint64_t(observed.D1Receipt.Location),
			C.uint64_t(observed.D1Receipt.Identity),
			(*C.uint8_t)(unsafe.Pointer(&sealed[0])),
		) == 0 {
			violation = ErrJournalRefused

			return nil
		}
		if sealed != OperationManifestDigest(payload) {
			violation = ErrManifestDigest

			return nil
		}
		// The admission travels with the acceptance itself, so the permit is decided
		// at the CAS boundary and not before it. The buffers are pinned for the call:
		// pinning the view and the profile covers neither the name nor the token.
		var permitName []byte
		var permitToken []byte
		var permitPins runtime.Pinner
		var permitNamePtr *C.char
		var permitTokenPtr *C.uint8_t
		var permitKind, permitInstance, permitStart, permitEnd C.uint64_t
		if admission != nil {
			permitName = []byte(admission.Name)
			permitToken = admission.Token
			if len(permitName) == 0 || len(permitToken) == 0 {
				violation = ErrJournalRefused

				return nil
			}
			permitKind = C.uint64_t(admission.Kind)
			permitInstance = C.uint64_t(admission.Instance)
			permitStart = C.uint64_t(admission.AbsenceStart)
			permitEnd = C.uint64_t(admission.AbsenceEnd)
			permitPins.Pin(&permitName[0])
			permitPins.Pin(&permitToken[0])
			permitNamePtr = (*C.char)(unsafe.Pointer(&permitName[0]))
			permitTokenPtr = (*C.uint8_t)(unsafe.Pointer(&permitToken[0]))
		}
		// The module-config proof buffers are pinned with the permit's: the
		// effect is only derived when an admission exists to carry it.
		defer permitPins.Unpin()
		permitRequirement := C.uint64_t(0)
		if permitRequired {
			permitRequirement = C.uint64_t(1)
		}
		var moduleEffectFlag C.uint64_t
		var moduleExportPtr *C.uint8_t
		var moduleLinkNamePtr *C.char
		var moduleLinkBytes C.uint64_t
		if moduleEffect {
			moduleEffectFlag = C.uint64_t(1)
			moduleLinkBytes = C.uint64_t(len(moduleLinkName))
			permitPins.Pin(&moduleExport[0])
			permitPins.Pin(&moduleLinkName[0])
			moduleExportPtr = (*C.uint8_t)(unsafe.Pointer(&moduleExport[0]))
			moduleLinkNamePtr = (*C.char)(unsafe.Pointer(&moduleLinkName[0]))
		}
		status = int(C.go_journal_accept(
			view,
			profile,
			blocks,
			&capacity,
			state.slot,
			C.uint64_t(epoch),
			C.uint64_t(state.incarnation),
			C.uint64_t(index),
			C.uint64_t(operation),
			C.uint64_t(result.Epoch),
			C.uint64_t(result.Identity),
			permitRequirement,
			permitKind,
			permitInstance,
			permitNamePtr,
			C.uint64_t(len(permitName)),
			permitTokenPtr,
			C.uint64_t(len(permitToken)),
			permitStart,
			permitEnd,
			moduleEffectFlag,
			moduleExportPtr,
			C.uint64_t(len(moduleExport)),
			moduleLinkNamePtr,
			moduleLinkBytes,
			C.uint64_t(moduleLinkIncarnation),
		))

		return nil
	})
	if err != nil {
		return err
	}
	if violation != nil {
		return violation
	}
	switch status {
	case 1:
		return nil
	case 2:
		return ErrJournalUnavailable
	default:
		return ErrJournalRefused
	}
}

// JournalRecordCPDrop records the exact operation's CP drop after the accepted
// result was copied and every preparation pointer released.
//
// The receipt is read from block 11 and has to be the sealed NORMAL_DROP of this
// operation; a reference pair alone is not the class.
func (m *InstanceParticipant) JournalRecordCPDrop(
	epoch, index, operation uint64, drop CPDrop,
) error {
	status := 0
	recorded := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		status = int(C.go_journal_cp_drop(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index),
			C.uint64_t(operation), C.uint64_t(drop.Index),
			C.uint64_t(drop.Receipt.Location),
			C.uint64_t(drop.Receipt.Identity),
		))

		return true
	})
	if !recorded {
		return ErrJournalUnbound
	}
	switch status {
	case 1:
		return nil
	case 2:
		return ErrJournalUnavailable
	default:
		return ErrJournalRefused
	}
}

// dropAcceptedLocked seals the normal drop of every accepted operation.
//
// The caller holds the participant lock and has already closed the admission
// word, so the slot, the incarnation and the epoch still identify the writer the
// journal belongs to. The drop is written into the journal and its outcome
// receipt before the caller leaves the slot.
func (m *InstanceParticipant) dropAcceptedLocked(epoch uint64) error {
	state := m.state
	if state == nil || state.slot == nil || state.profile == nil ||
		state.slotIndex != uint32(PublisherV2ControlplaneSlot) ||
		state.incarnation == 0 {
		return ErrJournalUnbound
	}
	// An empty journal needs no capacity: the C side settles it before the
	// block-11 layout is resolved, so an idle stop does not depend on a pinned
	// receipts capacity.
	capacity := nativeBlock11Capacity(state.block11)
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	pins.Pin(&capacity)
	defer pins.Unpin()
	// A plan that stopped before its journal slot exists left cells at the next
	// index. Nothing can name them, and the drop walk below never sees them, so
	// an idle stop would report a clean close while the closure still reads an
	// unfinished reservation. Releasing them here keeps the stop answer true;
	// a cell the cancel cannot prove makes the stop unavailable instead.
	next := uint64(C.go_journal_next_index(
		&state.view, &state.profile.native, &state.profile.blocks[0],
	))
	if next < uint64(state.block11.MutationSlots) &&
		m.cancelObjectAppendsLocked(state, epoch, next, 0, nil) != nil {
		return ErrJournalUnavailable
	}
	switch int(C.go_journal_drop_all(
		&state.view,
		&state.profile.native,
		&state.profile.blocks[0],
		&capacity,
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
	)) {
	case 1:
	case 2:
		return ErrJournalUnavailable
	default:
		return ErrJournalRefused
	}
	if !bool(C.go_journal_cp_dropped_read(
		&state.view,
		&state.profile.native,
		&state.profile.blocks[0],
		&capacity,
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
	)) {
		return ErrJournalUnavailable
	}

	return nil
}

// JournalCPDropped reports whether every operation the control plane appended
// settled as an exact normal drop, reading the owner's mapping after the process
// exited.
//
// An orderly stop is not inferred from the exit status or the phase alone: the
// sealed D2 of each slot has to bind its predecessor, candidate and D1 to the
// record, and the outcome receipt has to name the record's own cell as a
// NORMAL_DROP of the same operation, token and incarnation.
func (m *InstanceOwner) JournalCPDropped(
	profile *InstanceProfile, capacity Block11Capacity, epoch uint64,
) bool {
	if m.state == nil || m.state.file == nil || profile == nil ||
		epoch == 0 || len(m.state.incarnations) <= PublisherV2ControlplaneSlot {
		return false
	}
	assigned := uint64(m.state.incarnations[PublisherV2ControlplaneSlot])
	if assigned == 0 || len(profile.blocks) == 0 {
		return false
	}
	native := nativeBlock11Capacity(capacity)
	var pins runtime.Pinner
	pins.Pin(&m.state.native.view)
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	pins.Pin(&native)
	defer pins.Unpin()

	return bool(C.go_journal_cp_dropped_read(
		&m.state.native.view,
		&profile.native,
		&profile.blocks[0],
		&native,
		C.uint64_t(epoch),
		C.uint64_t(assigned),
	))
}

// JournalD2Result is the original result sealed in block 11 before the root
// compare/exchange.
type JournalD2Result struct {
	Epoch       uint64
	Identity    uint64
	Incarnation uint64
}

// JournalResolveD2 resolves the sealed D2 of an accepted operation.
//
// The address is the journal slot index, bounded by the block-11 capacity, and
// the link is the exact D1 the record adopted. The returned token and
// incarnation are the bytes D2 carries; a D2 that names another operation or
// another D1 is unavailable rather than silently re-derived.
func (m *InstanceParticipant) JournalResolveD2(
	epoch, index, operation uint64,
) (JournalD2Result, error) {
	var out JournalD2Result
	var native C.struct_go_d2_result
	status := 0
	resolved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		status = int(C.go_journal_d2(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index),
			C.uint64_t(operation), &native,
		))

		return true
	})
	if !resolved {
		return out, ErrJournalUnbound
	}
	switch status {
	case 1:
		out = JournalD2Result{
			Epoch:       uint64(native.epoch),
			Identity:    uint64(native.identity),
			Incarnation: uint64(native.incarnation),
		}
		return out, nil
	case 2:
		return out, ErrJournalUnavailable
	default:
		return out, ErrJournalRefused
	}
}

// JournalRecord reads one slot under the participant lock.
func (m *InstanceParticipant) JournalRecord(epoch, index uint64) (JournalRecord, error) {
	var out JournalRecord
	err := m.withJournal(epoch, false, func(arena *C.struct_l3b_role_arena, domain *C.struct_l3b_writer_domain_v1) error {
		record, err := journalRecordLocked(arena, domain, index)
		if err != nil {
			return err
		}
		out = journalRecordView(record)

		return nil
	})

	return out, err
}

// journalRecordView is the Go view of one record resolved under the held lock.
func journalRecordView(record *C.struct_l3b_mutation_v1) JournalRecord {
	return JournalRecord{
		Operation:      uint64(record.record.operation),
		Phase:          uint64(C.l3b_mutation_state(record)),
		Publisher:      uint64(record.publisher_incarnation),
		Epoch:          uint64(record.epoch),
		RequestKind:    uint64(record.request_kind),
		Target:         uint64(record.target_identity),
		Predecessor:    allocationRef(record.predecessor),
		Candidate:      allocationRef(record.candidate),
		Manifest:       allocationRef(record.manifest),
		D1Receipt:      allocationRef(record.d1_receipt),
		Accepted:       MutationToken{Epoch: uint64(record.accepted.epoch), Identity: uint64(record.accepted.identity)},
		OutcomeReceipt: allocationRef(record.outcome_receipt),
		Reserved:       allocationRefs(&record.refs[0], uint64(record.reserved_count)),
		Dependency: allocationRefs(
			(*C.struct_l3b_allocation_ref)(unsafe.Add(
				unsafe.Pointer(&record.refs[0]),
				uintptr(record.reserved_count)*uintptr(C.sizeof_struct_l3b_allocation_ref),
			)),
			uint64(record.dependency_count),
		),
	}
}

// The three refusals the pre-CAS manifest check distinguishes.
//
// They are separate values because they mean different things: the composition
// does not match the record, the request digest does not match the normalized
// request, or the manifest digest is not the one D1 carries. Reporting one for
// another would hide which link broke.
var (
	// ErrManifestComposition means the manifest in the cell does not describe
	// this journal record.
	ErrManifestComposition = errors.New("l3b manifest: composition does not match the record")
	// ErrManifestRequest means the digest of the normalized request is not the
	// one the manifest carries.
	ErrManifestRequest = errors.New("l3b manifest: request digest does not match the normalized request")
	// ErrManifestDigest means the manifest bytes are not the ones D1 sealed.
	ErrManifestDigest = errors.New("l3b manifest: digest does not match the sealed D1 receipt")
	// ErrD1Foreign means the caller named a D1 receipt that is not the one this
	// journal record adopted. It is separate from the digest check: a foreign
	// pair says the wrong receipt was named, not that the bytes disagree.
	ErrD1Foreign = errors.New("l3b manifest: named D1 receipt is not the adopted one")
	// ErrCohortUnproven means the cohort is not the working roster of this
	// launch, so D1 cannot name it.
	ErrCohortUnproven = errors.New("l3b manifest: cohort is not the working roster")
)

// ClaimManifestCell claims the manifest cell of one reserved journal slot.
//
// The cell is exactly the one the slot owns, and the returned pair is what the
// record will carry. A cell is claimed once.
func (m *InstanceParticipant) ClaimManifestCell(
	epoch, index, operation uint64,
) (ReceiptCell, error) {
	var cell ReceiptCell
	var identity, location C.uint64_t
	claimed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return bool(C.go_manifest_claim(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			&identity, &location,
		))
	})
	if !claimed {
		return cell, ErrJournalRefused
	}
	cell.Identity = uint64(identity)
	cell.Location = uint64(location)

	return cell, nil
}

// SealOperationManifest writes the canonical manifest into its claimed cell and
// publishes SEALED.
//
// An exact repeat of the same bytes writes nothing and spends no identity; it
// only publishes the phase if an earlier attempt stopped before that.
func (m *InstanceParticipant) SealOperationManifest(
	epoch, index, operation uint64, cell ReceiptCell, manifest OperationManifest,
) error {
	payload, err := EncodeOperationManifest(manifest)
	if err != nil {
		return err
	}
	if len(payload) == 0 || len(payload) > OperationManifestMaxBytes {
		return ErrJournalRefused
	}
	sealed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_manifest_seal(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(cell.Location), C.uint64_t(cell.Identity),
			(*C.uint8_t)(unsafe.Pointer(&payload[0])),
			C.uint64_t(len(payload)),
		) != 0
	})
	if !sealed {
		return ErrJournalRefused
	}

	return nil
}

// ResolveOperationManifest returns the manifest of one slot, proved against the
// record it belongs to.
//
// The cell is addressed by the slot index and by the exact pair the record
// carries, so a manifest of another slot, another occupant or another operation
// is refused instead of read. The composition is compared here with the fields
// the record actually has; the cohort is not one of them and is resolved against
// the protected assignment instead.
func (m *InstanceParticipant) ResolveOperationManifest(
	epoch, index uint64,
) (OperationManifest, error) {
	payload, record, err := m.resolveOperationManifestPayload(epoch, index)
	if err != nil {
		return OperationManifest{}, err
	}
	manifest, err := ParseOperationManifest(payload)
	if err != nil {
		return OperationManifest{}, err
	}
	if err := manifestMatchesRecord(manifest, record); err != nil {
		return OperationManifest{}, err
	}

	return manifest, nil
}

// resolveOperationManifestPayload reads the exact bytes of one slot's manifest
// and the record they belong to.
//
// The digest is always computed over these bytes, never over a re-encoding, so
// the value compared with D1 is the value the cell holds.
func (m *InstanceParticipant) resolveOperationManifestPayload(
	epoch, index uint64,
) ([]byte, JournalRecord, error) {
	record, err := m.JournalRecord(epoch, index)
	if err != nil {
		return nil, JournalRecord{}, err
	}
	var payload []byte
	resolved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		var locked error
		payload, locked = manifestPayloadLocked(
			view, profile, blocks, capacity, record, index,
		)

		return locked == nil
	})
	if !resolved {
		return nil, JournalRecord{}, ErrJournalRefused
	}

	return payload, record, nil
}

// manifestPayloadLocked resolves the exact bytes of the manifest one record
// names, with the mapping already addressed by the caller.
func manifestPayloadLocked(
	view *C.struct_l3b_instance_view,
	profile *C.struct_l3b_instance_profile,
	blocks *C.struct_l3b_layout_extent,
	capacity *C.struct_l3b_block11_capacity,
	record JournalRecord,
	index uint64,
) ([]byte, error) {
	if record.Manifest.Location == 0 || record.Manifest.Identity == 0 {
		return nil, ErrJournalRefused
	}
	payload := make([]byte, OperationManifestMaxBytes)
	var size C.uint64_t
	if C.go_manifest_resolve(
		view, profile, blocks, capacity, C.uint64_t(index),
		C.uint64_t(record.Manifest.Location),
		C.uint64_t(record.Manifest.Identity),
		(*C.uint8_t)(unsafe.Pointer(&payload[0])),
		C.uint64_t(len(payload)), &size,
	) == 0 {
		return nil, ErrJournalRefused
	}

	return payload[:int(size)], nil
}

// VerifyOperationManifestBeforeCAS proves both links the single compare/exchange
// depends on.
//
// The request digest is recomputed from the normalized value the caller holds and
// compared with the manifest field; the digest of the whole manifest is compared
// with the one the sealed D1 receipt carries. Neither comparison substitutes for
// the other: the first binds the request, the second binds the bytes.
func (m *InstanceParticipant) VerifyOperationManifestBeforeCAS(
	epoch, index uint64, normalizedRequest []byte, d1 AllocationRef,
) error {
	payload, record, err := m.resolveOperationManifestPayload(epoch, index)
	if err != nil {
		return err
	}
	// The protected section runs on the adopted state only, and the receipt it
	// compares with is the one this record adopted. A caller-named pair is a
	// separate refusal, checked before the bytes, so the two failures cannot be
	// confused.
	if record.Phase != JournalD1Adopted {
		return ErrJournalRefused
	}
	if record.D1Receipt != d1 {
		return ErrD1Foreign
	}
	manifest, err := ParseOperationManifest(payload)
	if err != nil {
		return err
	}
	if err := manifestMatchesRecord(manifest, record); err != nil {
		return err
	}
	want := RequestDigest(normalizedRequest)
	if manifest.RequestDigest != want {
		return ErrManifestRequest
	}

	// The cohort is the working roster and the digest is the adopted receipt's;
	// neither the manifest field nor the argument is trusted on its own.
	return m.proveManifestBinding(epoch, payload, record, manifest)
}

// proveManifestBinding proves the two links the acceptance depends on.
//
// The cohort is resolved from the working roster, never from the manifest or
// from an argument, and the manifest has to name exactly that pair. The digest
// is then read from the D1 receipt this record adopted and compared with the
// exact bytes of the manifest. A manifest whose cohort differs, or whose bytes
// are not the sealed ones, cannot back an acceptance even when a caller passes
// the right pair by hand.
func (m *InstanceParticipant) proveManifestBinding(
	epoch uint64, payload []byte, record JournalRecord, manifest OperationManifest,
) error {
	cohort, err := m.WorkingCohort(epoch)
	if err != nil {
		return err
	}
	if manifest.Cohort != cohort {
		return ErrCohortUnproven
	}
	sealedRef := record.D1Receipt
	var sealed [32]byte
	read := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_d1_manifest_digest(
			view, profile, blocks, capacity,
			C.uint64_t(sealedRef.Location), C.uint64_t(sealedRef.Identity),
			(*C.uint8_t)(unsafe.Pointer(&sealed[0])),
		) != 0
	})
	if !read {
		return ErrJournalRefused
	}
	if sealed != OperationManifestDigest(payload) {
		return ErrManifestDigest
	}

	return nil
}

// WorkingCohort returns this launch's working roster reference.
//
// The cohort is the dataplane's block-7 roster: proved to be the permanent claim
// of the dataplane slot, to name this epoch and incarnation, and to declare
// exactly the composition the protected profile sized the block for. A record or
// a pair supplied by a caller is never the cohort.
func (m *InstanceParticipant) WorkingCohort(epoch uint64) (AllocationRef, error) {
	var ref AllocationRef
	var location, identity C.uint64_t
	resolved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return bool(C.go_working_cohort_ref(
			view, profile, blocks, C.uint64_t(epoch),
			&location, &identity,
		))
	})
	if !resolved {
		return ref, ErrCohortUnproven
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

// SealD1Receipt seals the D1 receipt of one operation over the manifest the cell
// already holds.
//
// This is the publisher's own step: the digest is the one computed from the
// manifest bytes, and the receipt is written into the exact cell of this slot.
func (m *InstanceParticipant) SealD1Receipt(
	epoch, index, operation uint64, cell ReceiptCell,
	cohort, candidate AllocationRef, digest [32]byte,
	reservedRecords, recordBytes uint32,
) error {
	// The receipt may only seal the digest of the manifest this slot actually
	// holds; a digest from anywhere else would bind D1 to bytes nobody wrote.
	payload, _, err := m.resolveOperationManifestPayload(epoch, index)
	if err != nil {
		return err
	}
	if OperationManifestDigest(payload) != digest {
		return ErrManifestDigest
	}
	// The digest binds the bytes, but the bytes name their own cohort. A
	// receipt sealed over a manifest that names another composition would bind
	// D1 to a cohort the roster never proved, so the manifest field has to be
	// the same exact pair as the argument the mapping then proves.
	manifest, err := ParseOperationManifest(payload)
	if err != nil {
		return err
	}
	if manifest.Cohort != cohort {
		return ErrCohortUnproven
	}
	cohortProven := false
	sealed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		// The cohort is resolved here, from the working roster, and the caller's
		// pair has to be that one: D1 is never sealed over a composition nobody
		// proved.
		var rosterLocation, rosterIdentity C.uint64_t
		if !bool(C.go_working_cohort_ref(
			view, profile, blocks, C.uint64_t(epoch),
			&rosterLocation, &rosterIdentity,
		)) ||
			uint64(rosterLocation) != cohort.Location ||
			uint64(rosterIdentity) != cohort.Identity {
			return false
		}
		cohortProven = true

		return C.go_d1_seal(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(cell.Location), C.uint64_t(cell.Identity),
			C.uint64_t(cohort.Location), C.uint64_t(cohort.Identity),
			C.uint64_t(candidate.Location), C.uint64_t(candidate.Identity),
			(*C.uint8_t)(unsafe.Pointer(&digest[0])),
			C.uint32_t(reservedRecords), C.uint32_t(recordBytes),
		) != 0
	})
	if !cohortProven {
		return ErrCohortUnproven
	}
	if !sealed {
		return ErrJournalRefused
	}

	return nil
}

// manifestMatchesRecord compares the manifest with the fields the journal record
// carries.
//
// The cohort is deliberately absent: the record has no such field, so it is
// resolved against the protected assignment and then against the sealed D1, not
// against this record.
func manifestMatchesRecord(
	manifest OperationManifest, record JournalRecord,
) error {
	refs := make([]AllocationRef, 0, len(record.Reserved)+len(record.Dependency))
	refs = append(refs, record.Reserved...)
	refs = append(refs, record.Dependency...)
	entries := make([]AllocationRef, 0, len(manifest.Reserved)+len(manifest.Dependency))
	entries = append(entries, manifest.Reserved...)
	entries = append(entries, manifest.Dependency...)
	if manifest.Operation != record.Operation ||
		manifest.Epoch != record.Epoch ||
		manifest.Publisher != record.Publisher ||
		manifest.RequestKind != record.RequestKind ||
		manifest.Target != record.Target ||
		manifest.Predecessor != record.Predecessor ||
		manifest.Candidate != record.Candidate ||
		len(manifest.Reserved) != len(record.Reserved) ||
		len(manifest.Dependency) != len(record.Dependency) ||
		len(entries) != len(refs) {
		return ErrManifestComposition
	}
	for index := range refs {
		if entries[index] != refs[index] {
			return ErrManifestComposition
		}
	}

	return nil
}
