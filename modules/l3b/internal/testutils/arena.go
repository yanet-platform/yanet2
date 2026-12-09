package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>

#include "modules/l3b/dataplane/l3b_arena.h"

enum l3b_arena_test_mutation {
	L3B_ARENA_VALID,
	L3B_ARENA_BOOTSTRAP,
	L3B_ARENA_BLOCK_SEVEN,
	L3B_ARENA_WRONG_ROLE,
	L3B_ARENA_WRONG_CELL,
	L3B_ARENA_UNCLAIMED,
	L3B_ARENA_WRONG_IDENTITY,
	L3B_ARENA_WRONG_FORMAT,
	L3B_ARENA_WRONG_BYTES,
	L3B_ARENA_BAD_FRONTIERS,
	L3B_ARENA_WRONG_GUARD,
	L3B_ARENA_WRONG_RECORD_OFFSET,
	L3B_ARENA_MISALIGNED_RECORD,
	L3B_ARENA_RECORD_OUT_OF_BOUNDS,
	L3B_ARENA_WRONG_RECORD_IDENTITY,
	L3B_ARENA_WRONG_RECORD_FORMAT,
	L3B_ARENA_WRONG_RECORD_BYTES,
	L3B_ARENA_WRONG_RECORD_OPERATION,
};

static bool l3b_test_arena_record_resolve(enum l3b_arena_test_mutation mutation) {
	const uint64_t arena_format = UINT64_C(0x4152454e41000001);
	const uint32_t arena_role = 5;
	const uint32_t record_format = UINT32_C(0x52454331);
	const uint64_t record_operation = 300;
	struct l3b_instance_profile profile;
	const struct l3b_instance_capacity capacity = {
		.participants = 1,
		.guards = 1,
		.blocks = 9,
		.payload_bytes = 9 * 128,
		.claims_per_participant = 9,
	};
	const uint8_t digest[L3B_LAYOUT_DIGEST_BYTES] = {1};
	if (!l3b_instance_profile_make(&profile, 42, digest, capacity)) {
		return false;
	}
	struct l3b_layout_extent blocks[9];
	for (size_t idx = 0; idx < 9; ++idx) {
		blocks[idx] = (struct l3b_layout_extent){
			profile.layout.pools.offset + idx * 128, 128
		};
	}
	void *mapping = calloc(1, profile.mapping_bytes);
	if (mapping == NULL) {
		return false;
	}
	struct l3b_layout_header *layout =
		l3b_layout_begin(mapping, profile.mapping_bytes, &profile.layout);
	struct l3b_instance_view view =
		l3b_instance_view(layout, profile.participants);
	struct l3b_instance_pool_spec pool_spec = {&profile, blocks};
	if (layout == NULL || view.layout == NULL ||
	    !l3b_instance_initialize_pool(&view, &pool_spec)) {
		free(mapping);
		return false;
	}

	struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(layout, &profile, blocks);
	const uint64_t claim_location =
		l3b_instance_claim_location(&profile, 0, 0);
	struct l3b_pool_claim *claim = (void *)l3b_pool_claim_record(
		pool, claim_location
	);
	struct l3b_root_guard *guard = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_ROSTER,
		layout->roster.offset,
		sizeof(*guard),
		_Alignof(struct l3b_root_guard)
	);
	struct l3b_role_arena *arena = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_POOLS,
		blocks[0].offset,
		blocks[0].bytes,
		_Alignof(struct l3b_role_arena)
	);
	const uint64_t record_location =
		blocks[0].offset + sizeof(struct l3b_role_arena);
	struct l3b_arena_record *record = l3b_layout_resolve(
		layout,
		L3B_LAYOUT_POOLS,
		record_location,
		sizeof(*record),
		_Alignof(struct l3b_arena_record)
	);
	if (pool.blocks == NULL || claim == NULL || guard == NULL ||
	    arena == NULL || record == NULL) {
		free(mapping);
		return false;
	}

	view.slots[0].incarnation = 42;
	claim->allocation = (struct l3b_allocation_ref){blocks[0].offset, 100};
	claim->participant = 42;
	claim->operation = 1;
	pool.blocks[0].claim = claim_location;
	*arena = (struct l3b_role_arena){
		.allocation.identity = 100,
		.format = arena_format,
		.role = arena_role,
		.bytes = blocks[0].bytes,
		.append_offset = 96,
		.retirement_offset = sizeof(*arena),
	};
	*record = (struct l3b_arena_record){
		.allocation.identity = 200,
		.format = record_format,
		.bytes = sizeof(*record),
		.operation = record_operation,
	};
	guard->location = record_location;
	struct l3b_allocation_ref ref = {record_location, 200};
	struct l3b_arena_record_expectation expected = {
		.role_block = 0,
		.claim_cell = 0,
		.arena_format = arena_format,
		.arena_role = arena_role,
		.record_format = record_format,
		.record_bytes = sizeof(*record),
		.record_operation = record_operation,
	};

	switch (mutation) {
	case L3B_ARENA_VALID:
		break;
	case L3B_ARENA_BOOTSTRAP:
		record->operation = 0;
		expected.record_operation = 0;
		break;
	case L3B_ARENA_BLOCK_SEVEN:
		expected.role_block = 7;
		break;
	case L3B_ARENA_WRONG_ROLE:
		expected.arena_role++;
		break;
	case L3B_ARENA_WRONG_CELL:
		expected.claim_cell++;
		break;
	case L3B_ARENA_UNCLAIMED:
		pool.blocks[0].claim = 0;
		break;
	case L3B_ARENA_WRONG_IDENTITY:
		arena->allocation.identity++;
		break;
	case L3B_ARENA_WRONG_FORMAT:
		arena->format++;
		break;
	case L3B_ARENA_WRONG_BYTES:
		arena->bytes--;
		break;
	case L3B_ARENA_BAD_FRONTIERS:
		arena->retirement_offset = arena->append_offset + 1;
		break;
	case L3B_ARENA_WRONG_GUARD:
		guard->location += 8;
		break;
	case L3B_ARENA_WRONG_RECORD_OFFSET:
		ref.location += 8;
		guard->location = ref.location;
		break;
	case L3B_ARENA_MISALIGNED_RECORD:
		ref.location++;
		guard->location = ref.location;
		break;
	case L3B_ARENA_RECORD_OUT_OF_BOUNDS:
		ref.location = blocks[0].offset + 80;
		guard->location = ref.location;
		break;
	case L3B_ARENA_WRONG_RECORD_IDENTITY:
		ref.identity++;
		break;
	case L3B_ARENA_WRONG_RECORD_FORMAT:
		expected.record_format++;
		break;
	case L3B_ARENA_WRONG_RECORD_BYTES:
		expected.record_bytes += 8;
		break;
	case L3B_ARENA_WRONG_RECORD_OPERATION:
		expected.record_operation++;
		break;
	}

	const bool resolved = l3b_arena_record_resolve_guarded(
		&view, &profile, blocks, guard, ref, &expected
	) != NULL;
	free(mapping);
	return resolved;
}
*/
import "C"

const (
	ArenaValid uint32 = iota
	ArenaBootstrap
	ArenaBlockSeven
	ArenaWrongRole
	ArenaWrongCell
	ArenaUnclaimed
	ArenaWrongIdentity
	ArenaWrongFormat
	ArenaWrongBytes
	ArenaBadFrontiers
	ArenaWrongGuard
	ArenaWrongRecordOffset
	ArenaMisalignedRecord
	ArenaRecordOutOfBounds
	ArenaWrongRecordIdentity
	ArenaWrongRecordFormat
	ArenaWrongRecordBytes
	ArenaWrongRecordOperation
)

// ArenaRecordResolves reports whether the selected native fixture resolves.
func ArenaRecordResolves(mutation uint32) bool {
	return bool(C.l3b_test_arena_record_resolve(C.enum_l3b_arena_test_mutation(mutation)))
}
