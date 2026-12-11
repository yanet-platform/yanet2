// Verifies shared-memory geometry and settlement without starting workers.

#include <assert.h>
#include <stdint.h>

#include "modules/l3b/dataplane/l3b_arena.h"
#include "modules/l3b/dataplane/l3b_backing_linux.h"
#include "modules/l3b/dataplane/l3b_catalogue.h"
#include "modules/l3b/dataplane/l3b_flow_key.h"

static void
test_profile_geometry(void) {
	const uint8_t digest[L3B_LAYOUT_DIGEST_BYTES] = {1};
	struct l3b_instance_capacity capacity = {
		.participants = 2,
		.guards = 2,
		.blocks = 2,
		.payload_bytes = 4096,
		.claims_per_participant = 2,
	};
	struct l3b_instance_profile profile;
	assert(l3b_instance_profile_make(&profile, 1, digest, capacity));
	const struct l3b_layout_spec *layout = &profile.layout;
	assert(layout->authority.offset == sizeof(struct l3b_layout_header));
	assert(layout->roster.offset ==
	       layout->authority.offset + layout->authority.bytes);
	const uint64_t roster_end =
		layout->roster.offset + layout->roster.bytes;
	assert(layout->pools.offset == roster_end);
	assert(layout->pools.bytes == capacity.payload_bytes);
	const uint64_t pools_end = layout->pools.offset + layout->pools.bytes;
	assert(profile.mapping_bytes == pools_end);
	assert(profile.block_table % _Alignof(struct l3b_pool_block) == 0);
	assert(profile.claim_table % _Alignof(struct l3b_pool_claim) == 0);
	assert(!l3b_instance_profile_make(&profile, 0, digest, capacity));
	capacity.participants = UINT64_MAX;
	assert(!l3b_instance_profile_make(&profile, 1, digest, capacity));
}

enum { BLOCKS = 6, BLOCK_BYTES = 512, GUARDS = 4 };

struct catalogue_fixture {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[BLOCKS];
	struct l3b_instance_owner owner;
	struct l3b_pool_view pool;
	struct l3b_root_guard *guards[GUARDS];
	uint64_t incarnation;
};

static void *
claim(struct catalogue_fixture *test,
      size_t index,
      uint64_t operation,
      struct l3b_allocation_ref *ref) {
	const uint64_t locator =
		l3b_instance_claim_location(&test->profile, 0, index);
	struct l3b_pool_claim *cell = l3b_layout_resolve(
		test->owner.view.layout,
		L3B_LAYOUT_AUTHORITY,
		locator,
		sizeof(*cell),
		_Alignof(struct l3b_pool_claim)
	);
	assert(cell != NULL);
	*ref = (struct l3b_allocation_ref){
		.location = test->blocks[index].offset,
		.identity = l3b_allocation_reserve_ids(
			&test->owner.view.authority->identity_high_water, 1
		),
	};
	*cell = (struct l3b_pool_claim){*ref, test->incarnation, operation};
	void *payload = l3b_pool_claim_block(test->pool, index, locator, *ref);
	assert(payload != NULL);
	return payload;
}

static void
open_catalogue(
	struct catalogue_fixture *test,
	struct l3b_allocation_ref *empty_ref,
	size_t last_block_bytes
) {
	const uint8_t digest[L3B_LAYOUT_DIGEST_BYTES] = {1};
	assert(l3b_instance_profile_make(
		&test->profile,
		1,
		digest,
		(struct l3b_instance_capacity
		){1, GUARDS, BLOCKS, BLOCK_BYTES * BLOCKS, BLOCKS}
	));
	for (size_t i = 0; i < BLOCKS; ++i) {
		test->blocks[i] = (struct l3b_layout_extent){
			test->profile.layout.pools.offset + i * BLOCK_BYTES,
			BLOCK_BYTES,
		};
	}
	test->blocks[BLOCKS - 1].bytes = last_block_bytes;
	test->owner =
		l3b_instance_create_profiled(&test->profile, test->blocks);
	assert(test->owner.fd >= 0);
	struct l3b_instance_view *view = &test->owner.view;
	test->pool = l3b_instance_profile_attach_pool(
		view->layout, &test->profile, test->blocks
	);
	assert(test->pool.blocks != NULL);
	struct l3b_root_guard *guards = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_ROSTER,
		test->profile.layout.roster.offset,
		GUARDS * sizeof(*guards),
		_Alignof(struct l3b_root_guard)
	);
	assert(guards != NULL);
	for (size_t i = 0; i < GUARDS; ++i) {
		test->guards[i] = guards + i;
	}
	test->incarnation = l3b_instance_assign_once(&test->owner, 0);
	assert(l3b_instance_enter(view, 0, 1, test->incarnation) != NULL);
	const uint64_t op = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 1
	);
	struct l3b_catalogue *empty = claim(test, 0, op, empty_ref);
	empty->descriptor.operation = op;
	empty->tag = L3B_CATALOGUE_TAG;
	view->authority->catalogue.location = empty_ref->location;
}

