package authority

/*
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include "objects/l3b/api/l3b_instance_profile.h"
#include "objects/l3b/api/l3b_module_config_v2.h"
#include "objects/l3b/api/l3b_object_records.h"
#include "objects/l3b/api/l3b_publisher_v2_ready.h"
#include "objects/l3b/api/l3b_service_policy.h"
#include "objects/l3b/api/l3b_receipts.h"
#include "objects/l3b/api/l3b_session_front_v2.h"
#include "modules/l3b/internal/authority/writer_domain.h"

// go_object_open_intent is called above its definition: declare it here.
static struct l3b_journal_intent_v1 *
go_object_open_intent(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	uint64_t area,
	const struct l3b_role_arena *arena,
	uint64_t *planned_start
);

// The same two guards the journal uses, repeated here because a C preamble is
// file-local and the object arenas must not depend on the journal's translation
// unit.
static bool
go_object_slot_held(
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
	       __atomic_load_n(&view->slots[slot].held_epoch, __ATOMIC_SEQ_CST) ==
		       epoch;
}

static bool
go_object_gate_open(const struct l3b_instance_view *view, uint64_t epoch) {
	return view != NULL && view->layout != NULL && epoch != 0 &&
	       l3b_gate_open_epoch(&view->authority->gate) == epoch;
}

// The writer word has to admit and the gate has to be open under the caller's
// lock: an object record is a normal write of this publisher, not a bootstrap.
static bool
go_object_writer_ready(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation
) {
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view,
		profile,
		blocks,
		L3B_WRITER_DOMAIN_BLOCK,
		L3B_WRITER_ARENA_ROLE,
		L3B_WRITER_ARENA_FORMAT
	);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);

	return domain != NULL && domain->epoch == epoch &&
	       domain->owner_incarnation == incarnation &&
	       l3b_writer_admitted(domain) && go_object_gate_open(view, epoch);
}

// Check that an aligned record still fits without moving the cursor.
//
// The identity is spent only after this answers yes, so a record that does not
// fit leaves the arena and the high-water mark exactly as they were.
static bool
go_object_room(const struct l3b_role_arena *arena, uint64_t bytes) {
	const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
	if (arena == NULL || bytes == 0 || bytes % alignment != 0) {
		return false;
	}
	const uint64_t current =
		__atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (current < sizeof(struct l3b_role_arena) || current > arena->bytes) {
		return false;
	}
	const uint64_t offset =
		(current + alignment - 1) / alignment * alignment;

	return offset <= arena->bytes && bytes <= arena->bytes - offset;
}

// Claim the role arena of one object block.
//
// The claim cell equals the block number, the claim comes from free, and the
// arena is sealed with exactly the reserved identity: the same path the
// accepted snapshot and the writer domain take, for blocks 3 and 4.
static int
go_object_arena_claim(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	size_t block,
	uint32_t role,
	uint64_t format
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 || incarnation == 0 ||
	    slot >= view->slot_count || slot != L3B_GUEST_CONTROLPLANE_SLOT ||
	    (block != L3B_SERVICE_BLOCK && block != L3B_VS_BLOCK &&
	     block != L3B_VS_PAYLOAD_BLOCK &&
	     block != L3B_MODULE_CONFIG_BLOCK &&
	     block != L3B_SESSION_FRONT_BLOCK &&
	     block != L3B_SERVICE_POLICY_BLOCK &&
	     block != L3B_POLICY_COUNTERS_BLOCK) ||
	    block >= profile->blocks || role == 0 || format == 0 ||
	    !go_object_slot_held(view, slot, epoch, incarnation) ||
	    !go_object_gate_open(view, epoch) ||
	    !l3b_instance_profile_has_pool(profile)) {
		return 0;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return 0;
	}
	const struct l3b_pool_block *extent = &pool.blocks[block];
	if (extent->storage.bytes > UINT32_MAX ||
	    extent->storage.bytes < sizeof(struct l3b_role_arena) ||
	    __atomic_load_n(&extent->claim, __ATOMIC_SEQ_CST) != 0) {
		return 0;
	}
	const uint64_t locator =
		l3b_instance_claim_location(profile, slot, block);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL || claim->allocation.location != 0 ||
	    claim->allocation.identity != 0 || claim->participant != 0 ||
	    claim->operation != 0) {
		return 0;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 2
	);
	if (identity == 0) {
		return 0;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.slot = slot,
		.cell = block,
		.block = block,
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
		    arena, claim, role, format, extent->storage.bytes
	    )) {
		return 0;
	}

	return 1;
}

// Append one sealed virtual service record and answer its reference.
//
// The body is built and proved in a private buffer first, with a placeholder
// identity, so a refused composition spends no identity and moves no cursor.
// Only then is the room proved, the identity spent, the cell zeroed and the
// record written there by the same C writer that owns the layout.
static int
go_vs_record_append(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	const struct l3b_vs_record_fields *fields,
	const char *name,
	uint64_t name_bytes,
	uint64_t expected_start,
	uint64_t expected_end,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || fields == NULL || name == NULL ||
	    name_bytes == 0 || location == NULL ||
	    identity == NULL || epoch == 0 || incarnation == 0 ||
	    operation == 0 ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_writer_ready(view, profile, blocks, epoch, incarnation)) {
		return 0;
	}
	const uint64_t bytes = sizeof(struct l3b_vs_record_v1);
	struct l3b_vs_record_v1 *probe = malloc(bytes);
	if (probe == NULL) {
		return 0;
	}
	// The writer requires a blank record: the probe is a fresh allocation, so
	// it is cleared before the state word is read.
	memset(probe, 0, bytes);
	// The name is a separate argument, never a pointer stored in the structure:
	// what crosses into C here is values and one buffer the call itself owns.
	struct l3b_vs_record_fields written = *fields;
	written.allocation = 1;
	written.operation = operation;
	written.name = name;
	written.name_bytes = name_bytes;
	if (!l3b_vs_record_write(probe, &written) ||
	    !l3b_vs_record_valid(probe)) {
		free(probe);
		return 0;
	}
	free(probe);
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view, profile, blocks, L3B_VS_BLOCK, L3B_VS_ROLE,
		L3B_VS_ARENA_FORMAT
	);
	if (arena == NULL || !go_object_room(arena, bytes)) {
		return 0;
	}
	uint64_t planned_start = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(
		view, profile, blocks, capacity, epoch, incarnation, index,
		operation, reference, L3B_VS_BLOCK, arena, &planned_start
	);
	if (intent == NULL) {
		return 0;
	}
	// Both ends of the reservation come from the plan, and the check runs BEFORE
	// the arena advances: the record is only written where the plan proved room for
	// exactly these bytes. A length this call computed on its own would only prove
	// itself, so it is compared with the end the plan reported.
	if (expected_start != planned_start || expected_end <= expected_start ||
	    expected_end > arena->bytes ||
	    bytes != expected_end - expected_start) {
		return 0;
	}
	// The identity is spent only after the range is proved: a refused range must not
	// consume one.
	const uint64_t reserved =
		l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (reserved == 0) {
		return 0;
	}
	const uint64_t offset = l3b_role_arena_append(arena, bytes);
	if (offset != expected_start ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) !=
		    expected_end) {
		return 0;
	}
	struct l3b_vs_record_v1 *record =
		(void *)((uint8_t *)arena + offset);
	memset(record, 0, bytes);
	written.allocation = reserved;
	if (!l3b_vs_record_write(record, &written)) {
		return 0;
	}
	*location = blocks[L3B_VS_BLOCK].offset + offset;
	*identity = reserved;
	if (!l3b_intent_complete(intent, *location, *identity)) {
		return 0;
	}

	return 1;
}

// Append one sealed service record and answer its reference.
//
// The body and the F30 export are built and proved in a private buffer first, so
// a refused composition spends no identity and moves no cursor. Only then is the
// room proved, the identity spent, the cell zeroed and the record written there
// by the same C writer that owns the layout.
// Read the exact roster of the dataplane participant of this epoch.
//
// The rows are the pairs the launch composed, in its order, and a row is only
// usable when the worker that owns it published its id and the launch filled the
// journal. The journal is read from the row and from nowhere else: it is not the
// worker index, not D4 and not a digest of the assignment, and a zero there is a
// refusal rather than something to infer. A roster that is not the permanent claim
// of the dataplane slot, or one whose rows are not complete, answers nothing.
static uint64_t
go_roster_snapshot(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	struct l3b_policy_counter_row *rows,
	uint64_t capacity,
	uint64_t *incarnation_out,
	uint64_t *epoch_out,
	struct l3b_allocation_ref *roster_out
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    rows == NULL || incarnation_out == NULL || epoch_out == NULL ||
	    roster_out == NULL || epoch == 0 ||
	    !go_object_gate_open(view, epoch)) {
		return 0;
	}
	const size_t slot = L3B_GUEST_DATAPLANE_SLOT;
	if (slot >= view->slot_count) {
		return 0;
	}
	const uint64_t incarnation =
		__atomic_load_n(&view->slots[slot].incarnation, __ATOMIC_SEQ_CST);
	const uint64_t held_epoch =
		__atomic_load_n(&view->slots[slot].held_epoch, __ATOMIC_SEQ_CST);
	if (incarnation == 0 || held_epoch != epoch ||
	    profile->blocks <= L3B_PUBLISHER_V2_READY_BLOCK) {
		return 0;
	}
	const struct l3b_publisher_v2_roster *roster = (const void *)(
		(const char *)view->layout +
		blocks[L3B_PUBLISHER_V2_READY_BLOCK].offset
	);
	if (!l3b_publisher_v2_roster_bound(
		    roster, view, profile, blocks, epoch, incarnation
	    )) {
		return 0;
	}
	uint32_t workers = 0;
	if (!l3b_publisher_v2_roster_names(
		    roster, blocks[L3B_PUBLISHER_V2_READY_BLOCK].bytes, epoch,
		    incarnation, &workers
	    ) ||
	    workers == 0 || workers > capacity) {
		return 0;
	}
	for (uint32_t worker = 0; worker < workers; ++worker) {
		const struct l3b_publisher_v2_roster_row *row =
			&roster->rows[worker];
		// The worker marker publishes the journal for this row.
		if (__atomic_load_n(&row->worker, __ATOMIC_ACQUIRE) !=
		    (uint64_t)worker + 1) {
			return 0;
		}
		const uint64_t journal =
			__atomic_load_n(&row->journal, __ATOMIC_RELAXED);
		if (journal == 0) {
			return 0;
		}
		rows[worker].worker = (uint64_t)worker + 1;
		rows[worker].journal = journal;
	}
	*incarnation_out = incarnation;
	*epoch_out = epoch;
	roster_out->location = blocks[L3B_PUBLISHER_V2_READY_BLOCK].offset;
	roster_out->identity = __atomic_load_n(
		&roster->header.allocation.identity, __ATOMIC_SEQ_CST
	);

	return roster_out->identity != 0 ? workers : 0;
}

// Append one compiled empty policy under its own reservation.
//
// The record is built and proved in a private buffer first, so a refused
// composition spends no identity and moves no cursor.
static uint64_t
go_service_policy_append(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	uint64_t service_incarnation,
	const uint8_t *frame,
	uint64_t frame_bytes,
	uint64_t expected_start,
	uint64_t expected_end,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || frame == NULL || location == NULL ||
	    identity == NULL || epoch == 0 || incarnation == 0 ||
	    operation == 0 || service_incarnation == 0 ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_writer_ready(view, profile, blocks, epoch, incarnation)) {
		return 0;
	}
	uint64_t bytes = 0;
	if (!l3b_service_policy_geometry(frame_bytes, &bytes)) {
		return 0;
	}
	const struct l3b_service_policy_fields fields = {
		.allocation = 1,
		.operation = operation,
		.service_incarnation = service_incarnation,
		.frame = frame,
		.frame_bytes = frame_bytes,
	};
	struct l3b_service_policy_v1 *probe = malloc(bytes);
	if (probe == NULL) {
		return 0;
	}
	memset(probe, 0, bytes);
	if (!l3b_service_policy_write(probe, bytes, &fields)) {
		free(probe);

		return 0;
	}
	free(probe);
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view, profile, blocks, L3B_SERVICE_POLICY_BLOCK,
		L3B_SERVICE_POLICY_ROLE, L3B_SERVICE_POLICY_ARENA_FORMAT
	);
	if (arena == NULL || !go_object_room(arena, bytes)) {
		return 0;
	}
	uint64_t planned_start = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(
		view, profile, blocks, capacity, epoch, incarnation, index,
		operation, reference, L3B_SERVICE_POLICY_BLOCK, arena,
		&planned_start
	);
	if (intent == NULL) {
		return 0;
	}
	if (expected_start != planned_start || expected_end <= expected_start ||
	    expected_end > arena->bytes ||
	    bytes != expected_end - expected_start) {
		return 0;
	}
	const uint64_t reserved =
		l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (reserved == 0) {
		return 0;
	}
	const uint64_t offset = l3b_role_arena_append(arena, bytes);
	if (offset != expected_start ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) !=
		    expected_end) {
		return 0;
	}
	struct l3b_service_policy_v1 *record =
		(void *)((uint8_t *)arena + offset);
	memset(record, 0, bytes);
	struct l3b_service_policy_fields written = fields;
	written.allocation = reserved;
	if (!l3b_service_policy_write(record, bytes, &written)) {
		return 0;
	}
	*location = blocks[L3B_SERVICE_POLICY_BLOCK].offset + offset;
	*identity = reserved;
	if (!l3b_intent_complete(intent, *location, *identity)) {
		return 0;
	}

	return 1;
}

// Append one counter catalogue that binds the policy to one roster.
static uint64_t
go_policy_counters_append(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	uint64_t service_incarnation,
	struct l3b_allocation_ref policy,
	struct l3b_allocation_ref roster,
	uint64_t dp_incarnation,
	uint64_t roster_epoch,
	const struct l3b_policy_counter_row *rows,
	uint64_t row_count,
	uint64_t expected_start,
	uint64_t expected_end,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || rows == NULL || location == NULL ||
	    identity == NULL || epoch == 0 || incarnation == 0 ||
	    operation == 0 || service_incarnation == 0 || row_count == 0 ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_writer_ready(view, profile, blocks, epoch, incarnation)) {
		return 0;
	}
	uint64_t bytes = 0;
	if (!l3b_policy_counters_geometry(row_count, &bytes)) {
		return 0;
	}
	const struct l3b_policy_counters_fields fields = {
		.allocation = 1,
		.operation = operation,
		.service_incarnation = service_incarnation,
		.policy = policy,
		.roster = roster,
		.dp_incarnation = dp_incarnation,
		.epoch = roster_epoch,
		.rows = rows,
		.worker_count = row_count,
	};
	struct l3b_policy_counters_v1 *probe = malloc(bytes);
	if (probe == NULL) {
		return 0;
	}
	memset(probe, 0, bytes);
	if (!l3b_policy_counters_write(probe, bytes, &fields)) {
		free(probe);

		return 0;
	}
	free(probe);
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view, profile, blocks, L3B_POLICY_COUNTERS_BLOCK,
		L3B_POLICY_COUNTERS_ROLE, L3B_POLICY_COUNTERS_ARENA_FORMAT
	);
	if (arena == NULL || !go_object_room(arena, bytes)) {
		return 0;
	}
	uint64_t planned_start = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(
		view, profile, blocks, capacity, epoch, incarnation, index,
		operation, reference, L3B_POLICY_COUNTERS_BLOCK, arena,
		&planned_start
	);
	if (intent == NULL) {
		return 0;
	}
	if (expected_start != planned_start || expected_end <= expected_start ||
	    expected_end > arena->bytes ||
	    bytes != expected_end - expected_start) {
		return 0;
	}
	const uint64_t reserved =
		l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (reserved == 0) {
		return 0;
	}
	const uint64_t offset = l3b_role_arena_append(arena, bytes);
	if (offset != expected_start ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) !=
		    expected_end) {
		return 0;
	}
	struct l3b_policy_counters_v1 *record =
		(void *)((uint8_t *)arena + offset);
	memset(record, 0, bytes);
	struct l3b_policy_counters_fields written = fields;
	written.allocation = reserved;
	if (!l3b_policy_counters_write(record, bytes, &written)) {
		return 0;
	}
	*location = blocks[L3B_POLICY_COUNTERS_BLOCK].offset + offset;
	*identity = reserved;
	if (!l3b_intent_complete(intent, *location, *identity)) {
		return 0;
	}

	return 1;
}

static int
go_service_append(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	struct l3b_allocation_ref predecessor,
	uint64_t record_incarnation,
	const char *name,
	uint64_t name_bytes,
	struct l3b_allocation_ref compiled_policy,
	struct l3b_allocation_ref policy_counters,
	const uint8_t *export_data,
	uint64_t export_length,
	uint64_t expected_start,
	uint64_t expected_end,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || name == NULL || export_data == NULL ||
	    location == NULL || identity == NULL || epoch == 0 ||
	    incarnation == 0 || operation == 0 ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_writer_ready(view, profile, blocks, epoch, incarnation)) {
		return 0;
	}
	uint64_t bytes = 0;
	if (!l3b_service_geometry(export_length, &bytes)) {
		return 0;
	}
	// The fields are assembled here, from the caller's buffers, so no Go pointer
	// is ever stored in a C structure across the call.
	const struct l3b_service_record_fields fields = {
		.allocation = 1,
		.operation = operation,
		.predecessor = predecessor,
		.incarnation = record_incarnation,
		.name = name,
		.name_bytes = name_bytes,
		.compiled_policy = compiled_policy,
		.policy_counters = policy_counters,
		.export_data = export_data,
		.export_length = export_length,
	};
	struct l3b_service_record_v1 *probe = malloc(bytes);
	if (probe == NULL) {
		return 0;
	}
	memset(probe, 0, bytes);
	if (!l3b_service_record_write(probe, bytes, &fields) ||
	    !l3b_service_record_valid(probe)) {
		free(probe);
		return 0;
	}
	free(probe);
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view, profile, blocks, L3B_SERVICE_BLOCK, L3B_SERVICE_ROLE,
		L3B_SERVICE_ARENA_FORMAT
	);
	if (arena == NULL || !go_object_room(arena, bytes)) {
		return 0;
	}
	uint64_t planned_start = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(
		view, profile, blocks, capacity, epoch, incarnation, index,
		operation, reference, L3B_SERVICE_BLOCK, arena, &planned_start
	);
	if (intent == NULL) {
		return 0;
	}
	// Both ends of the reservation come from the plan, and the check runs BEFORE
	// the arena advances: the record is only written where the plan proved room for
	// exactly these bytes. A length this call computed on its own would only prove
	// itself, so it is compared with the end the plan reported.
	if (expected_start != planned_start || expected_end <= expected_start ||
	    expected_end > arena->bytes ||
	    bytes != expected_end - expected_start) {
		return 0;
	}
	// The identity is spent only after the range is proved: a refused range must not
	// consume one.
	const uint64_t reserved =
		l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (reserved == 0) {
		return 0;
	}
	const uint64_t offset = l3b_role_arena_append(arena, bytes);
	if (offset != expected_start ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) !=
		    expected_end) {
		return 0;
	}
	struct l3b_service_record_v1 *record =
		(void *)((uint8_t *)arena + offset);
	memset(record, 0, bytes);
	struct l3b_service_record_fields written = fields;
	written.allocation = reserved;
	if (!l3b_service_record_write(record, bytes, &written)) {
		return 0;
	}
	*location = blocks[L3B_SERVICE_BLOCK].offset + offset;
	*identity = reserved;
	if (!l3b_intent_complete(intent, *location, *identity)) {
		return 0;
	}

	return 1;
}

// Resolve the exact length one payload step must have. Defined after the object
// resolvers it uses, and declared here because the payload append below needs it
// before that definition.
static bool
go_payload_source_bytes(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref snapshot,
	uint64_t target_identity,
	struct l3b_allocation_ref payload,
	uint64_t *bytes
);

// Append one sealed payload record: the export, the aligned real rows, the zero
// padding and the checksum, written by the same C code the reader checks.
static int
go_vs_payload_append(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	struct l3b_allocation_ref snapshot,
	uint64_t target_identity,
	uint64_t predecessor_location,
	uint64_t predecessor_identity,
	uint64_t owner_incarnation,
	const uint8_t *export_bytes,
	uint64_t export_length,
	const struct l3b_vs_real_state_row *rows,
	uint64_t row_count,
	uint64_t expected_start,
	uint64_t expected_end,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || location == NULL || identity == NULL ||
	    epoch == 0 || incarnation == 0 || operation == 0 ||
	    owner_incarnation == 0 ||
	    (export_length != 0 && export_bytes == NULL) ||
	    (row_count != 0 && rows == NULL) ||
	    (predecessor_location == 0) != (predecessor_identity == 0) ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_writer_ready(view, profile, blocks, epoch, incarnation)) {
		return 0;
	}
	uint64_t export_offset = 0;
	uint64_t row_offset = 0;
	uint64_t total = 0;
	if (!l3b_vs_payload_geometry(
		    export_length, row_count, &export_offset, &row_offset, &total
	    )) {
		return 0;
	}
	struct l3b_vs_payload_fields fields;
	memset(&fields, 0, sizeof(fields));
	fields.operation = operation;
	fields.predecessor.location = predecessor_location;
	fields.predecessor.identity = predecessor_identity;
	fields.owner_incarnation = owner_incarnation;
	fields.export_bytes = export_bytes;
	fields.export_length = export_length;
	fields.rows = rows;
	fields.row_count = row_count;
	uint8_t *probe = malloc(total);
	if (probe == NULL) {
		return 0;
	}
	memset(probe, 0, total);
	fields.allocation = 1;
	const struct l3b_vs_payload_v1 *probed = (const void *)probe;
	const bool probed_ok =
		l3b_vs_payload_write((struct l3b_vs_payload_v1 *)probe, total, &fields) &&
		l3b_vs_payload_tails_valid(probed, total) &&
		probed->checksum ==
			l3b_object_checksum(
				probe, total,
				offsetof(struct l3b_vs_payload_v1, checksum)
			);
	free(probe);
	if (!probed_ok) {
		return 0;
	}
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view, profile, blocks, L3B_VS_PAYLOAD_BLOCK,
		L3B_VS_PAYLOAD_ROLE, L3B_VS_PAYLOAD_ARENA_FORMAT
	);
	if (arena == NULL || !go_object_room(arena, total)) {
		return 0;
	}
	// A replacement takes its exact length from the sealed predecessor this
	// operation's accepted snapshot binds, and proves it again here under the same
	// lock. The first payload of a version has no predecessor: its length is the
	// geometry of the export and rows this operation is writing, which is already
	// proved above, so nothing is inherited and nothing is guessed.
	if (predecessor_location != 0 || predecessor_identity != 0) {
		uint64_t source_bytes = 0;
		const struct l3b_allocation_ref predecessor = {
			predecessor_location, predecessor_identity
		};
		if (!go_payload_source_bytes(
			    view, profile, blocks, snapshot, target_identity,
			    predecessor, &source_bytes
		    ) ||
		    source_bytes != total) {
			return 0;
		}
	}
	uint64_t planned_start = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(
		view, profile, blocks, capacity, epoch, incarnation, index,
		operation, reference, L3B_VS_PAYLOAD_BLOCK, arena, &planned_start
	);
	if (intent == NULL) {
		return 0;
	}
	// Both ends of the reservation come from the plan, and the check runs BEFORE
	// the arena advances: the record is only written where the plan proved room for
	// exactly these bytes. A length this call computed on its own would only prove
	// itself, so it is compared with the end the plan reported.
	if (expected_start != planned_start || expected_end <= expected_start ||
	    expected_end > arena->bytes ||
	    total != expected_end - expected_start) {
		return 0;
	}
	// The identity is spent only after the range is proved: a refused range must not
	// consume one.
	const uint64_t reserved =
		l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (reserved == 0) {
		return 0;
	}
	const uint64_t offset = l3b_role_arena_append(arena, total);
	if (offset != expected_start ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) !=
		    expected_end) {
		return 0;
	}
	struct l3b_vs_payload_v1 *record =
		(void *)((uint8_t *)arena + offset);
	memset(record, 0, total);
	fields.allocation = reserved;
	if (!l3b_vs_payload_write(record, total, &fields)) {
		return 0;
	}
	*location = blocks[L3B_VS_PAYLOAD_BLOCK].offset + offset;
	*identity = reserved;
	if (!l3b_intent_complete(intent, *location, *identity)) {
		return 0;
	}

	return 1;
}

// The block-11 base and its one layout.
//
// The layout itself is computed only by l3b_block11_layout; this wrapper proves
// the extent and resolves the arena, exactly as the journal's own helper does.
static uint8_t *
go_object_block11(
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
		view, profile, blocks, 11, L3B_BLOCK11_ARENA_ROLE,
		L3B_BLOCK11_ARENA_FORMAT
	);

	return arena == NULL ? NULL : (uint8_t *)arena;
}

// The admitted writer domain of this epoch, or NULL.
static struct l3b_role_arena *
go_object_writer_arena(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	const struct l3b_writer_domain_v1 **domain_out
) {
	struct l3b_role_arena *arena = l3b_role_arena_resolve(
		view, profile, blocks, L3B_WRITER_DOMAIN_BLOCK,
		L3B_WRITER_ARENA_ROLE, L3B_WRITER_ARENA_FORMAT
	);
	const struct l3b_writer_domain_v1 *domain = l3b_writer_domain(arena);
	if (domain == NULL || domain->epoch != epoch ||
	    domain->owner_incarnation != incarnation ||
	    !l3b_writer_admitted(domain)) {
		return NULL;
	}
	if (domain_out != NULL) {
		*domain_out = domain;
	}

	return arena;
}

// The object arena an intent names.
static struct l3b_role_arena *
go_object_area(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t area
) {
	if (area == L3B_SERVICE_BLOCK) {
		return l3b_role_arena_resolve(
			view, profile, blocks, L3B_SERVICE_BLOCK, L3B_SERVICE_ROLE,
			L3B_SERVICE_ARENA_FORMAT
		);
	}
	if (area == L3B_VS_BLOCK) {
		return l3b_role_arena_resolve(
			view, profile, blocks, L3B_VS_BLOCK, L3B_VS_ROLE,
			L3B_VS_ARENA_FORMAT
		);
	}
	if (area == L3B_VS_PAYLOAD_BLOCK) {
		return l3b_role_arena_resolve(
			view, profile, blocks, L3B_VS_PAYLOAD_BLOCK,
			L3B_VS_PAYLOAD_ROLE, L3B_VS_PAYLOAD_ARENA_FORMAT
		);
	}
	if (area == L3B_SERVICE_POLICY_BLOCK) {
		return l3b_role_arena_resolve(
			view, profile, blocks, L3B_SERVICE_POLICY_BLOCK,
			L3B_SERVICE_POLICY_ROLE, L3B_SERVICE_POLICY_ARENA_FORMAT
		);
	}
	if (area == L3B_POLICY_COUNTERS_BLOCK) {
		return l3b_role_arena_resolve(
			view, profile, blocks, L3B_POLICY_COUNTERS_BLOCK,
			L3B_POLICY_COUNTERS_ROLE,
			L3B_POLICY_COUNTERS_ARENA_FORMAT
		);
	}
	if (area == L3B_SESSION_FRONT_BLOCK) {
		return l3b_role_arena_resolve(view, profile, blocks, area, area,
			L3B_SESSION_FRONT_ARENA_FORMAT);
	}
	if (area == L3B_MODULE_CONFIG_BLOCK) {
		return l3b_role_arena_resolve(view, profile, blocks, area, area,
			L3B_MODULE_CONFIG_ARENA_FORMAT);
	}

	return NULL;
}

// One append a reservation plans: the intent cell it becomes, the arena it
// writes, the exact length the record will have and, for a payload step, the
// sealed version whose length is the source.
struct go_object_append {
	uint64_t reference;
	uint64_t block;
	uint64_t bytes;
	// The exact tail the record will carry: the export length for a service or a
	// payload, and the real-row count for a payload. The plan proves the record's
	// exact length from these, before the first common write, so the reservation
	// and the append cannot describe different ranges.
	uint64_t tail_bytes;
	uint64_t rows;
	struct l3b_allocation_ref predecessor;
};

// Prove the whole plan and only then publish every reservation.
//
// This is the step before the first common change. Each entry is checked against
// the arena it names with the cursor the earlier entries of the same area leave,
// so the proof covers the exact lengths and the room of every planned record,
// and every intent cell is checked to be FREE. A plan that does not fit
// publishes nothing at all: no cursor moves, no cell is written.
//
// The reservation is published for the journal slot this operation will take
// next: the sequence is read here, the slot is still blank, and the append later
// writes that same sequence. Nothing else can advance it, because the writer
// domain is single-writer and held across the request.
//
// A stop between two publications leaves the earlier cells OPEN with their own
// area and start cursor. That is a verifiable reservation, not a half-written
// one: l3b_intent_publish stores the words before the state with release order.
static int
go_object_plan(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	struct l3b_allocation_ref snapshot,
	uint64_t target_identity,
	const struct go_object_append *plan,
	uint64_t count,
	const struct l3b_target_head_v1 *module_head,
	size_t snapshot_block,
	uint32_t service_count,
	uint32_t virtual_service_count,
	uint32_t module_config_count,
	uint64_t identity_budget,
	uint64_t *ranges,
	uint64_t range_capacity,
	uint64_t *snapshot_start,
	uint64_t *snapshot_end
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    capacity == NULL || (plan == NULL && count != 0) ||
	    (count != 0 && (ranges == NULL || range_capacity < count * 2)) ||
	    snapshot_start == NULL || snapshot_end == NULL ||
	    epoch == 0 || incarnation == 0 || operation == 0 ||
	    index >= capacity->mutation_slots ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_gate_open(view, epoch)) {
		return 0;
	}
	// A reservation of object steps is published through this operation's slot, so
	// the slot, the sequence and the cells are proved after the snapshot range is
	// known. A reservation of the snapshot alone publishes no intent and answers
	// here, before any slot is touched.
	// The candidate lives in the snapshot arena, a different family from the
	// object arenas, and it is proved here, under this same lock, before the first
	// intent is published: otherwise the plan would open cells and only then find
	// that the composition it belongs to has nowhere to go.
	{
		const uint64_t row_count = (uint64_t)service_count +
					   virtual_service_count +
					   module_config_count;
		if (row_count >
		    (UINT64_MAX - sizeof(struct l3b_accepted_snapshot_v1)) /
			    sizeof(struct l3b_accepted_snapshot_row)) {
			return 0;
		}
		const uint64_t candidate_bytes =
			sizeof(struct l3b_accepted_snapshot_v1) +
			row_count * sizeof(struct l3b_accepted_snapshot_row);
		struct l3b_role_arena *snapshots = l3b_role_arena_resolve(
			view, profile, blocks, snapshot_block,
			L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE,
			L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT
		);
		if (candidate_bytes > UINT32_MAX ||
		    candidate_bytes % L3B_ROLE_ARENA_ALIGNMENT != 0 ||
		    snapshots == NULL ||
		    !go_object_room(snapshots, candidate_bytes)) {
			return 0;
		}
		// The range of the candidate is reserved here, in the same plan and under
		// the same lock as the object ranges: the seal proves both ends of it
		// before it spends an identity or moves the cursor. The start is the
		// cursor this arena would hand out now, computed exactly as the append
		// computes it.
		const uint64_t cursor = __atomic_load_n(
			&snapshots->append_offset, __ATOMIC_SEQ_CST
		);
		const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
		if (cursor < sizeof(struct l3b_role_arena) ||
		    cursor > snapshots->bytes) {
			return 0;
		}
		const uint64_t start =
			(cursor + alignment - 1) / alignment * alignment;
		*snapshot_start = start;
		*snapshot_end = start + candidate_bytes;
	}
	// The identities this operation will spend are part of its reservation: a
	// sequence that cannot supply them refuses here, not halfway through the
	// appends.
	if (identity_budget == 0 ||
	    identity_budget >
		    UINT64_MAX - view->authority->identity_high_water) {
		return 0;
	}
	const struct l3b_writer_domain_v1 *domain = NULL;
	struct l3b_role_arena *writer_arena = go_object_writer_arena(
		view, profile, blocks, epoch, incarnation, &domain
	);
	if (writer_arena == NULL || l3b_journal_sequence(domain) != index) {
		return 0;
	}
	struct l3b_mutation_v1 *slot =
		l3b_journal_slot(writer_arena, domain, index);
	if (slot == NULL || !l3b_mutation_blank(slot)) {
		return 0;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_object_block11(view, profile, blocks, capacity, &layout);
	// The manifest cell and the two receipts of this very slot are part of the
	// reservation too: the layout fixes their addresses, so what is proved here is
	// that they are untouched. A slot whose cells are already sealed belongs to
	// another operation, and the plan refuses before it opens anything.
	{
		struct l3b_arena_record *manifest = l3b_block11_manifest(
			base, &layout, index, capacity->mutation_slots
		);
		struct l3b_d1_receipt_v1 *d1 = l3b_block11_d1(
			base, &layout, index, capacity->mutation_slots
		);
		struct l3b_d2_receipt_v1 *d2 = l3b_block11_d2(
			base, &layout, index, capacity->mutation_slots
		);
		// The predicate is the claim's own, word for word: a cell is taken when
		// its allocation identity is set, not when its state word is non-free.
		// A cell that was claimed and not yet sealed has state zero and identity
		// set, so a state-only check would pass here and the claim would refuse
		// after the intents were published.
		if (manifest == NULL || d1 == NULL || d2 == NULL ||
		    __atomic_load_n(
			    &manifest->allocation.identity, __ATOMIC_SEQ_CST
		    ) != 0 ||
		    __atomic_load_n(
			    &d1->record.allocation.identity, __ATOMIC_SEQ_CST
		    ) != 0 ||
		    __atomic_load_n(
			    &d2->record.allocation.identity, __ATOMIC_SEQ_CST
		    ) != 0) {
			return 0;
		}
	}
	// A plan of no object steps reserves the snapshot alone. The slot, the sequence
	// and the three cells were proved above like any other plan, so such a
	// reservation still belongs to this exact operation.
	if (count == 0) {
		return 1;
	}
	// Only the arenas the plan really names are resolved: a plan of one virtual
	// service does not need the service arena, and a launch that has not claimed
	// one is still able to run the plans that do not touch it.
	struct l3b_role_arena *arenas[L3B_POLICY_COUNTERS_BLOCK + 1] = {0};
	uint64_t cursors[L3B_POLICY_COUNTERS_BLOCK + 1] = {0};
	if (base == NULL) {
		return 0;
	}
	const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
	// Prove the whole plan without touching a shared word.
	for (uint64_t step = 0; step < count; ++step) {
		const struct go_object_append *entry = &plan[step];
		if (entry->block > L3B_POLICY_COUNTERS_BLOCK ||
		    entry->reference >= L3B_MUTATION_REF_CAPACITY ||
		    entry->bytes == 0 || entry->bytes % alignment != 0) {
			return 0;
		}
		const size_t which = entry->block;
		if (which == L3B_MODULE_CONFIG_BLOCK &&
		    (count != 1 || !l3b_target_head_pristine(module_head))) {
			return 0;
		}
		// Each record's EXACT length is proved here from the same inputs the append
		// will use: the fixed VS body, the service export, and the payload export
		// plus its rows. A plan reserving any other length would prove capacity for
		// a record that can never be written.
		if (which == L3B_SERVICE_BLOCK) {
			uint64_t expected = 0;
			if (!l3b_service_geometry(entry->tail_bytes, &expected) ||
			    expected != entry->bytes) {
				return 0;
			}
		}
		if (which == L3B_VS_BLOCK &&
		    entry->bytes != sizeof(struct l3b_vs_record_v1)) {
			return 0;
		}
		if (which == L3B_SERVICE_POLICY_BLOCK) {
			uint64_t expected = 0;
			if (!l3b_service_policy_geometry(
				    entry->tail_bytes, &expected
			    ) ||
			    expected != entry->bytes) {
				return 0;
			}
		}
		if (which == L3B_POLICY_COUNTERS_BLOCK) {
			uint64_t expected = 0;
			if (!l3b_policy_counters_geometry(
				    entry->rows, &expected
			    ) ||
			    expected != entry->bytes) {
				return 0;
			}
		}
		if (which == L3B_SESSION_FRONT_BLOCK) {
			struct l3b_session_front_cohort cohort;
			if (entry->tail_bytes > UINT32_MAX ||
			    !l3b_session_front_cohort_resolve(view, profile, blocks, epoch, &cohort) ||
			    entry->bytes != l3b_session_front_bytes(entry->tail_bytes, cohort.workers)) {
				return 0;
			}
			for (uint32_t worker = 0; worker < cohort.workers; ++worker) {
				if (l3b_session_front_journal(&cohort, worker) == 0) {
					return 0;
				}
			}
		}
		// The exact payload length has to come from protected data: the snapshot
		// sealed for this operation names the virtual service row, that sealed
		// record names its payload, and that sealed payload record declares the
		// length. The step has to name exactly that predecessor and exactly that
		// length, or the plan publishes nothing. The append repeats the same
		// proof under the same lock before anything is written.
		if (which == L3B_VS_PAYLOAD_BLOCK) {
			if (entry->predecessor.location == 0 &&
			    entry->predecessor.identity == 0) {
				// The first payload of a version has no sealed predecessor to
				// inherit a length from, so its length is the geometry of the
				// export and rows this operation is about to write.
				uint64_t export_offset = 0;
				uint64_t row_offset = 0;
				uint64_t expected = 0;
				if (!l3b_vs_payload_geometry(
					    entry->tail_bytes, entry->rows,
					    &export_offset, &row_offset, &expected
				    ) ||
				    expected != entry->bytes) {
					return 0;
				}
			} else {
				uint64_t source_bytes = 0;
				if (!go_payload_source_bytes(
					    view, profile, blocks, snapshot,
					    target_identity, entry->predecessor,
					    &source_bytes
				    ) ||
				    source_bytes != entry->bytes) {
					return 0;
				}
			}
		}
		// One cell per step: two steps naming the same reference would let the
		// first publication change the cell and the second refuse after it,
		// leaving a plan half published. The duplicate is refused here, before
		// any cell is written.
		for (uint64_t earlier = 0; earlier < step; ++earlier) {
			if (plan[earlier].reference == entry->reference) {
				return 0;
			}
		}
		if (arenas[which] == NULL) {
			arenas[which] = go_object_area(
				view, profile, blocks, which
			);
			if (arenas[which] == NULL) {
				return 0;
			}
			cursors[which] = __atomic_load_n(
				&arenas[which]->append_offset, __ATOMIC_SEQ_CST
			);
		}
		const uint64_t start = cursors[which];
		if (start < sizeof(struct l3b_role_arena) ||
		    start > arenas[which]->bytes) {
			return 0;
		}
		const uint64_t offset =
			(start + alignment - 1) / alignment * alignment;
		if (offset > arenas[which]->bytes ||
		    entry->bytes > arenas[which]->bytes - offset) {
			return 0;
		}
		cursors[which] = offset + entry->bytes;
		const struct l3b_journal_intent_v1 *intent = l3b_block11_intent(
			base, &layout, index, entry->reference,
			capacity->mutation_slots
		);
		if (intent == NULL ||
		    __atomic_load_n(&intent->state, __ATOMIC_SEQ_CST) !=
			    L3B_INTENT_FREE) {
			return 0;
		}
	}
	// The plan fits and every cell is free, so each step is published with the
	// cursor its own step starts at.
	uint64_t starts[L3B_POLICY_COUNTERS_BLOCK + 1] = {0};
	for (size_t index = 0; index <= L3B_POLICY_COUNTERS_BLOCK; ++index) {
		if (arenas[index] == NULL) {
			continue;
		}
		starts[index] = __atomic_load_n(
			&arenas[index]->append_offset, __ATOMIC_SEQ_CST
		);
	}
	for (uint64_t step = 0; step < count; ++step) {
		const struct go_object_append *entry = &plan[step];
		const size_t which = entry->block;
		struct l3b_journal_intent_v1 *intent = l3b_block11_intent(
			base, &layout, index, entry->reference,
			capacity->mutation_slots
		);
		const uint64_t start =
			(starts[which] + alignment - 1) / alignment * alignment;
		if (intent == NULL ||
		    !l3b_intent_publish(
			    intent, epoch, operation, incarnation,
			    L3B_INTENT_APPEND, entry->block, start
		    )) {
			return 0;
		}
		// The range of this step is what the append has to write into, both ends
		// of it: the start published here and the end this step's own exact length
		// gives.
		ranges[step * 2] = start;
		ranges[step * 2 + 1] = start + entry->bytes;
		starts[which] = start + entry->bytes;
	}

	return 1;
}

// Prove the open reservation one append runs under.
//
// The cell must belong to this operation, name this very area and hold the
// cursor the arena has now: an append that the reservation did not start is
// refused, so no shared record is written outside the early reservation.
static struct l3b_journal_intent_v1 *
go_object_open_intent(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t index,
	uint64_t operation,
	uint64_t reference,
	uint64_t area,
	const struct l3b_role_arena *arena,
	uint64_t *planned_start
) {
	if (arena == NULL || index >= capacity->mutation_slots ||
	    reference >= L3B_MUTATION_REF_CAPACITY) {
		return NULL;
	}
	// The append still writes the slot the reservation named: a sequence that
	// moved since the publish means this record would belong to another
	// operation's slot.
	const struct l3b_writer_domain_v1 *domain = NULL;
	if (go_object_writer_arena(
		    view, profile, blocks, epoch, incarnation, &domain
	    ) == NULL ||
	    l3b_journal_sequence(domain) != index) {
		return NULL;
	}
	struct l3b_block11_layout layout;
	uint8_t *base =
		go_object_block11(view, profile, blocks, capacity, &layout);
	if (base == NULL) {
		return NULL;
	}
	struct l3b_journal_intent_v1 *intent = l3b_block11_intent(
		base, &layout, index, reference, capacity->mutation_slots
	);
	uint64_t kind = 0;
	uint64_t reserved_area = 0;
	uint64_t cursor = 0;
	if (!l3b_intent_open(
		    intent, epoch, operation, incarnation, &kind, &reserved_area,
		    &cursor
	    ) ||
	    kind != L3B_INTENT_APPEND || reserved_area != area || cursor == 0 ||
	    cursor !=
		    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST)) {
		return NULL;
	}
	if (planned_start != NULL) {
		// The plan wrote this cursor before anything was opened; the append
		// compares both ends of the record against it.
		*planned_start = cursor;
	}

	return intent;
}

// The provisioned extent of one block, as the pool sees it.
static uint64_t
go_object_block_bytes(
	const struct l3b_layout_extent *blocks, size_t block
) {
	if (blocks == NULL) {
		return 0;
	}

	return blocks[block].bytes;
}

static bool
go_session_front_append(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch, uint64_t incarnation, uint64_t index, uint64_t operation,
	uint64_t reference, uint64_t owner, uint32_t slots,
	uint64_t start, uint64_t end, struct l3b_allocation_ref *ref
) {
	struct l3b_session_front_cohort cohort;
	if (owner == 0 ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_writer_ready(view, profile, blocks, epoch, incarnation) ||
	    !l3b_session_front_cohort_resolve(view, profile, blocks, epoch, &cohort)) {
		return false;
	}
	for (uint32_t worker = 0; worker < cohort.workers; ++worker) {
		if (l3b_session_front_journal(&cohort, worker) == 0) {
			return false;
		}
	}
	const uint32_t bytes = l3b_session_front_bytes(slots, cohort.workers);
	struct l3b_role_arena *arena = go_object_area(view, profile, blocks, L3B_SESSION_FRONT_BLOCK);
	uint64_t cursor = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(
		view, profile, blocks, capacity, epoch, incarnation, index,
		operation, reference, L3B_SESSION_FRONT_BLOCK, arena, &cursor
	);
	if (intent == NULL || bytes == 0 || start != cursor ||
	    start < sizeof(*arena) || start % L3B_ROLE_ARENA_ALIGNMENT != 0 ||
	    end <= start || end > arena->bytes || end - start != bytes) {
		return false;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	if (identity == 0 || l3b_role_arena_append(arena, bytes) != start ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) != end) {
		return false;
	}
	const struct l3b_arena_record allocation = {
		.allocation = {identity}, .operation = operation,
	};
	const struct l3b_vs_record_v1 vs = {
		.record = {.operation = operation}, .incarnation = owner,
		.chain_generation = 1, .accepted_slots = slots,
	};
	struct l3b_session_front_v2 *front = (void *)((uint8_t *)arena + start);
	if (!l3b_session_front_seal(front, bytes, &allocation, &vs, &cohort)) {
		return false;
	}
	const uint64_t location = blocks[L3B_SESSION_FRONT_BLOCK].offset + start;
	if (!l3b_intent_complete(intent, location, identity)) {
		return false;
	}
	*ref = (struct l3b_allocation_ref){location, identity};
	return true;
}

// Read the prefix of one sealed record of an object arena.
//
// The state is read before the length, so a record the publisher has not
// released is never sized from its own header. The identity, format, length and
// operation are proved by the exact resolver afterwards.
static const struct l3b_arena_record *
go_object_prefix(
	const struct l3b_instance_view *view, uint64_t ref_location
) {
	if (view == NULL || view->layout == NULL || ref_location == 0) {
		return NULL;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		ref_location,
		sizeof(*prefix),
		_Alignof(struct l3b_arena_record)
	);
	if (prefix == NULL ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED) {
		return NULL;
	}

	return prefix;
}

// Resolve one sealed payload record and answer its declared length.
static bool
go_payload_sealed_bytes(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	uint64_t *bytes
) {
	if (bytes == NULL) {
		return false;
	}
	const struct l3b_arena_record *prefix =
		go_object_prefix(view, ref.location);
	if (prefix == NULL || prefix->format != L3B_VS_PAYLOAD_RECORD_FORMAT ||
	    prefix->bytes < sizeof(struct l3b_vs_payload_v1) ||
	    prefix->allocation.identity != ref.identity) {
		return false;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_VS_PAYLOAD_BLOCK,
		.claim_cell = L3B_VS_PAYLOAD_CLAIM,
		.arena_format = L3B_VS_PAYLOAD_ARENA_FORMAT,
		.arena_role = L3B_VS_PAYLOAD_ROLE,
		.record_format = L3B_VS_PAYLOAD_RECORD_FORMAT,
		.record_bytes = prefix->bytes,
		.record_operation = prefix->operation,
	};
	if (l3b_arena_record_resolve_exact(
		    view, profile, blocks, ref, &expected
	    ) == NULL) {
		return false;
	}
	*bytes = prefix->bytes;

	return true;
}

// Resolve the exact payload length one operation's accepted snapshot binds.
//
// The chain is fully protected and immutable once sealed: the version section of
// the snapshot names the sealed virtual service of the operation target, that
// record names the service of the snapshot that owns it and its payload, and that
// sealed payload record declares the length. A snapshot of another operation, a
// target outside the version section, a version whose service is not in this
// inventory, a payload other than the one the version names, or an unsealed
// record refuses the proof. Because every link is sealed, the length cannot change
// between the plan and the append, so an interruption cannot make the reservation
// stand for a different range.
static bool
go_payload_source_bytes(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref snapshot,
	uint64_t target_identity,
	struct l3b_allocation_ref payload,
	uint64_t *bytes
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    snapshot.location == 0 || snapshot.identity == 0 ||
	    target_identity == 0 || payload.location == 0 ||
	    payload.identity == 0 || bytes == NULL ||
	    __atomic_load_n(
		    &view->authority->catalogue.location, __ATOMIC_SEQ_CST
	    ) != snapshot.location) {
		return false;
	}
	// The resolved record is the current accepted snapshot, so the operation it
	// carries is its own, not this one: a mutation reads the inventory the
	// service is leaving, and only that inventory can name its predecessor.
	const struct l3b_arena_record *snapshot_prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		snapshot.location,
		sizeof(*snapshot_prefix),
		_Alignof(struct l3b_accepted_snapshot_v1)
	);
	if (snapshot_prefix == NULL ||
	    __atomic_load_n(&snapshot_prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_ACCEPTED_SNAPSHOT_SEALED ||
	    snapshot_prefix->allocation.identity != snapshot.identity) {
		return false;
	}
	const struct l3b_accepted_snapshot_v1 *accepted =
		l3b_accepted_snapshot_resolve_exact(
			view, profile, blocks, snapshot,
			snapshot_prefix->operation
		);
	if (accepted == NULL) {
		return false;
	}
	// The target is a version, so it can only be a row of the virtual service
	// section. A service row carries a member revision and a version row carries
	// zero, and the two sections are not interchangeable: reading a service row
	// as a version would resolve an object of another kind.
	const uint64_t versions = accepted->service_count;
	const uint64_t version_end =
		versions + accepted->virtual_service_count;
	struct l3b_allocation_ref service = {0, 0};
	for (uint64_t index = versions; index < version_end; ++index) {
		const struct l3b_accepted_snapshot_row *row =
			&accepted->rows[index];
		if (row->record.identity == target_identity) {
			service = row->record;
			break;
		}
	}
	if (service.location == 0 || service.identity == 0) {
		return false;
	}
	const struct l3b_arena_record *prefix = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_POOLS,
		service.location,
		sizeof(*prefix),
		_Alignof(struct l3b_arena_record)
	);
	if (prefix == NULL || prefix->format != L3B_VS_RECORD_FORMAT ||
	    prefix->bytes != sizeof(struct l3b_vs_record_v1) ||
	    prefix->allocation.identity != service.identity ||
	    __atomic_load_n(&prefix->state, __ATOMIC_ACQUIRE) !=
		    L3B_OBJECT_SEALED) {
		return false;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_VS_BLOCK,
		.claim_cell = L3B_VS_CLAIM,
		.arena_format = L3B_VS_ARENA_FORMAT,
		.arena_role = L3B_VS_ROLE,
		.record_format = L3B_VS_RECORD_FORMAT,
		.record_bytes = sizeof(struct l3b_vs_record_v1),
		.record_operation = prefix->operation,
	};
	const struct l3b_arena_record *resolved =
		l3b_arena_record_resolve_exact(
			view, profile, blocks, service, &expected
		);
	if (resolved == NULL) {
		return false;
	}
	const struct l3b_vs_record_v1 *record = (const void *)resolved;
	// The version has to belong to a service of this very snapshot: its
	// `service` pair is the row of the service section that owns it. A version
	// that names a service the inventory does not hold is not this inventory's
	// object, whatever it says about its payload.
	bool owner_found = false;
	for (uint64_t index = 0; index < versions; ++index) {
		const struct l3b_accepted_snapshot_row *row =
			&accepted->rows[index];
		if (row->record.location == record->service.location &&
		    row->record.identity == record->service.identity) {
			owner_found = true;
			break;
		}
	}
	if (!owner_found ||
	    record->payload.location != payload.location ||
	    record->payload.identity != payload.identity) {
		return false;
	}

	return go_payload_sealed_bytes(view, profile, blocks, payload, bytes);
}

// Resolve one sealed virtual service record by its exact reference.
static int
go_vs_record_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t ref_location,
	uint64_t ref_identity,
	uint8_t *buffer
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    buffer == NULL || ref_location == 0 || ref_identity == 0) {
		return 0;
	}
	const struct l3b_arena_record *prefix =
		go_object_prefix(view, ref_location);
	if (prefix == NULL ||
	    prefix->bytes != sizeof(struct l3b_vs_record_v1)) {
		return 0;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_VS_BLOCK,
		.claim_cell = L3B_VS_CLAIM,
		.arena_format = L3B_VS_ARENA_FORMAT,
		.arena_role = L3B_VS_ROLE,
		.record_format = L3B_VS_RECORD_FORMAT,
		.record_bytes = sizeof(struct l3b_vs_record_v1),
		.record_operation = prefix->operation,
	};
	const struct l3b_allocation_ref ref = {
		.location = ref_location, .identity = ref_identity
	};
	const struct l3b_arena_record *record =
		l3b_arena_record_resolve_exact(
			view, profile, blocks, ref, &expected
		);
	if (record == NULL ||
	    !l3b_vs_record_valid((const struct l3b_vs_record_v1 *)record)) {
		return 0;
	}
	memcpy(buffer, record, sizeof(struct l3b_vs_record_v1));

	return 1;
}

struct go_module_stage {
	struct l3b_accepted_name name;
	struct l3b_module_config_link_v1 link;
	struct l3b_allocation_ref predecessor;
	uint64_t index;
};

enum go_module_stage_result {
	GO_MODULE_STAGE_REFUSED = 0,
	GO_MODULE_STAGE_DONE,
	GO_MODULE_STAGE_UNSETTLED,
};

// The staged result: the record, its exact length and the reservation the same
// plan run already computed for the candidate. Nothing here is derived a
// second time; the values are the ones the single planner run produced.
struct go_module_config_staged {
	struct l3b_allocation_ref record;
	uint64_t record_bytes;
	uint64_t snapshot_start;
	uint64_t snapshot_end;
	uint32_t services;
	uint32_t virtual_services;
	uint32_t module_configs;
};

// Stage the record and bind its head without publishing a candidate root.
static enum go_module_stage_result
go_module_config_stage(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	const struct l3b_block11_capacity *capacity,
	uint64_t epoch, uint64_t incarnation, const struct go_module_stage *stage,
	const uint8_t *export, uint32_t export_bytes,
	struct go_module_config_staged *staged
) {
	const uint64_t operation = stage->index + 1;
	const struct l3b_allocation_ref predecessor = stage->predecessor;
	const struct l3b_writer_domain_v1 *domain = NULL;
	struct l3b_role_arena *writer = go_object_writer_arena(
		view, profile, blocks, epoch, incarnation, &domain
	);
	if (writer == NULL || !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_gate_open(view, epoch) ||
	    predecessor.location == 0 || predecessor.identity == 0 ||
	    __atomic_load_n(&view->authority->catalogue.location, __ATOMIC_SEQ_CST) != predecessor.location ||
	    !l3b_accepted_name_valid(&stage->name) || export_bytes == 0) {
		return GO_MODULE_STAGE_REFUSED;
	}
	struct l3b_block11_layout layout;
	uint8_t *base = go_object_block11(view, profile, blocks, capacity, &layout);
	if (base == NULL || stage->index >= capacity->mutation_slots ||
	    stage->index != l3b_journal_sequence(domain)) {
		return GO_MODULE_STAGE_REFUSED;
	}
	const struct l3b_journal_intent_v1 blank = {0};
	for (uint64_t reference = 0; reference < L3B_MUTATION_REF_CAPACITY; ++reference) {
		const struct l3b_journal_intent_v1 *cell = l3b_block11_intent(
			base, &layout, stage->index, reference, capacity->mutation_slots);
		if (cell == NULL) {
			return GO_MODULE_STAGE_REFUSED;
		}
		// A stop can leave words in a cell before it publishes OPEN.
		if (memcmp(cell, &blank, sizeof(blank)) != 0) {
			return GO_MODULE_STAGE_UNSETTLED;
		}
	}
	const struct l3b_arena_record *prefix = go_object_prefix(view, predecessor.location);
	const struct l3b_accepted_snapshot_v1 *root = prefix == NULL ? NULL :
		l3b_accepted_snapshot_resolve_exact(view, profile, blocks, predecessor, prefix->operation);
	if (root == NULL || root->module_config_count == UINT32_MAX) {
		return GO_MODULE_STAGE_REFUSED;
	}
	const uint64_t first_vs = root->service_count;
	const uint64_t first_module = first_vs + root->virtual_service_count;
	bool linked = false;
	for (uint64_t at = first_vs; at < first_module; ++at) {
		const struct l3b_accepted_snapshot_row *row = &root->rows[at];
		if (row->record.location == stage->link.virtual_service.location &&
		    row->record.identity == stage->link.virtual_service.identity &&
		    memcmp(&row->name, &stage->link.name, sizeof(row->name)) == 0) {
			linked = true;
			break;
		}
	}
	struct l3b_vs_record_v1 vs;
	if (!linked || !go_vs_record_resolve(view, profile, blocks,
		stage->link.virtual_service.location, stage->link.virtual_service.identity,
		(uint8_t *)&vs) || vs.incarnation != stage->link.incarnation ||
	    memcmp(&vs.name, &stage->link.name, sizeof(vs.name)) != 0) {
		return GO_MODULE_STAGE_REFUSED;
	}
	for (uint64_t at = first_module; at < first_module + root->module_config_count; ++at) {
		if (memcmp(&root->rows[at].name, &stage->name, sizeof(stage->name)) == 0) {
			return GO_MODULE_STAGE_REFUSED;
		}
	}
	uint64_t head_index = 0;
	const struct l3b_target_head_v1 *head = NULL;
	for (; head_index < domain->target_heads; ++head_index) {
		head = l3b_target_head_slot(writer, domain, head_index);
		if (l3b_target_head_pristine(head)) {
			break;
		}
	}
	struct l3b_role_arena *arena = go_object_area(view, profile, blocks, L3B_MODULE_CONFIG_BLOCK);
	const uint64_t links_offset = (sizeof(struct l3b_module_config_record_v1) +
		(uint64_t)export_bytes + 7) & ~UINT64_C(7);
	const uint64_t bytes = links_offset + sizeof(stage->link);
	if (head_index == domain->target_heads || arena == NULL || bytes > UINT32_MAX) {
		return GO_MODULE_STAGE_REFUSED;
	}
	const struct l3b_allocation_ref head_ref = {
		blocks[L3B_WRITER_DOMAIN_BLOCK].offset + domain->target_heads_offset +
			head_index * sizeof(*head), head_index + 1,
	};
	const struct go_object_append step = {.block = L3B_MODULE_CONFIG_BLOCK, .bytes = bytes};
	uint64_t ranges[2], snapshot_start, snapshot_end;
	if (!go_object_plan(view, profile, blocks, capacity, epoch, incarnation,
		stage->index, operation, predecessor, 0, &step, 1, head,
		L3B_ACCEPTED_SNAPSHOT_BLOCK_A, root->service_count, root->virtual_service_count,
		root->module_config_count + 1, 6, ranges, 2, &snapshot_start, &snapshot_end)) {
		return GO_MODULE_STAGE_REFUSED;
	}
	uint64_t cursor = 0;
	struct l3b_journal_intent_v1 *intent = go_object_open_intent(view, profile,
		blocks, capacity, epoch, incarnation, stage->index, operation, 0,
		L3B_MODULE_CONFIG_BLOCK, arena, &cursor);
	if (intent == NULL || cursor != ranges[0] || ranges[1] > arena->bytes ||
	    ranges[1] - ranges[0] != bytes) {
		return GO_MODULE_STAGE_UNSETTLED;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 2);
	if (identity == 0 || l3b_role_arena_append(arena, bytes) != cursor ||
	    __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) != ranges[1]) {
		return GO_MODULE_STAGE_UNSETTLED;
	}
	struct l3b_module_config_record_v1 *record = (void *)((uint8_t *)arena + cursor);
	memset(record, 0, bytes);
	record->record = (struct l3b_arena_record){.allocation = {identity + 1},
		.format = L3B_MODULE_CONFIG_RECORD_FORMAT, .bytes = bytes, .operation = operation};
	record->incarnation = identity;
	record->name = stage->name;
	record->target_head = head_ref;
	record->export_offset = sizeof(*record);
	record->export_bytes = export_bytes;
	record->links_offset = links_offset;
	record->link_count = 1;
	memcpy((uint8_t *)record + record->export_offset, export, export_bytes);
	memcpy((uint8_t *)record + record->links_offset, &stage->link, sizeof(stage->link));
	record->checksum = l3b_object_checksum_sealed((const uint8_t *)record, bytes,
		offsetof(struct l3b_module_config_record_v1, checksum), offsetof(struct l3b_arena_record, state));
	__atomic_store_n(&record->record.state, L3B_OBJECT_SEALED, __ATOMIC_RELEASE);
	*staged = (struct go_module_config_staged){
		.record = {blocks[L3B_MODULE_CONFIG_BLOCK].offset + cursor, identity + 1},
		.record_bytes = bytes,
		.snapshot_start = snapshot_start,
		.snapshot_end = snapshot_end,
		.services = root->service_count,
		.virtual_services = root->virtual_service_count,
		.module_configs = root->module_config_count + 1,
	};
	// The completed append points to the sealed head/owner pair before bind.
	if (!l3b_intent_complete(intent, staged->record.location, staged->record.identity) ||
	    !l3b_target_head_bind(writer, (struct l3b_writer_domain_v1 *)domain,
		    head_index, record->incarnation)) {
		return GO_MODULE_STAGE_UNSETTLED;
	}
	return GO_MODULE_STAGE_DONE;
}

static bool
go_session_front_read(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch, uint64_t incarnation, struct l3b_allocation_ref version,
	struct l3b_allocation_ref expected,
	struct l3b_session_front_local_copy *copy
) {
	struct l3b_session_front_cohort cohort;
	struct l3b_vs_record_v1 vs;
	if (!go_object_slot_held(view, 0, epoch, incarnation) ||
	    (copy != NULL && !go_object_gate_open(view, epoch)) ||
	    !l3b_session_front_cohort_resolve(view, profile, blocks, epoch, &cohort) ||
	    !go_vs_record_resolve(view, profile, blocks, version.location,
		version.identity, (uint8_t *)&vs) ||
	    vs.session_front.location != expected.location ||
	    vs.session_front.identity != expected.identity) {
		return false;
	}
	size_t count = 0;
	struct l3b_root_guard *guard = (void *)l3b_layout_guards(view->layout, &count);
	if (guard == NULL || count == 0 || expected.location == 0 ||
	    __atomic_load_n(&guard->location, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	// The immutable VS and front stay in append-only arenas for the epoch.
	__atomic_store_n(&guard->location, expected.location, __ATOMIC_SEQ_CST);
	const struct l3b_session_front_v2 *front = l3b_session_front_resolve(
		view, profile, blocks, guard, &vs, &cohort
	);
	const bool proved = front != NULL &&
		(copy == NULL || l3b_session_front_local_read(front, copy));
	l3b_root_guard_release(guard);
	return proved && (copy == NULL || go_object_gate_open(view, epoch));
}

// Read one sealed service record by its exact reference.
//
// The prefix supplies the length, which is variable because the record carries the
// F30 service export; the exact resolver then expects that length and the body,
// tails and checksum are proved over exactly those bytes.
static int
go_service_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t ref_location,
	uint64_t ref_identity,
	uint8_t *buffer,
	uint64_t buffer_capacity,
	uint64_t *record_bytes
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    record_bytes == NULL || ref_location == 0 ||
	    ref_identity == 0) {
		return 0;
	}
	const struct l3b_arena_record *prefix =
		go_object_prefix(view, ref_location);
	if (prefix == NULL ||
	    prefix->format != L3B_SERVICE_RECORD_FORMAT ||
	    prefix->bytes <= sizeof(struct l3b_service_record_v1)) {
		return 0;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_SERVICE_BLOCK,
		.claim_cell = L3B_SERVICE_CLAIM,
		.arena_format = L3B_SERVICE_ARENA_FORMAT,
		.arena_role = L3B_SERVICE_ROLE,
		.record_format = L3B_SERVICE_RECORD_FORMAT,
		.record_bytes = prefix->bytes,
		.record_operation = prefix->operation,
	};
	const struct l3b_allocation_ref ref = {
		.location = ref_location, .identity = ref_identity
	};
	const struct l3b_arena_record *record =
		l3b_arena_record_resolve_exact(
			view, profile, blocks, ref, &expected
		);
	if (record == NULL ||
	    !l3b_service_record_valid((const struct l3b_service_record_v1 *)record)) {
		return 0;
	}
	// The exact record and the arena bounds are proved before the caller is told
	// the length, so a Go buffer is never sized from an unproved prefix. A caller
	// without a buffer asks only for that proved length.
	if (buffer == NULL) {
		*record_bytes = prefix->bytes;

		return 1;
	}
	if (prefix->bytes > buffer_capacity) {
		return 0;
	}
	memcpy(buffer, record, prefix->bytes);

	return 1;
}

struct go_accepted_service_policy {
	uint64_t incarnation;
	uint64_t identity;
	struct l3b_allocation_ref policy;
	struct l3b_allocation_ref counters;
};

enum go_service_policy_read_result {
	GO_SERVICE_POLICY_UNAVAILABLE,
	GO_SERVICE_POLICY_ABSENT,
	GO_SERVICE_POLICY_FOUND,
};

static const struct l3b_arena_record *
go_service_policy_record(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	struct l3b_allocation_ref ref,
	struct l3b_arena_record_expectation expected
) {
	const struct l3b_role_arena *arena = go_object_area(
		view, profile, blocks, expected.role_block
	);
	if (arena == NULL || ref.location < blocks[expected.role_block].offset) {
		return NULL;
	}
	const uint64_t offset = ref.location - blocks[expected.role_block].offset;
	const uint64_t end = __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (end > arena->bytes || offset > end ||
	    offset < __atomic_load_n(&arena->retirement_offset, __ATOMIC_SEQ_CST) ||
	    sizeof(struct l3b_arena_record) > end - offset) {
		return NULL;
	}
	const struct l3b_arena_record *prefix = go_object_prefix(view, ref.location);
	if (prefix == NULL || prefix->bytes < expected.record_bytes || prefix->operation == 0) {
		return NULL;
	}
	expected.record_bytes = prefix->bytes;
	expected.record_operation = prefix->operation;
	return l3b_arena_record_resolve_exact(view, profile, blocks, ref, &expected);
}

static bool
go_service_policy_pair(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	const struct l3b_accepted_snapshot_row *row,
	struct go_accepted_service_policy *out
) {
	const struct l3b_service_record_v1 *service = (const void *)go_service_policy_record(
		view, profile, blocks, row->record, (struct l3b_arena_record_expectation){
			L3B_SERVICE_BLOCK, L3B_SERVICE_CLAIM, L3B_SERVICE_ARENA_FORMAT,
			L3B_SERVICE_ROLE, L3B_SERVICE_RECORD_FORMAT, sizeof(*service), 0,
		}
	);
	if (!l3b_service_record_valid(service) ||
	    l3b_accepted_name_compare(&service->name, &row->name) != 0) {
		return false;
	}
	const struct l3b_service_policy_v1 *policy = (const void *)go_service_policy_record(
		view, profile, blocks, service->compiled_policy, (struct l3b_arena_record_expectation){
			L3B_SERVICE_POLICY_BLOCK, L3B_SERVICE_POLICY_CLAIM, L3B_SERVICE_POLICY_ARENA_FORMAT,
			L3B_SERVICE_POLICY_ROLE, L3B_SERVICE_POLICY_RECORD_FORMAT, sizeof(*policy), 0,
		}
	);
	const struct l3b_policy_counters_v1 *counters = (const void *)go_service_policy_record(
		view, profile, blocks, service->policy_counters, (struct l3b_arena_record_expectation){
			L3B_POLICY_COUNTERS_BLOCK, L3B_POLICY_COUNTERS_CLAIM, L3B_POLICY_COUNTERS_ARENA_FORMAT,
			L3B_POLICY_COUNTERS_ROLE, L3B_POLICY_COUNTERS_RECORD_FORMAT, sizeof(*counters), 0,
		}
	);
	uint64_t policy_bytes = 0;
	if (policy == NULL || counters == NULL ||
	    !l3b_service_policy_geometry(policy->frame_bytes, &policy_bytes) ||
	    policy_bytes != policy->record.bytes ||
	    !l3b_service_policy_valid(policy, service->compiled_policy, policy->record.operation) ||
	    !l3b_policy_counters_valid(counters, service->policy_counters, policy->record.operation) ||
	    policy->service_incarnation != service->incarnation ||
	    counters->service_incarnation != service->incarnation || counters->epoch != epoch ||
	    counters->policy.location != service->compiled_policy.location ||
	    counters->policy.identity != service->compiled_policy.identity) {
		return false;
	}
	*out = (struct go_accepted_service_policy){
		service->incarnation, row->record.identity, service->compiled_policy, service->policy_counters,
	};
	return true;
}

static enum go_service_policy_read_result
go_accepted_service_policy_read(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch, uint64_t incarnation,
	const struct l3b_accepted_name *name, struct go_accepted_service_policy *out
) {
	if (!l3b_accepted_name_valid(name) ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_gate_open(view, epoch)) {
		return GO_SERVICE_POLICY_UNAVAILABLE;
	}
	size_t count = 0;
	struct l3b_root_guard *guard = (void *)l3b_layout_guards(view->layout, &count);
	if (guard == NULL || count == 0) {
		return GO_SERVICE_POLICY_UNAVAILABLE;
	}
	const struct l3b_accepted_snapshot_read read = l3b_accepted_snapshot_acquire_once(
		view, profile, blocks, guard
	);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return GO_SERVICE_POLICY_UNAVAILABLE;
	}
	enum go_service_policy_read_result result = GO_SERVICE_POLICY_ABSENT;
	for (uint32_t index = 0; index < read.snapshot->service_count; ++index) {
		const struct l3b_accepted_snapshot_row *row = &read.snapshot->rows[index];
		const int order = l3b_accepted_name_compare(&row->name, name);
		if (order >= 0) {
			if (order == 0) {
				result = go_service_policy_pair(view, profile, blocks, epoch, row, out) ?
					GO_SERVICE_POLICY_FOUND : GO_SERVICE_POLICY_UNAVAILABLE;
			}
			break;
		}
	}
	l3b_root_guard_release(guard);
	return go_object_gate_open(view, epoch) ? result : GO_SERVICE_POLICY_UNAVAILABLE;
}

struct go_accepted_module_config {
	struct l3b_module_config_link_v1 link;
	struct l3b_allocation_ref record;
	struct l3b_allocation_ref target_head;
	uint64_t incarnation;
	uint64_t record_bytes;
	uint64_t export_offset;
	uint64_t export_bytes;
};

enum go_module_config_read_result {
	GO_MODULE_CONFIG_UNAVAILABLE,
	GO_MODULE_CONFIG_ABSENT,
	GO_MODULE_CONFIG_FOUND,
};

// Read one accepted ModuleConfig by name on the enrolled guarded boundary.
//
// The current root is acquired under one guard, the row is selected by name in
// the module-config segment, and the exact role-5 copy is made under that same
// guard, so a root another publisher moved cannot split the row from the record
// it names. The sealed record's own name must equal the row's, so a root that
// binds one name's row to another name's record is unavailable rather than an
// attestation of the requested name. Absence is only answered on a resolved
// snapshot.
static enum go_module_config_read_result
go_accepted_module_config_read(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch, uint64_t incarnation,
	const struct l3b_accepted_name *name,
	uint8_t *buffer, uint64_t buffer_capacity,
	struct go_accepted_module_config *out
) {
	if (!l3b_accepted_name_valid(name) ||
	    !go_object_slot_held(view, 0, epoch, incarnation) ||
	    !go_object_gate_open(view, epoch)) {
		return GO_MODULE_CONFIG_UNAVAILABLE;
	}
	size_t count = 0;
	struct l3b_root_guard *guard = (void *)l3b_layout_guards(view->layout, &count);
	if (guard == NULL || count == 0) {
		return GO_MODULE_CONFIG_UNAVAILABLE;
	}
	const struct l3b_accepted_snapshot_read read = l3b_accepted_snapshot_acquire_once(
		view, profile, blocks, guard
	);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return GO_MODULE_CONFIG_UNAVAILABLE;
	}
	const struct l3b_accepted_snapshot_row *row = NULL;
	switch (l3b_mutation_row_named(
		read.snapshot, L3B_SNAPSHOT_MODULE_CONFIG, name, &row
	)) {
	case L3B_ROW_FOUND:
		break;
	case L3B_ROW_ABSENT:
		l3b_root_guard_release(guard);
		return go_object_gate_open(view, epoch) ?
			GO_MODULE_CONFIG_ABSENT :
			GO_MODULE_CONFIG_UNAVAILABLE;
	default:
		l3b_root_guard_release(guard);
		return GO_MODULE_CONFIG_UNAVAILABLE;
	}
	const struct l3b_module_config_record_v1 *record =
		l3b_module_config_record_resolve(
			view, profile, blocks, row->record
		);
	if (record == NULL || buffer == NULL ||
	    record->record.bytes > buffer_capacity) {
		l3b_root_guard_release(guard);
		return GO_MODULE_CONFIG_UNAVAILABLE;
	}
	// The sealed record must carry the row's own name: the row selected this
	// record by reference, and a root that binds one name's row to another
	// name's record cannot be proved, so the read is unavailable rather than
	// an attestation of the requested name.
	if (l3b_accepted_name_compare(&record->name, name) != 0) {
		l3b_root_guard_release(guard);
		return GO_MODULE_CONFIG_UNAVAILABLE;
	}
	memcpy(buffer, record, record->record.bytes);
	*out = (struct go_accepted_module_config){
		.link = *(const struct l3b_module_config_link_v1
				  *)((const uint8_t *)record +
				     record->links_offset),
		.record = row->record,
		.target_head = record->target_head,
		.incarnation = record->incarnation,
		.record_bytes = record->record.bytes,
		.export_offset = record->export_offset,
		.export_bytes = record->export_bytes,
	};
	l3b_root_guard_release(guard);
	return go_object_gate_open(view, epoch) ?
		GO_MODULE_CONFIG_FOUND :
		GO_MODULE_CONFIG_UNAVAILABLE;
}

// Prove one reference names a sealed record of this layout.
//
// The reference is resolved through the pool that owns its location, so a number
// that lies outside every object area, or inside a record that was never sealed,
// is refused. The caller gets the record's format, which is the only thing this
// layer can say about what kind of object it is.
static int
go_object_reference_sealed(
	const struct l3b_instance_view *view,
	uint64_t location,
	uint64_t identity,
	uint32_t *format,
	uint64_t *bytes
) {
	if (view == NULL || location == 0 || identity == 0) {
		return 0;
	}
	const struct l3b_arena_record *prefix =
		go_object_prefix(view, location);
	if (prefix == NULL || prefix->allocation.identity != identity ||
	    prefix->format == 0 || prefix->bytes < sizeof(*prefix)) {
		return 0;
	}
	if (format != NULL) {
		*format = prefix->format;
	}
	if (bytes != NULL) {
		*bytes = prefix->bytes;
	}

	return 1;
}

// Reserve one identity for an object that has no version yet.
//
// A create has to name its own incarnation before either record exists, and the
// incarnations and record identities come from the same sequence, so the call
// spends one number from that sequence and answers it.
static int
go_object_reserve_identity(const struct l3b_instance_view *view, uint64_t *identity) {
	if (view == NULL || view->authority == NULL || identity == NULL) {
		return 0;
	}
	const uint64_t reserved = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 1
	);
	if (reserved == 0) {
		return 0;
	}
	*identity = reserved;

	return 1;
}

// Read the writer's own monotonic clock in milliseconds.
static int
go_writer_monotonic_ms(uint64_t *now) {
	return l3b_writer_monotonic_ms(now) ? 1 : 0;
}

// Issue one create permit for this writer domain.
//
// The name is assembled here from the caller's bytes, so no Go pointer is stored
// in a C structure, and the grant is bound to this epoch, this instance and this
// publisher incarnation. The absence interval is the caller's observation, not
// something this layer derives.
static int
go_permit_issue(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t instance,
	uint64_t kind,
	const char *name,
	uint64_t name_bytes,
	uint64_t absence_start,
	uint64_t absence_end,
	uint64_t now,
	const uint8_t *entropy,
	uint8_t *token
) {
	const struct l3b_writer_domain_v1 *domain = NULL;
	struct l3b_role_arena *arena = go_object_writer_arena(
		view, profile, blocks, epoch, incarnation, &domain
	);
	if (arena == NULL || domain == NULL || name == NULL ||
	    entropy == NULL || token == NULL || name_bytes == 0 ||
	    name_bytes > sizeof(((struct l3b_accepted_name *)0)->bytes)) {
		return L3B_PERMIT_ISSUE_INVALID;
	}
	struct l3b_accepted_name accepted = {0};
	accepted.length = (uint8_t)name_bytes;
	memcpy(accepted.bytes, name, (size_t)name_bytes);
	if (!l3b_accepted_name_valid(&accepted)) {
		return L3B_PERMIT_ISSUE_INVALID;
	}

	return (int)l3b_permit_issue_at(
		arena, domain, epoch, instance, incarnation, kind, &accepted,
		absence_start, absence_end, now, entropy, token
	);
}

// Check one create permit without consuming it.
//
// The check answers exactly what consumption would answer, so a create can prove
// its admission before it spends anything and can still let the acceptance, not
// the check, make the consumption effective.
static int
go_permit_check(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t instance,
	uint64_t kind,
	const char *name,
	uint64_t name_bytes,
	const uint8_t *request,
	uint64_t request_bytes,
	uint64_t absence_start,
	uint64_t absence_end,
	uint64_t now
) {
	const struct l3b_writer_domain_v1 *domain = NULL;
	struct l3b_role_arena *arena = go_object_writer_arena(
		view, profile, blocks, epoch, incarnation, &domain
	);
	if (arena == NULL || domain == NULL || name == NULL ||
	    name_bytes == 0 ||
	    name_bytes > sizeof(((struct l3b_accepted_name *)0)->bytes)) {
		return 0;
	}
	struct l3b_accepted_name accepted = {0};
	accepted.length = (uint8_t)name_bytes;
	memcpy(accepted.bytes, name, (size_t)name_bytes);
	if (!l3b_accepted_name_valid(&accepted)) {
		return 0;
	}

	return l3b_permit_check(
		       arena, domain, request, (size_t)request_bytes, kind, &accepted,
		       instance, epoch, absence_start, absence_end, now
	       ) == L3B_PERMIT_ACCEPTED
		       ? 1
		       : 0;
}

// Resolve one sealed payload record by its exact reference.
//
// The payload is variable length, so the prefix supplies the length the exact
// resolver has to expect; the tails, the padding and the checksum are then
// proved over exactly those bytes.
static int
go_vs_payload_resolve(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t ref_location,
	uint64_t ref_identity,
	uint8_t *buffer,
	uint64_t buffer_capacity,
	uint64_t *record_bytes
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    buffer == NULL || record_bytes == NULL || ref_location == 0 ||
	    ref_identity == 0) {
		return 0;
	}
	const struct l3b_arena_record *prefix =
		go_object_prefix(view, ref_location);
	if (prefix == NULL ||
	    prefix->format != L3B_VS_PAYLOAD_RECORD_FORMAT ||
	    prefix->bytes < sizeof(struct l3b_vs_payload_v1) ||
	    prefix->bytes > buffer_capacity) {
		return 0;
	}
	const struct l3b_arena_record_expectation expected = {
		.role_block = L3B_VS_PAYLOAD_BLOCK,
		.claim_cell = L3B_VS_PAYLOAD_CLAIM,
		.arena_format = L3B_VS_PAYLOAD_ARENA_FORMAT,
		.arena_role = L3B_VS_PAYLOAD_ROLE,
		.record_format = L3B_VS_PAYLOAD_RECORD_FORMAT,
		.record_bytes = prefix->bytes,
		.record_operation = prefix->operation,
	};
	const struct l3b_allocation_ref ref = {
		.location = ref_location, .identity = ref_identity
	};
	const struct l3b_arena_record *record =
		l3b_arena_record_resolve_exact(
			view, profile, blocks, ref, &expected
		);
	if (record == NULL) {
		return 0;
	}
	const struct l3b_vs_payload_v1 *payload = (const void *)record;
	if (!l3b_vs_payload_tails_valid(payload, prefix->bytes) ||
	    payload->checksum !=
		    l3b_object_checksum(
			    (const uint8_t *)payload, prefix->bytes,
			    offsetof(struct l3b_vs_payload_v1, checksum)
		    )) {
		return 0;
	}
	memcpy(buffer, record, prefix->bytes);
	*record_bytes = prefix->bytes;

	return 1;
}
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"runtime"
	"unsafe"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ClaimModuleConfigArena claims the append-only role-5 arena for this instance.
func (m *InstanceParticipant) ClaimModuleConfigArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.L3B_MODULE_CONFIG_BLOCK,
		C.L3B_MODULE_CONFIG_BLOCK, C.L3B_MODULE_CONFIG_ARENA_FORMAT)
}

// StagedModuleConfig is the result of one local role-5 staging.
//
// The record, its exact length and the candidate's reservation come from the
// single planner run the stage already made, so the seal that follows reserves
// nothing a second time and reconstructs no reservation.
type StagedModuleConfig struct {
	Record       AllocationRef
	RecordBytes  uint64
	SnapshotPlan SnapshotAppendPlan
}

// StageModuleConfig reserves and seals a local record with an inactive head.
//
// This does not accept the operation or publish an execution target. An
// unsettled result leaves the backing intact and must not be retried.
func (m *InstanceParticipant) StageModuleConfig(
	epoch, index uint64, predecessor, version AllocationRef, config *l3bpb.ModuleConfig,
) (StagedModuleConfig, error) {
	if config == nil || index == ^uint64(0) {
		return StagedModuleConfig{}, ErrJournalRefused
	}
	if err := config.Validate(); err != nil {
		return StagedModuleConfig{}, err
	}
	// shortcut: one binding until the local profile can reserve a larger record.
	members := config.GetBindings().GetMembers()
	if len(members) != 1 || len(members[0].GetIncarnation()) != 8 {
		return StagedModuleConfig{}, ErrJournalRefused
	}
	var stage C.struct_go_module_stage
	for _, field := range []struct {
		name   string
		native *C.struct_l3b_accepted_name
	}{{config.GetName(), &stage.name}, {members[0].GetName(), &stage.link.name}} {
		if len(field.name) == 0 || len(field.name) > len(field.native.bytes) {
			return StagedModuleConfig{}, ErrJournalRefused
		}
		field.native.length = C.uint8_t(len(field.name))
		for idx := range len(field.name) {
			field.native.bytes[idx] = C.uint8_t(field.name[idx])
		}
	}
	stage.link.incarnation = C.uint64_t(binary.BigEndian.Uint64(members[0].GetIncarnation()))
	stage.link.virtual_service = nativeRef(version)
	stage.predecessor = nativeRef(predecessor)
	stage.index = C.uint64_t(index)
	export, err := l3bpb.EncodeModuleConfigExport(config)
	if err != nil {
		return StagedModuleConfig{}, err
	}
	if len(export) == 0 || uint64(len(export)) > uint64(^uint32(0)) {
		return StagedModuleConfig{}, ErrJournalRefused
	}
	var staged C.struct_go_module_config_staged
	var ownerIncarnation uint64
	var pins runtime.Pinner
	pins.Pin(&stage)
	pins.Pin(&staged)
	pins.Pin(&export[0])
	defer pins.Unpin()
	var result C.enum_go_module_stage_result
	if !m.withJournalMapping(func(view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile, blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity, incarnation C.uint64_t,
	) bool {
		ownerIncarnation = uint64(incarnation)
		result = C.go_module_config_stage(view, profile, blocks, capacity,
			C.uint64_t(epoch), incarnation, &stage, (*C.uint8_t)(unsafe.Pointer(&export[0])),
			C.uint32_t(len(export)), &staged,
		)
		return true
	}) {
		return StagedModuleConfig{}, ErrJournalRefused
	}
	if result == C.GO_MODULE_STAGE_UNSETTLED {
		return StagedModuleConfig{}, ErrModuleStageUnsettled
	}
	if result != C.GO_MODULE_STAGE_DONE {
		return StagedModuleConfig{}, ErrJournalRefused
	}
	return StagedModuleConfig{
		Record:      allocationRef(staged.record),
		RecordBytes: uint64(staged.record_bytes),
		SnapshotPlan: SnapshotAppendPlan{
			owner: m, incarnation: ownerIncarnation,
			epoch: epoch, sequence: index, operation: index + 1,
			block: AcceptedSnapshotBlockA, predecessor: predecessor,
			counts: [3]int{
				int(staged.services), int(staged.virtual_services),
				int(staged.module_configs),
			},
			start: uint64(staged.snapshot_start), end: uint64(staged.snapshot_end),
		},
	}, nil
}

// ErrModuleStageUnsettled means staging cannot prove that it left no writes.
var ErrModuleStageUnsettled = errors.New("module config stage is unsettled; retain the backing")

// ClaimVirtualServiceArena claims block 3 once for this instance.
func (m *InstanceParticipant) ClaimVirtualServiceArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.size_t(C.L3B_VS_BLOCK),
		C.size_t(C.L3B_VS_ROLE), C.uint64_t(C.L3B_VS_ARENA_FORMAT))
}

// ClaimVirtualServicePayloadArena claims block 4 once for this instance.
func (m *InstanceParticipant) ClaimVirtualServicePayloadArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.size_t(C.L3B_VS_PAYLOAD_BLOCK),
		C.size_t(C.L3B_VS_PAYLOAD_ROLE),
		C.uint64_t(C.L3B_VS_PAYLOAD_ARENA_FORMAT))
}

// ClaimSessionFrontArena claims the append-only front arena for this instance.
func (m *InstanceParticipant) ClaimSessionFrontArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.size_t(C.L3B_SESSION_FRONT_BLOCK),
		C.size_t(C.L3B_SESSION_FRONT_BLOCK), C.uint64_t(C.L3B_SESSION_FRONT_ARENA_FORMAT))
}

const (
	SessionFrontBlock      = C.L3B_SESSION_FRONT_BLOCK
	LocalSessionFrontSlots = C.L3B_SESSION_FRONT_LOCAL_SLOTS
)

// SessionFrontRecordBytes returns the checked role-6 record length.
func SessionFrontRecordBytes(slots, workers uint32) uint64 {
	return uint64(C.l3b_session_front_bytes(C.uint32_t(slots), C.uint32_t(workers)))
}

// ProveSessionFront checks the exact front linked by the sealed VS.
func (m *InstanceParticipant) ProveSessionFront(epoch uint64, version, front AllocationRef) error {
	if !m.withSnapshotMapping(func(view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile, blocks *C.struct_l3b_layout_extent,
		incarnation C.uint64_t,
	) bool {
		return bool(C.go_session_front_read(view, profile, blocks, C.uint64_t(epoch),
			incarnation, nativeRef(version), nativeRef(front), nil,
		))
	}) {
		return ErrJournalRefused
	}
	return nil
}

// LocalSessionFrontCopy is an exact one-worker copy, not a drain proof.
type LocalSessionFrontCopy struct {
	Sequence uint64
	Rows     [LocalSessionFrontSlots][C.L3B_FRONT_ROW_WORDS]uint64
}

// ReadLocalSessionFront copies a guarded FRONT linked by the supplied VS.
func (m *InstanceParticipant) ReadLocalSessionFront(
	epoch uint64, version, front AllocationRef,
) (LocalSessionFrontCopy, error) {
	var native C.struct_l3b_session_front_local_copy
	var pins runtime.Pinner
	pins.Pin(&native)
	defer pins.Unpin()
	if !m.withSnapshotMapping(func(view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile, blocks *C.struct_l3b_layout_extent,
		incarnation C.uint64_t,
	) bool {
		return bool(C.go_session_front_read(view, profile, blocks, C.uint64_t(epoch),
			incarnation, nativeRef(version), nativeRef(front), &native,
		))
	}) {
		return LocalSessionFrontCopy{}, ErrJournalRefused
	}
	result := LocalSessionFrontCopy{Sequence: uint64(native.sequence)}
	for idx := range result.Rows {
		for word := range result.Rows[idx] {
			result.Rows[idx][word] = uint64(native.rows[idx][word])
		}
	}
	return result, nil
}

// AppendSessionFront appends the front at its exact open intent and range.
func (m *InstanceParticipant) AppendSessionFront(
	epoch, index, operation, reference, owner uint64, slots uint32, expected ObjectRange,
) (AllocationRef, error) {
	var ref C.struct_l3b_allocation_ref
	var pins runtime.Pinner
	pins.Pin(&ref)
	defer pins.Unpin()
	if !m.withJournalMapping(func(view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile, blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity, incarnation C.uint64_t,
	) bool {
		return bool(C.go_session_front_append(view, profile, blocks, capacity,
			C.uint64_t(epoch), incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(reference), C.uint64_t(owner), C.uint32_t(slots),
			C.uint64_t(expected.Start), C.uint64_t(expected.End), &ref,
		))
	}) {
		return AllocationRef{}, ErrJournalRefused
	}
	return allocationRef(ref), nil
}

func (m *InstanceParticipant) claimObjectArena(
	epoch uint64, block, role C.size_t, format C.uint64_t,
) error {
	claimed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_object_arena_claim(
			view, profile, blocks, C.size_t(PublisherV2ControlplaneSlot),
			C.uint64_t(epoch), incarnation, block, C.uint32_t(role),
			format,
		) != 0
	})
	if !claimed {
		return ErrJournalRefused
	}

	return nil
}

// ObjectAppend is one append the operation plans: the intent cell it takes, the
// arena it writes and the exact length of the record.
//
// A payload step names the sealed version it replaces. That reference is not a
// free choice: the operation's accepted snapshot has to reach it through the
// service row and that service's payload, and the step's length has to be the
// length that sealed record declares.
// ObjectRange is the exact range one planned step reserved in its arena.
//
// The plan proves it before any cell is published and the append proves both ends
// of it before the arena advances, so a record can only be written where the plan
// reserved room for it.
type ObjectRange struct {
	Start uint64
	End   uint64
}

type ObjectAppend struct {
	Reference uint64
	Block     uint32
	Bytes     uint64
	// TailBytes is the export length the record will carry, and Rows is the real
	// row count of a payload. The plan proves the record's exact length from
	// them, so the reservation and the append describe the same range.
	TailBytes   uint64
	Rows        uint64
	Predecessor AllocationRef
}

// PlanObjectAppends proves the whole plan and then publishes every reservation.
//
// The answer carries the exact range of every object step and the exact range of the
// accepted snapshot this operation will seal, so the two writes that become one
// accepted transition are both reserved here, before the first shared change, and both
// prove their ends against this answer before they spend an identity or move a cursor.
// A plan of no object steps reserves the snapshot alone.
//
// It runs before the first shared change. Every entry is checked against its own
// arena with the cursor the earlier entries of that area leave, so the exact
// lengths and the room of all planned records are proved, every reference is
// proved unique and every intent cell is proved free. A plan that does not fit,
// or that names one cell twice, publishes nothing; a stop between two
// publications leaves the earlier cells OPEN with their own area and start
// cursor, which is a verifiable reservation.
//
// The intent format names the area and the start cursor but has no length word.
// Block 3 needs none: that arena accepts exactly one record size, so the length
// is proved by the sealed format. A payload step takes its exact length from the
// sealed chain of the current accepted snapshot: the service row names the sealed
// service, the service names its payload, and that sealed payload declares the
// length the step must have. The append repeats the same proof under the same
// lock, so the reservation and the write cannot disagree. A chain that does not
// resolve refuses the step before anything is reserved: the arena extent is
// capacity, not the reserved length, and an undetermined tail is kept only for an
// interrupted outcome, never used as permission to write.
func (m *InstanceParticipant) PlanObjectAppends(
	epoch, index, operation uint64, snapshot AllocationRef, target uint64,
	snapshotBlock uint32, services, versions, configs int,
	identityBudget uint64,
	plan []ObjectAppend,
) ([]ObjectRange, SnapshotAppendPlan, error) {
	counts := [3]int{services, versions, configs}
	for _, count := range counts {
		if count < 0 || uint64(count) > uint64(^uint32(0)) {
			return nil, SnapshotAppendPlan{}, ErrJournalRefused
		}
	}
	var entries unsafe.Pointer
	if len(plan) != 0 {
		entries = C.malloc(C.size_t(len(plan)) * C.size_t(C.sizeof_struct_go_object_append))
		if entries == nil {
			return nil, SnapshotAppendPlan{}, ErrJournalRefused
		}
		defer C.free(entries)
	}
	ranges := make([]C.uint64_t, len(plan)*2)
	var snapshotStart, snapshotEnd C.uint64_t
	var ownerIncarnation uint64
	var pins runtime.Pinner
	if len(ranges) != 0 {
		pins.Pin(&ranges[0])
	}
	pins.Pin(&snapshotStart)
	pins.Pin(&snapshotEnd)
	defer pins.Unpin()
	var rangesPointer *C.uint64_t
	if len(ranges) != 0 {
		rangesPointer = &ranges[0]
	}
	native := unsafe.Slice(
		(*C.struct_go_object_append)(entries), len(plan),
	)
	for at, entry := range plan {
		native[at].reference = C.uint64_t(entry.Reference)
		native[at].block = C.uint64_t(entry.Block)
		native[at].bytes = C.uint64_t(entry.Bytes)
		native[at].tail_bytes = C.uint64_t(entry.TailBytes)
		native[at].rows = C.uint64_t(entry.Rows)
		native[at].predecessor = nativeRef(entry.Predecessor)
	}
	planned := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		ownerIncarnation = uint64(incarnation)
		return C.go_object_plan(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			nativeRef(snapshot), C.uint64_t(target),
			(*C.struct_go_object_append)(entries), C.uint64_t(len(plan)), nil,
			C.size_t(snapshotBlock),
			C.uint32_t(services), C.uint32_t(versions),
			C.uint32_t(configs), C.uint64_t(identityBudget),
			rangesPointer, C.uint64_t(len(ranges)),
			&snapshotStart, &snapshotEnd,
		) != 0
	})
	if !planned {
		return nil, SnapshotAppendPlan{}, ErrJournalRefused
	}
	reserved := make([]ObjectRange, len(plan))
	for at := range reserved {
		reserved[at] = ObjectRange{
			Start: uint64(ranges[at*2]),
			End:   uint64(ranges[at*2+1]),
		}
	}

	return reserved, SnapshotAppendPlan{
		owner: m, incarnation: ownerIncarnation,
		epoch: epoch, sequence: index, operation: operation,
		block: snapshotBlock, predecessor: snapshot, counts: counts,
		start: uint64(snapshotStart), end: uint64(snapshotEnd),
	}, nil
}

// AppendVirtualServiceRecord appends one immutable version under its published
// reservation and answers its reference.
//
// The record is written by C in this arena cell; Go passes the semantic fields,
// so no byte image is copied into the mapping from this side.
func (m *InstanceParticipant) AppendVirtualServiceRecord(
	epoch, index, operation, reference uint64, record VirtualServiceRecord,
	expected ObjectRange,
) (AllocationRef, error) {
	var ref AllocationRef
	// The identity is the arena's, never the caller's: a record that arrives
	// with one already set would claim a cell it was not given.
	if record.Allocation != 0 || record.Operation != 0 {
		return ref, ErrJournalRefused
	}
	if record.Name == "" {
		return ref, errors.New("virtual service record requires a name")
	}
	name := []byte(record.Name)
	if len(name) > 79 {
		return ref, errors.New("virtual service record name exceeds the canonical bound")
	}
	var location, identity C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&name[0])
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	appended := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		var fields C.struct_l3b_vs_record_fields
		C.memset(unsafe.Pointer(&fields), 0, C.sizeof_struct_l3b_vs_record_fields)
		fields.predecessor.location = C.uint64_t(record.Predecessor.Location)
		fields.predecessor.identity = C.uint64_t(record.Predecessor.Identity)
		fields.incarnation = C.uint64_t(record.Incarnation)
		fields.service.location = C.uint64_t(record.Service.Location)
		fields.service.identity = C.uint64_t(record.Service.Identity)
		fields.service_incarnation = C.uint64_t(record.ServiceIncarnation)
		fields.payload.location = C.uint64_t(record.Payload.Location)
		fields.payload.identity = C.uint64_t(record.Payload.Identity)
		fields.session_front.location = C.uint64_t(record.SessionFront.Location)
		fields.session_front.identity = C.uint64_t(record.SessionFront.Identity)
		fields.session_back.location = C.uint64_t(record.SessionBack.Location)
		fields.session_back.identity = C.uint64_t(record.SessionBack.Identity)
		fields.health.location = C.uint64_t(record.Health.Location)
		fields.health.identity = C.uint64_t(record.Health.Identity)
		fields.wlc.location = C.uint64_t(record.WLC.Location)
		fields.wlc.identity = C.uint64_t(record.WLC.Identity)
		fields.counters.location = C.uint64_t(record.Counters.Location)
		fields.counters.identity = C.uint64_t(record.Counters.Identity)
		fields.cleanup.location = C.uint64_t(record.Cleanup.Location)
		fields.cleanup.identity = C.uint64_t(record.Cleanup.Identity)
		fields.chain_generation = C.uint64_t(record.ChainGeneration)
		fields.accepted_slots = C.uint32_t(record.AcceptedSlots)

		return C.go_vs_record_append(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(reference), &fields,
			(*C.char)(unsafe.Pointer(&name[0])), C.uint64_t(len(name)),
			C.uint64_t(expected.Start), C.uint64_t(expected.End),
			&location, &identity,
		) != 0
	})
	if !appended {
		return ref, ErrJournalRefused
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

// AppendVirtualServicePayload appends the export and the native real state under
// its published reservation and answers the reference of the new payload record.
//
// The exact length is not the caller's: the operation's accepted snapshot has to
// reach the named predecessor through its service row and that service's payload,
// and the record has to have exactly the length that sealed predecessor declares.
// The same proof runs in the plan, so the reservation and the write agree.
func (m *InstanceParticipant) AppendVirtualServicePayload(
	epoch, index, operation, reference uint64, snapshot AllocationRef,
	target uint64, payload VirtualServicePayload, expected ObjectRange,
) (AllocationRef, error) {
	var ref AllocationRef
	if payload.Allocation != 0 || payload.Operation != 0 {
		return ref, ErrJournalRefused
	}
	rows := make([]C.struct_l3b_vs_real_state_row, len(payload.Rows))
	for index, row := range payload.Rows {
		rows[index].incarnation = C.uint64_t(row.Incarnation)
		rows[index].configured_weight = C.uint32_t(row.ConfiguredWeight)
		if row.AdminEnabled {
			rows[index].admin_enabled = 1
		}
	}
	var export *C.uint8_t
	if len(payload.Export) > 0 {
		export = (*C.uint8_t)(unsafe.Pointer(&payload.Export[0]))
	}
	var rowPointer *C.struct_l3b_vs_real_state_row
	if len(rows) > 0 {
		rowPointer = &rows[0]
	}
	var location, identity C.uint64_t
	var pins runtime.Pinner
	if len(payload.Export) > 0 {
		pins.Pin(&payload.Export[0])
	}
	if len(rows) > 0 {
		pins.Pin(&rows[0])
	}
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	appended := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_vs_payload_append(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(reference), nativeRef(snapshot), C.uint64_t(target),
			C.uint64_t(payload.Predecessor.Location),
			C.uint64_t(payload.Predecessor.Identity),
			C.uint64_t(payload.OwnerIncarnation),
			export, C.uint64_t(len(payload.Export)),
			rowPointer, C.uint64_t(len(rows)),
			C.uint64_t(expected.Start), C.uint64_t(expected.End),
			&location, &identity,
		) != 0
	})
	if !appended {
		return ref, ErrJournalRefused
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

// ResolveVirtualServiceRecord reads one sealed version by its exact reference.
func (m *InstanceParticipant) ResolveVirtualServiceRecord(
	ref AllocationRef,
) (VirtualServiceRecord, error) {
	var record VirtualServiceRecord
	buffer := make([]byte, VirtualServiceRecordBytes)
	var pins runtime.Pinner
	pins.Pin(&buffer[0])
	defer pins.Unpin()
	resolved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_vs_record_resolve(
			view, profile, blocks, C.uint64_t(ref.Location),
			C.uint64_t(ref.Identity), (*C.uint8_t)(unsafe.Pointer(&buffer[0])),
		) != 0
	})
	if !resolved {
		return record, ErrJournalRefused
	}

	return ParseVirtualServiceRecord(buffer)
}

// ResolveVirtualServicePayload reads one sealed payload by its exact reference.
//
// The length is the record's own, proved by the exact resolver and the tail
// geometry; the buffer is the block extent, so a record larger than the block it
// lives in is refused rather than truncated.
func (m *InstanceParticipant) ResolveVirtualServicePayload(
	ref AllocationRef,
) (VirtualServicePayload, error) {
	var payload VirtualServicePayload
	var raw []byte
	resolved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		extent := C.size_t(VirtualServicePayloadBlock)
		capacityBytes := uint64(C.go_object_block_bytes(blocks, extent))
		if capacityBytes == 0 {
			return false
		}
		buffer := make([]byte, int(capacityBytes))
		var size C.uint64_t
		var inner runtime.Pinner
		inner.Pin(&buffer[0])
		inner.Pin(&size)
		defer inner.Unpin()
		if C.go_vs_payload_resolve(
			view, profile, blocks, C.uint64_t(ref.Location),
			C.uint64_t(ref.Identity), (*C.uint8_t)(unsafe.Pointer(&buffer[0])),
			C.uint64_t(len(buffer)), &size,
		) == 0 {
			return false
		}
		raw = buffer[:int(size)]

		return true
	})
	if !resolved {
		return payload, ErrJournalRefused
	}

	return ParseVirtualServicePayload(raw)
}

// ObjectArenaHeaderBytes is the role arena header every object block starts
// with: the arena record of l3b_arena.h, taken from the C size, not retyped.
const ObjectArenaHeaderBytes = uint64(C.sizeof_struct_l3b_role_arena)

// maxObjectArenaBytes is the widest extent a role arena can store: the arena
// keeps its length in a uint32, so a larger block is truncated rather than
// refused anywhere else.
const maxObjectArenaBytes = uint64(^uint32(0))

// VirtualServiceArenaBytes is the block-3 extent that holds the given number of
// immutable virtual service versions.
//
// This is a capacity condition, not a chosen startup figure: the caller passes
// the number of versions it intends to retain and reserve, and the answer says
// whether that fits a role arena at all.
func VirtualServiceArenaBytes(versions uint64) (uint64, bool) {
	if versions == 0 ||
		versions > (maxObjectArenaBytes-ObjectArenaHeaderBytes)/VirtualServiceRecordBytes {
		return 0, false
	}

	return ObjectArenaHeaderBytes + versions*VirtualServiceRecordBytes, true
}

// VirtualServicePayloadShape is what one payload version needs: the frozen
// export length and the number of real-state rows.
type VirtualServicePayloadShape struct {
	ExportBytes uint64
	RealCount   uint64
}

// VirtualServicePayloadRecordBytes is the exact length one payload version
// costs.
//
// It is the geometry the writer checks: the fixed header and the export, the
// zero padding up to the row tail, and one 16-byte row per real. The length is
// always a multiple of the arena alignment.
func VirtualServicePayloadRecordBytes(shape VirtualServicePayloadShape) (uint64, bool) {
	if shape.ExportBytes > maxObjectArenaBytes-VirtualServicePayloadBytes {
		return 0, false
	}
	rowOffset := (VirtualServicePayloadBytes + shape.ExportBytes + 7) &^ 7
	if shape.RealCount > (maxObjectArenaBytes-rowOffset)/RealStateRowBytes {
		return 0, false
	}

	return rowOffset + shape.RealCount*RealStateRowBytes, true
}

// VirtualServicePayloadArenaBytes is the block-4 extent for the given payload
// shapes.
//
// Each version costs exactly VirtualServicePayloadRecordBytes, so the answer
// follows the same geometry the writer and the reservation plan use. The u32
// bound is proved per record and for the total before any arena exists.
func VirtualServicePayloadArenaBytes(shapes []VirtualServicePayloadShape) (uint64, bool) {
	total := ObjectArenaHeaderBytes
	for _, shape := range shapes {
		record, ok := VirtualServicePayloadRecordBytes(shape)
		if !ok || record > maxObjectArenaBytes-total {
			return 0, false
		}
		total += record
	}

	return total, true
}

// PolicyCounterRow is one worker and journal pair a counter catalogue names.
type PolicyCounterRow struct {
	Worker  uint64
	Journal uint64
}

// RosterSnapshot is the exact dataplane roster a counter catalogue is bound to.
//
// The rows are the pairs the launch composed, in its order, and the reference is
// the permanent claim of block 7. A roster whose rows are not complete is refused
// rather than filled with zeros: the journal of a row is what the launch wrote
// there, and this tree has no other trustworthy source for it. The dataplane
// currently records the worker and leaves the journal at zero, because the launch
// mapping owns that value, so on that path this call refuses before the create
// opens anything.
type RosterSnapshot struct {
	Roster      AllocationRef
	Incarnation uint64
	Epoch       uint64
	Rows        []PolicyCounterRow
}

// RosterSnapshot reads the roster of the dataplane participant of this epoch.
func (m *InstanceParticipant) RosterSnapshot(
	epoch uint64,
) (RosterSnapshot, error) {
	var snapshot RosterSnapshot
	rows := make([]C.struct_l3b_policy_counter_row, C.L3B_POLICY_COUNTERS_MAX_WORKERS)
	var incarnation, rosterEpoch C.uint64_t
	var roster C.struct_l3b_allocation_ref
	var pins runtime.Pinner
	pins.Pin(&rows[0])
	pins.Pin(&incarnation)
	pins.Pin(&rosterEpoch)
	pins.Pin(&roster)
	defer pins.Unpin()
	var count uint64
	read := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		_ *C.struct_l3b_block11_capacity,
		_ C.uint64_t,
	) bool {
		count = uint64(C.go_roster_snapshot(
			view, profile, blocks, C.uint64_t(epoch), &rows[0],
			C.uint64_t(len(rows)), &incarnation, &rosterEpoch, &roster,
		))

		return count != 0
	})
	if !read {
		return snapshot, ErrJournalRefused
	}
	snapshot = RosterSnapshot{
		Roster:      AllocationRef{Location: uint64(roster.location), Identity: uint64(roster.identity)},
		Incarnation: uint64(incarnation),
		Epoch:       uint64(rosterEpoch),
		Rows:        make([]PolicyCounterRow, count),
	}
	for at := uint64(0); at < count; at++ {
		snapshot.Rows[at] = PolicyCounterRow{
			Worker:  uint64(rows[at].worker),
			Journal: uint64(rows[at].journal),
		}
	}

	return snapshot, nil
}

// ClaimServicePolicyArena claims block 1 once for this instance.
func (m *InstanceParticipant) ClaimServicePolicyArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.size_t(C.L3B_SERVICE_POLICY_BLOCK),
		C.size_t(C.L3B_SERVICE_POLICY_ROLE),
		C.uint64_t(C.L3B_SERVICE_POLICY_ARENA_FORMAT))
}

// ClaimPolicyCountersArena claims block 10 once for this instance.
func (m *InstanceParticipant) ClaimPolicyCountersArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.size_t(C.L3B_POLICY_COUNTERS_BLOCK),
		C.size_t(C.L3B_POLICY_COUNTERS_ROLE),
		C.uint64_t(C.L3B_POLICY_COUNTERS_ARENA_FORMAT))
}

// AppendServicePolicy appends one compiled empty policy under its reservation.
//
// The frame is the canonical frame of the exact F30 the service record will name,
// already compared with it; this call writes it as the immutable policy of the
// given service incarnation.
func (m *InstanceParticipant) AppendServicePolicy(
	epoch, index, operation, reference, incarnation uint64,
	frame []byte, expected ObjectRange,
) (AllocationRef, error) {
	var ref AllocationRef
	if len(frame) == 0 {
		return ref, ErrJournalRefused
	}
	if !IsEmptyPolicyFrame(frame) {
		return ref, ErrPolicyFrameNotEmpty
	}
	var location, identity C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&frame[0])
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	appended := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		native C.uint64_t,
	) bool {
		return C.go_service_policy_append(
			view, profile, blocks, capacity, C.uint64_t(epoch), native,
			C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(reference), C.uint64_t(incarnation),
			(*C.uint8_t)(unsafe.Pointer(&frame[0])),
			C.uint64_t(len(frame)),
			C.uint64_t(expected.Start), C.uint64_t(expected.End),
			&location, &identity,
		) != 0
	})
	if !appended {
		return ref, ErrJournalRefused
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

// AppendPolicyCounters appends the catalogue that binds one policy to one roster.
func (m *InstanceParticipant) AppendPolicyCounters(
	epoch, index, operation, reference, incarnation uint64,
	policy AllocationRef, roster RosterSnapshot, expected ObjectRange,
) (AllocationRef, error) {
	var ref AllocationRef
	if len(roster.Rows) == 0 || roster.Roster.Identity == 0 {
		return ref, ErrRosterUnproven
	}
	rows := make([]C.struct_l3b_policy_counter_row, len(roster.Rows))
	for at, row := range roster.Rows {
		rows[at].worker = C.uint64_t(row.Worker)
		rows[at].journal = C.uint64_t(row.Journal)
	}
	var location, identity C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&rows[0])
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	appended := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		native C.uint64_t,
	) bool {
		return C.go_policy_counters_append(
			view, profile, blocks, capacity, C.uint64_t(epoch), native,
			C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(reference), C.uint64_t(incarnation),
			nativeRef(policy), nativeRef(roster.Roster),
			C.uint64_t(roster.Incarnation), C.uint64_t(roster.Epoch),
			&rows[0], C.uint64_t(len(rows)),
			C.uint64_t(expected.Start), C.uint64_t(expected.End),
			&location, &identity,
		) != 0
	})
	if !appended {
		return ref, ErrJournalRefused
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

// ClaimServiceArena claims block 2 once for this instance.
func (m *InstanceParticipant) ClaimServiceArena(epoch uint64) error {
	return m.claimObjectArena(epoch, C.size_t(C.L3B_SERVICE_BLOCK),
		C.size_t(C.L3B_SERVICE_ROLE), C.uint64_t(C.L3B_SERVICE_ARENA_FORMAT))
}

// AppendServiceRecord appends one immutable service version under its published
// reservation and answers its reference.
//
// The export is the version-1 service body, byte for byte, and it is never empty:
// the record has to be readable back as the accepted service it describes. The
// identity and the operation are never the caller's.
func (m *InstanceParticipant) AppendServiceRecord(
	epoch, index, operation, reference uint64, record ServiceRecord,
	expected ObjectRange,
) (AllocationRef, error) {
	var ref AllocationRef
	if record.Allocation != 0 || record.Operation != 0 {
		return ref, ErrJournalRefused
	}
	if record.Name == "" {
		return ref, errors.New("service record requires a name")
	}
	name := []byte(record.Name)
	if len(name) > 79 {
		return ref, errors.New("service record name exceeds the canonical bound")
	}
	if len(record.Export) == 0 {
		return ref, errors.New("service record requires an export")
	}
	var location, identity C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&name[0])
	pins.Pin(&record.Export[0])
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	appended := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_service_append(
			view, profile, blocks, capacity, C.uint64_t(epoch),
			incarnation, C.uint64_t(index), C.uint64_t(operation),
			C.uint64_t(reference), nativeRef(record.Predecessor),
			C.uint64_t(record.Incarnation),
			(*C.char)(unsafe.Pointer(&name[0])), C.uint64_t(len(name)),
			nativeRef(record.CompiledPolicy),
			nativeRef(record.PolicyCounters),
			(*C.uint8_t)(unsafe.Pointer(&record.Export[0])),
			C.uint64_t(len(record.Export)),
			C.uint64_t(expected.Start), C.uint64_t(expected.End),
			&location, &identity,
		) != 0
	})
	if !appended {
		return ref, ErrJournalRefused
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

// AcceptedServicePolicy contains only copied identities and references.
type AcceptedServicePolicy struct {
	Incarnation uint64
	Token       MutationToken
	Policy      AllocationRef
	Counters    AllocationRef
}

// ReadAcceptedServicePolicy proves the native policy pair of one accepted Service.
//
// A false found result without an error means the sealed inventory lacks the name.
func (m *InstanceParticipant) ReadAcceptedServicePolicy(epoch uint64, name string) (AcceptedServicePolicy, bool, error) {
	var nativeName C.struct_l3b_accepted_name
	if len(name) == 0 || len(name) > len(nativeName.bytes) {
		return AcceptedServicePolicy{}, false, ErrJournalRefused
	}
	nativeName.length = C.uint8_t(len(name))
	for idx := range len(name) {
		nativeName.bytes[idx] = C.uint8_t(name[idx])
	}
	var result C.struct_go_accepted_service_policy
	var status C.enum_go_service_policy_read_result
	var pins runtime.Pinner
	pins.Pin(&nativeName)
	pins.Pin(&result)
	defer pins.Unpin()
	if !m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		status = C.go_accepted_service_policy_read(view, profile, blocks,
			C.uint64_t(epoch), incarnation, &nativeName, &result,
		)
		return true
	}) || status == C.GO_SERVICE_POLICY_UNAVAILABLE {
		return AcceptedServicePolicy{}, false, ErrJournalRefused
	}
	if status == C.GO_SERVICE_POLICY_ABSENT {
		return AcceptedServicePolicy{}, false, nil
	}
	if status != C.GO_SERVICE_POLICY_FOUND {
		return AcceptedServicePolicy{}, false, ErrJournalRefused
	}
	return AcceptedServicePolicy{
		Incarnation: uint64(result.incarnation),
		Token:       MutationToken{Epoch: epoch, Identity: uint64(result.identity)},
		Policy:      allocationRef(result.policy),
		Counters:    allocationRef(result.counters),
	}, true, nil
}

// AcceptedModuleConfigLink is the one binding an accepted record carries.
type AcceptedModuleConfigLink struct {
	Name           string
	Incarnation    uint64
	VirtualService AllocationRef
}

// AcceptedModuleConfig is the proved content of one accepted ModuleConfig.
//
// The incarnation is the record's own, the token context is the row's record
// identity, and the link, the head reference and the export bytes are copies
// of the sealed role-5 record.
type AcceptedModuleConfig struct {
	Incarnation uint64
	Token       MutationToken
	Record      AllocationRef
	TargetHead  AllocationRef
	Link        AcceptedModuleConfigLink
	RecordBytes uint64
	Export      []byte
}

// ReadAcceptedModuleConfig proves the native role-5 record of one accepted
// ModuleConfig.
//
// A false found result without an error means the sealed inventory lacks the name.
func (m *InstanceParticipant) ReadAcceptedModuleConfig(
	epoch uint64, name string,
) (AcceptedModuleConfig, bool, error) {
	var nativeName C.struct_l3b_accepted_name
	if len(name) == 0 || len(name) > len(nativeName.bytes) {
		return AcceptedModuleConfig{}, false, ErrJournalRefused
	}
	nativeName.length = C.uint8_t(len(name))
	for idx := range len(name) {
		nativeName.bytes[idx] = C.uint8_t(name[idx])
	}
	var result C.struct_go_accepted_module_config
	var status C.enum_go_module_config_read_result
	var pins runtime.Pinner
	pins.Pin(&nativeName)
	pins.Pin(&result)
	defer pins.Unpin()
	var raw []byte
	if !m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		// The buffer is the provisioned role-5 extent, so a record larger
		// than the block it lives in is refused rather than truncated.
		capacityBytes := uint64(C.go_object_block_bytes(
			blocks, C.L3B_MODULE_CONFIG_BLOCK,
		))
		if capacityBytes == 0 {
			return false
		}
		buffer := make([]byte, int(capacityBytes))
		var inner runtime.Pinner
		inner.Pin(&buffer[0])
		defer inner.Unpin()
		status = C.go_accepted_module_config_read(view, profile, blocks,
			C.uint64_t(epoch), incarnation, &nativeName,
			(*C.uint8_t)(unsafe.Pointer(&buffer[0])), C.uint64_t(len(buffer)),
			&result,
		)
		if status == C.GO_MODULE_CONFIG_FOUND {
			raw = buffer[:int(result.record_bytes)]
		}

		return true
	}) || status == C.GO_MODULE_CONFIG_UNAVAILABLE {
		// A read whose guard or epoch cannot be proved is unavailable, never a
		// known refusal the caller may retry.
		return AcceptedModuleConfig{}, false, ErrJournalUnavailable
	}
	if status == C.GO_MODULE_CONFIG_ABSENT {
		return AcceptedModuleConfig{}, false, nil
	}
	if status != C.GO_MODULE_CONFIG_FOUND || raw == nil {
		return AcceptedModuleConfig{}, false, ErrJournalRefused
	}
	linkName := make([]byte, int(result.link.name.length))
	for idx := range linkName {
		linkName[idx] = byte(result.link.name.bytes[idx])
	}
	export := append(
		[]byte(nil),
		raw[int(result.export_offset):int(result.export_offset)+int(result.export_bytes)]...,
	)
	return AcceptedModuleConfig{
		Incarnation: uint64(result.incarnation),
		Token:       MutationToken{Epoch: epoch, Identity: uint64(result.record.identity)},
		Record:      allocationRef(result.record),
		TargetHead:  allocationRef(result.target_head),
		Link: AcceptedModuleConfigLink{
			Name:           string(linkName),
			Incarnation:    uint64(result.link.incarnation),
			VirtualService: allocationRef(result.link.virtual_service),
		},
		RecordBytes: uint64(result.record_bytes),
		Export:      export,
	}, true, nil
}

// ResolveServiceRecord reads one sealed service record by its exact reference.
func (m *InstanceParticipant) ResolveServiceRecord(ref AllocationRef,
) (ServiceRecord, error) {
	var record ServiceRecord
	var bytes C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&bytes)
	defer pins.Unpin()
	probed := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_service_resolve(
			view, profile, blocks, C.uint64_t(ref.Location),
			C.uint64_t(ref.Identity), nil, 0, &bytes,
		) != 0
	})
	if !probed || bytes == 0 {
		return record, ErrJournalRefused
	}
	buffer := make([]byte, int(bytes))
	var written C.uint64_t
	pins.Pin(&buffer[0])
	pins.Pin(&written)
	resolved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_service_resolve(
			view, profile, blocks, C.uint64_t(ref.Location),
			C.uint64_t(ref.Identity), (*C.uint8_t)(unsafe.Pointer(&buffer[0])),
			C.uint64_t(len(buffer)), &written,
		) != 0
	})
	// The copy path fills the buffer the probe proved; the resolver writes the
	// length only for a caller that asked without a buffer, so the length here is
	// the probed one, not a second output.
	if !resolved {
		return record, ErrJournalRefused
	}

	return ParseServiceRecord(buffer)
}

// ReserveObjectIdentity spends one identity from the instance sequence.
//
// A create names its incarnation before its first record exists, and the record
// identities come from the same sequence, so the number it takes here cannot
// collide with one an append assigns later.
func (m *InstanceParticipant) ReserveObjectIdentity() (uint64, error) {
	var identity C.uint64_t
	// Every Go pointer handed to C is pinned for the call, as the conventions
	// require; pinning the view and the profile does not cover this buffer.
	var pins runtime.Pinner
	pins.Pin(&identity)
	defer pins.Unpin()
	reserved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_object_reserve_identity(view, &identity) != 0
	})
	if !reserved || uint64(identity) == 0 {
		return 0, ErrJournalRefused
	}

	return uint64(identity), nil
}

// MonotonicMilliseconds reads the writer's own monotonic clock.
func MonotonicMilliseconds() (uint64, error) {
	var now C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&now)
	defer pins.Unpin()
	if C.go_writer_monotonic_ms(&now) == 0 || uint64(now) == 0 {
		return 0, ErrJournalRefused
	}

	return uint64(now), nil
}

// Permit token geometry, taken from the writer header so the two cannot drift.
const (
	PermitTokenBytes   = 32
	PermitEntropyBytes = 28
)

// PermitKind is one catalogue kind a permit can be issued for.
//
// The numbers are the catalogue kinds, so a grant cannot be spent on another
// kind by a mismatched request.
type PermitKind uint64

const (
	PermitKindService        PermitKind = 1
	PermitKindVirtualService PermitKind = 2
	PermitKindModuleConfig   PermitKind = 3
)

// PermitLifetimeMilliseconds is how long one issued grant stays valid.
const PermitLifetimeMilliseconds uint64 = 300000

// IssuePermit issues one create permit for this writer domain.
//
// The absence interval is the caller's observation of the name being absent; the
// grant is bound to it, so an acceptance fences every grant of an earlier
// interval. Entropy is the caller's CSPRNG output and supplies the token bytes
// that are not the slot.
func (m *InstanceParticipant) IssuePermit(
	epoch, instance uint64,
	kind PermitKind,
	name string,
	absenceStart, absenceEnd, now uint64,
	entropy []byte,
) ([]byte, error) {
	if name == "" || len(entropy) != PermitEntropyBytes {
		return nil, ErrJournalRefused
	}
	raw := []byte(name)
	token := make([]byte, PermitTokenBytes)
	var pins runtime.Pinner
	pins.Pin(&raw[0])
	pins.Pin(&token[0])
	defer pins.Unpin()
	issued := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		entropyBuffer := make([]byte, len(entropy))
		copy(entropyBuffer, entropy)
		// The entropy buffer is local to this call, so it is pinned here and
		// released when the mapping ends.
		var entropyPins runtime.Pinner
		entropyPins.Pin(&entropyBuffer[0])
		defer entropyPins.Unpin()

		return C.go_permit_issue(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			C.uint64_t(instance), C.uint64_t(kind),
			(*C.char)(unsafe.Pointer(&raw[0])), C.uint64_t(len(raw)),
			C.uint64_t(absenceStart), C.uint64_t(absenceEnd),
			C.uint64_t(now), (*C.uint8_t)(unsafe.Pointer(&entropyBuffer[0])),
			(*C.uint8_t)(unsafe.Pointer(&token[0])),
		) == C.int(C.L3B_PERMIT_ISSUED)
	})
	if !issued {
		return nil, ErrJournalRefused
	}

	return token, nil
}

// ProveObjectReference proves one reference names a sealed record of this layout
// and answers that record's format.
//
// A reference is a number pair, so nothing about the object it names can be
// assumed: it is resolved through the pool that owns its location, and a value
// outside every object area, or inside a record that was never sealed, is refused.
func (m *InstanceParticipant) ProveObjectReference(
	ref AllocationRef,
) (uint32, error) {
	if ref.Location == 0 || ref.Identity == 0 {
		return 0, ErrJournalRefused
	}
	var format C.uint32_t
	var pins runtime.Pinner
	pins.Pin(&format)
	defer pins.Unpin()
	proved := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_object_reference_sealed(
			view, C.uint64_t(ref.Location), C.uint64_t(ref.Identity),
			&format, nil,
		) != 0
	})
	if !proved {
		return 0, ErrJournalRefused
	}

	return uint32(format), nil
}

// CheckPermit answers whether one create permit is a live grant for this create.
//
// Nothing is written: the create proves its admission here, reserves its whole
// plan, and the acceptance decides it again on its own boundary. A refusal here
// leaves the grant untouched.
func (m *InstanceParticipant) CheckPermit(
	epoch, instance uint64,
	kind PermitKind,
	name string,
	request []byte,
	absenceStart, absenceEnd, now uint64,
) error {
	if name == "" || len(request) != PermitTokenBytes {
		return ErrJournalRefused
	}
	raw := []byte(name)
	var pins runtime.Pinner
	pins.Pin(&raw[0])
	pins.Pin(&request[0])
	defer pins.Unpin()
	accepted := m.withJournalMapping(func(
		view *C.struct_l3b_instance_view,
		profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent,
		capacity *C.struct_l3b_block11_capacity,
		incarnation C.uint64_t,
	) bool {
		return C.go_permit_check(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			C.uint64_t(instance), C.uint64_t(kind),
			(*C.char)(unsafe.Pointer(&raw[0])), C.uint64_t(len(raw)),
			(*C.uint8_t)(unsafe.Pointer(&request[0])),
			C.uint64_t(len(request)),
			C.uint64_t(absenceStart), C.uint64_t(absenceEnd),
			C.uint64_t(now),
		) != 0
	})
	if !accepted {
		return ErrJournalRefused
	}

	return nil
}