static void
close_catalogue(struct catalogue_fixture *test) {
	assert(munmap((void *)test->owner.view.layout,
		      test->profile.mapping_bytes) == 0);
	assert(close(test->owner.fd) == 0);
}

static void
test_arena_rejects_unrepresentable_size(void) {
	struct l3b_role_arena arena = {0};
	const struct l3b_pool_claim claimed = {.allocation = {8, 1}};
	assert(!l3b_role_arena_init(
		&arena, &claimed, 1, 1, (uint64_t)UINT32_MAX + 1
	));
	assert(arena.format == 0 && arena.allocation.identity == 0);
	assert(l3b_role_arena_init(&arena, &claimed, 1, 1, sizeof(arena)));
	assert(l3b_role_arena_append(&arena, L3B_ROLE_ARENA_ALIGNMENT) == 0);
}

static void
test_arena_record_resolver_rejects_short_block(void) {
	struct catalogue_fixture test;
	struct l3b_allocation_ref empty;
	open_catalogue(&test, &empty, sizeof(struct l3b_allocation_header));
	const size_t index = BLOCKS - 1;
	assert(l3b_role_arena_header(test.owner.view.layout, test.blocks[0]) !=
	       NULL);
	assert(l3b_role_arena_header(
		       test.owner.view.layout, test.blocks[index]
	       ) == NULL);
	struct l3b_allocation_ref allocation;
	claim(&test, index, 1, &allocation);
	const struct l3b_arena_record_expectation expected = {
		.role_block = index,
		.claim_cell = index,
		.arena_format = 1,
		.arena_role = 1,
		.record_format = 1,
		.record_bytes = sizeof(struct l3b_arena_record),
		.record_operation = 1,
	};
	assert(l3b_arena_record_resolve_exact(
		       &test.owner.view,
		       &test.profile,
		       test.blocks,
		       allocation,
		       &expected
	       ) == NULL);
	l3b_enrollment_leave(test.owner.view.slots);
	close_catalogue(&test);
}

static void
test_epoch_rebind_leaves_claims_unchanged_on_identity_mismatch(void) {
	struct catalogue_fixture test;
	struct l3b_allocation_ref empty;
	open_catalogue(&test, &empty, BLOCK_BYTES);
	struct l3b_instance_view *view = &test.owner.view;
	const uint64_t locator =
		l3b_instance_claim_location(&test.profile, 0, 0);
	const struct l3b_pool_claim *first =
		l3b_pool_claim_record(test.pool, locator);
	assert(first != NULL);
	struct l3b_allocation_ref second;
	struct l3b_allocation_header *payload =
		claim(&test, 1, first->operation, &second);
	const struct l3b_epoch_claim_expectation expected[] = {
		{.cell = 0,
		 .block = 0,
		 .allocation = empty,
		 .operation = first->operation,
		 .terminal = true},
		{.cell = 1,
		 .block = 1,
		 .allocation = second,
		 .operation = first->operation,
		 .terminal = true},
	};
	l3b_enrollment_leave(view->slots);
	assert(l3b_instance_finish_close(&test.owner, 1));
	uint64_t next;
	assert(l3b_instance_rotate_participants(
		&test.owner, 1, &test.incarnation, &next, 1
	));
	const struct l3b_pool_epoch_rebind rebind = {
		.view = view,
		.profile = &test.profile,
		.pool = test.pool,
		.closed_epoch = 1,
		.old_cp_participant = test.incarnation,
		.new_cp_participant = next,
		.expectations = expected,
		.expectation_count = sizeof(expected) / sizeof(expected[0]),
	};
	const struct l3b_pool_claim *last = l3b_pool_claim_record(
		test.pool, l3b_instance_claim_location(&test.profile, 0, 1)
	);
	assert(last != NULL);
	payload->identity = 0;
	assert(!l3b_pool_rebind_epoch_claims(&rebind));
	assert(first->participant == test.incarnation);
	assert(last->participant == test.incarnation);
	payload->identity = second.identity;
	assert(l3b_pool_rebind_epoch_claims(&rebind));
	assert(first->participant == next);
	assert(last->participant == next);
	close_catalogue(&test);
}

static bool
settle_aborted(
	const struct l3b_instance_view *view, uint64_t epoch, void *ctx
) {
	struct catalogue_fixture *test = ctx;
	return l3b_catalogue_settle_first_pair_closed(
		       view, epoch, test->pool, test->guards
	       ) == L3B_INTENT_NOT_ACCEPTED;
}

static void
test_catalogue_aborts_interrupted_reservation(void) {
	struct catalogue_fixture test;
	struct l3b_allocation_ref empty;
	open_catalogue(&test, &empty, BLOCK_BYTES);
	struct l3b_instance_view *view = &test.owner.view;
	const uint64_t high_water = view->authority->identity_high_water;
	view->authority->identity_high_water = UINT64_MAX;
	assert(l3b_catalogue_mutation_begin(view, 0, 1, test.incarnation) == 0);
	assert(view->authority->mutation.owner == 0);
	view->authority->identity_high_water = high_water;
	view->authority->mutation.owner = test.incarnation;
	l3b_enrollment_leave(view->slots);
	assert(l3b_instance_finish_close(&test.owner, 1));
	for (unsigned retry = 0; retry < 2; ++retry) {
		assert(l3b_catalogue_settle_first_pair_closed(
			       view, 1, test.pool, test.guards
		       ) == L3B_INTENT_NOT_ACCEPTED);
		assert(view->authority->catalogue.location == empty.location);
	}
	assert(l3b_instance_settle_and_reopen(
		&test.owner, 1, settle_aborted, &test
	));
	assert(l3b_instance_enter(view, 0, 2, test.incarnation) != NULL);
	assert(l3b_catalogue_mutation_begin(view, 0, 2, test.incarnation) >
	       high_water);
	l3b_enrollment_leave(view->slots);
	close_catalogue(&test);
}

static void
test_catalogue_reuses_slot_after_settling_reserved_operation(void) {
	struct catalogue_fixture test;
	struct l3b_allocation_ref empty;
	open_catalogue(&test, &empty, BLOCK_BYTES);
	struct l3b_instance_view *view = &test.owner.view;
	const uint64_t operation =
		l3b_catalogue_mutation_begin(view, 0, 1, test.incarnation);
	assert(operation != 0);
	struct l3b_allocation_ref candidate;
	claim(&test, 1, operation, &candidate);
	assert(test.pool.blocks[1].claim != 0);
	const uint64_t high_water = view->authority->identity_high_water;
	l3b_enrollment_leave(view->slots);
	assert(l3b_instance_finish_close(&test.owner, 1));
	assert(l3b_instance_settle_and_reopen(
		&test.owner, 1, settle_aborted, &test
	));
	assert(test.pool.blocks[1].claim == 0);
	assert(view->authority->catalogue.location == empty.location);
	assert(view->authority->identity_high_water == high_water);
	assert(l3b_instance_enter(view, 0, 2, test.incarnation) != NULL);
	assert(l3b_catalogue_mutation_begin(view, 0, 2, test.incarnation) >
	       high_water);
	l3b_enrollment_leave(view->slots);
	close_catalogue(&test);
}

static void
test_catalogue_settles_nondefault_blocks_after_guard_release(void) {
	struct catalogue_fixture test;
	struct l3b_allocation_ref empty;
	open_catalogue(&test, &empty, BLOCK_BYTES);
	struct l3b_instance_view *view = &test.owner.view;
	const uint64_t op =
		l3b_catalogue_mutation_begin(view, 0, 1, test.incarnation);
	assert(op != 0);
	struct l3b_catalogue_first_pair write = {
		.slot = 0,
		.epoch = 1,
		.owner = test.incarnation,
		.intent = {.predecessor = empty, .operation = op},
		.catalogue_token =
			l3b_instance_claim_location(&test.profile, 0, 1),
		.member_revision = 1,
	};
	claim(&test, 1, op, &write.intent.candidate);
	struct l3b_allocation_ref descriptors[2];
	for (size_t i = 0; i < 2; ++i) {
		const uint32_t kind = i == 0 ? L3B_CATALOGUE_SERVICE
					     : L3B_CATALOGUE_VIRTUAL_SERVICE;
		struct l3b_allocation_ref *ref =
			i == 0 ? &write.service : &write.vs;
		struct l3b_handle *handle = claim(&test, i + 4, op, ref);
		struct l3b_handle_descriptor *descriptor =
			claim(&test, i + 2, op, &descriptors[i]);
		handle->descriptor.location = descriptors[i].location;
		handle->tag = L3B_HANDLE_TAG;
		handle->kind = kind;
		if (i != 0) {
			handle->parent = write.service;
		}
		descriptor->header.operation = op;
		descriptor->handle = *ref;
		descriptor->kind = kind;
		descriptor->tag = L3B_HANDLE_DESCRIPTOR_TAG;
	}
	assert(l3b_catalogue_publish_first_pair(
		view, test.pool, &write, test.guards
	));
	test.guards[3]->location = empty.location;
	l3b_enrollment_leave(view->slots);
	assert(l3b_instance_finish_close(&test.owner, 1));
	assert(!l3b_catalogue_retire_empty_dependencies_closed(
		view, 1, test.pool, test.guards, NULL, 0, descriptors
	));
	assert(test.pool.blocks[0].claim != 0);
	l3b_root_guard_release(test.guards[3]);
	assert(l3b_catalogue_retire_empty_dependencies_closed(
		view, 1, test.pool, test.guards, NULL, 0, descriptors
	));
	assert(test.pool.blocks[0].claim == 0);
	assert(view->authority->catalogue.location ==
	       write.intent.candidate.location);
	close_catalogue(&test);
}

int
main(void) {
	test_profile_geometry();
	test_arena_rejects_unrepresentable_size();
	test_arena_record_resolver_rejects_short_block();
	test_epoch_rebind_leaves_claims_unchanged_on_identity_mismatch();
	test_catalogue_aborts_interrupted_reservation();
	test_catalogue_reuses_slot_after_settling_reserved_operation();
	test_catalogue_settles_nondefault_blocks_after_guard_release();
	return 0;
}
