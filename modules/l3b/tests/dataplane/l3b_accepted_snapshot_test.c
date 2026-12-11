/*
 * Switching snapshots keeps the predecessor protected for existing readers.
 *
 * An invalid successor read releases only the guard it just acquired.
 */

#include <assert.h>
#include <stdlib.h>

#include "api/agent.h"
#include "lib/dataplane/config/zone.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "modules/l3b/dataplane/l3b_accepted_snapshot.h"

static void
test_snapshot_validation(void) {
	struct l3b_accepted_snapshot_v2 snapshot = {
		.record =
			{
				.allocation = {.identity = 1},
				.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V2,
				.bytes = sizeof(snapshot),
				.state = L3B_ACCEPTED_SNAPSHOT_SEALED,
			},
		.service_revision = 1,
		.virtual_service_revision = 1,
		.module_config_revision = 1,
	};
	const struct l3b_allocation_ref ref = {.location = 8, .identity = 1};
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	assert(l3b_accepted_snapshot_valid(&snapshot, ref, 0));
	snapshot.record.format = UINT32_C(0x534e5001);
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	assert(!l3b_accepted_snapshot_valid(&snapshot, ref, 0));
	snapshot.record.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V2;
	snapshot.record.state = 0;
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	assert(!l3b_accepted_snapshot_valid(&snapshot, ref, 0));
	snapshot.record.state = L3B_ACCEPTED_SNAPSHOT_SEALED;
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	snapshot.service_revision++;
	assert(!l3b_accepted_snapshot_valid(&snapshot, ref, 0));

	snapshot.record.operation = 3;
	snapshot.predecessor = (struct l3b_allocation_ref){16, 2};
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	assert(l3b_accepted_snapshot_valid(&snapshot, ref, 3));
	snapshot.predecessor.location = ref.location;
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	assert(!l3b_accepted_snapshot_valid(&snapshot, ref, 3));
	snapshot.predecessor.location = 16;
	snapshot.predecessor.identity = ref.identity;
	snapshot.checksum = l3b_accepted_snapshot_checksum(&snapshot);
	assert(!l3b_accepted_snapshot_valid(&snapshot, ref, 3));
}

static void
test_snapshot_requires_unique_sorted_names(void) {
	const size_t bytes = sizeof(struct l3b_accepted_snapshot_v2) +
			     2 * sizeof(struct l3b_accepted_snapshot_row);
	struct l3b_accepted_snapshot_v2 *snapshot = calloc(1, bytes);
	assert(snapshot != NULL);
	*snapshot = (struct l3b_accepted_snapshot_v2){
		.record =
			{
				.allocation = {.identity = 2},
				.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V2,
				.bytes = bytes,
				.operation = 3,
				.state = L3B_ACCEPTED_SNAPSHOT_SEALED,
			},
		.predecessor = {.location = 8, .identity = 1},
		.service_revision = 2,
		.virtual_service_revision = 1,
		.module_config_revision = 1,
		.service_count = 2,
	};
	snapshot->rows[0] = (struct l3b_accepted_snapshot_row){
		.name = {.length = 1, .bytes = "a"},
		.incarnation = 6,
		.record = {.location = 24, .identity = 4},
		.member_revision = 1,
	};
	snapshot->rows[1] = (struct l3b_accepted_snapshot_row){
		.name = {.length = 1, .bytes = "b"},
		.incarnation = 7,
		.record = {.location = 32, .identity = 5},
		.member_revision = 1,
	};
	const struct l3b_allocation_ref ref = {.location = 16, .identity = 2};
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	assert(l3b_accepted_snapshot_valid(snapshot, ref, 3));
	snapshot->rows[1].name.bytes[0] = 'c';
	assert(!l3b_accepted_snapshot_valid(snapshot, ref, 3));
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	assert(l3b_accepted_snapshot_valid(snapshot, ref, 3));
	snapshot->rows[1].name = snapshot->rows[0].name;
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	assert(!l3b_accepted_snapshot_valid(snapshot, ref, 3));
	snapshot->rows[0].name.bytes[0] = 'b';
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	assert(!l3b_accepted_snapshot_valid(snapshot, ref, 3));
	struct l3b_accepted_name *first = &snapshot->rows[0].name;
	first->length = 255;
	memset(first->bytes, 'a', sizeof(first->bytes));
	snapshot->rows[1].name = *first;
	first->bytes[254] = 'A';
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	assert(l3b_accepted_snapshot_valid(snapshot, ref, 3));
	struct l3b_accepted_name query = *first;
	assert(l3b_accepted_incarnation(snapshot->rows, 2, &query) == 6);
	query.bytes[254] = 'a';
	assert(l3b_accepted_incarnation(snapshot->rows, 2, &query) == 7);
	query.bytes[254] = 'b';
	assert(l3b_accepted_incarnation(snapshot->rows, 2, &query) == 0);
	query.length = 79;
	memset(query.bytes + 79, 0, sizeof(query.bytes) - 79);
	assert(l3b_accepted_incarnation(snapshot->rows, 2, &query) == 0);
	snapshot->rows[0].incarnation = 0;
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	assert(!l3b_accepted_snapshot_valid(snapshot, ref, 3));
	free(snapshot);
}

enum { BLOCKS = L3B_ACCEPTED_SNAPSHOT_BLOCK_B + 1, BLOCK_BYTES = 256 };

struct snapshot_fixture {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[BLOCKS];
	struct l3b_instance_owner owner;
	struct l3b_pool_view pool;
	uint64_t participant;
};

/* Write one sealed snapshot in a newly claimed arena. */
static struct l3b_allocation_ref
make_snapshot(
	struct snapshot_fixture *test,
	size_t block,
	struct l3b_allocation_ref predecessor
) {
	struct l3b_instance_view *view = &test->owner.view;
	const uint64_t ids = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 3
	);
	assert(ids != 0);
	const uint64_t location = test->blocks[block].offset;
	const uint64_t cell =
		l3b_instance_claim_location(&test->profile, 0, block);
	struct l3b_pool_claim *claim = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_AUTHORITY,
		cell,
		sizeof(*claim),
		_Alignof(struct l3b_pool_claim)
	);
	assert(claim != NULL);
	*claim = (struct l3b_pool_claim
	){{location, ids}, test->participant, ids + 1};
	struct l3b_role_arena *arena = (void *)l3b_pool_claim_block(
		test->pool, block, cell, claim->allocation
	);
	assert(l3b_role_arena_seal(
		arena,
		claim,
		L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE,
		L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT,
		BLOCK_BYTES
	));
	const uint64_t offset = l3b_role_arena_append(
		arena, sizeof(struct l3b_accepted_snapshot_v2)
	);
	assert(offset != 0);
	struct l3b_accepted_snapshot_v2 *snapshot =
		(void *)((uint8_t *)arena + offset);
	*snapshot = (struct l3b_accepted_snapshot_v2){
		.record =
			{
				.allocation = {.identity = ids + 2},
				.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V2,
				.bytes = sizeof(*snapshot),
				.operation =
					predecessor.location == 0 ? 0 : ids + 1,
				.state = L3B_ACCEPTED_SNAPSHOT_SEALED,
			},
		.predecessor = predecessor,
		.service_revision = 1,
		.virtual_service_revision = 1,
		.module_config_revision = 1,
	};
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	return (struct l3b_allocation_ref){location + offset, ids + 2};
}

static void
run_snapshot_root_switch_test(struct yanet_shm *shm) {
	struct snapshot_fixture test;
	const uint8_t digest[L3B_LAYOUT_DIGEST_BYTES] = {1};
	assert(l3b_instance_profile_make(
		&test.profile,
		1,
		digest,
		(struct l3b_instance_capacity
		){1, 1, BLOCKS, BLOCK_BYTES * BLOCKS, BLOCKS}
	));
	for (size_t i = 0; i < BLOCKS; ++i) {
		test.blocks[i] = (struct l3b_layout_extent
		){test.profile.layout.pools.offset + i * BLOCK_BYTES,
		  BLOCK_BYTES};
	}
	struct dp_config *dp = yanet_shm_dp_config(shm, 0);
	assert(dp != NULL);
	const size_t bytes = test.profile.mapping_bytes;
	void *storage = memory_balloc(&dp->memory_context, bytes);
	assert(storage != NULL);
	memset(storage, 0, bytes);
	struct l3b_layout_header *layout =
		l3b_layout_begin(storage, bytes, &test.profile.layout);
	test.owner = (struct l3b_instance_owner){
		.fd = -1,
		.view = l3b_instance_view(layout, test.profile.participants),
	};
	struct l3b_instance_view *view = &test.owner.view;
	assert(view->layout != NULL);
	struct l3b_instance_pool_spec spec = {&test.profile, test.blocks};
	assert(l3b_instance_initialize_pool(view, &spec));
	view->authority->gate.state = 1;
	view->authority->slot_count = test.profile.participants;
	assert(l3b_layout_publish_ready(layout));
	test.participant = l3b_instance_assign_once(&test.owner, 0);
	assert(l3b_instance_enter(view, 0, 1, test.participant) != NULL);
	test.pool = l3b_instance_profile_attach_pool(
		view->layout, &test.profile, test.blocks
	);
	assert(test.pool.blocks != NULL);
	struct l3b_root_guard *guard = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_ROSTER,
		test.profile.layout.roster.offset,
		sizeof(*guard),
		_Alignof(struct l3b_root_guard)
	);
	assert(guard != NULL);
	const struct l3b_allocation_ref empty = {0};
	const struct l3b_allocation_ref first =
		make_snapshot(&test, L3B_ACCEPTED_SNAPSHOT_BLOCK_A, empty);
	const struct l3b_allocation_ref next =
		make_snapshot(&test, L3B_ACCEPTED_SNAPSHOT_BLOCK_B, first);
	const struct l3b_accepted_snapshot_v2 *first_snapshot =
		(const void *)((const uint8_t *)view->layout + first.location);
	struct l3b_accepted_snapshot_v2 *next_snapshot =
		(void *)((uint8_t *)view->layout + next.location);
	assert(l3b_arena_root_publish(
		view, &test.profile, test.blocks, NULL, empty, first
	));
	assert(!l3b_arena_root_publish(
		view, &test.profile, test.blocks, guard, first, next
	));
	assert(view->authority->catalogue.location == first.location);
	struct l3b_accepted_snapshot_read read =
		l3b_accepted_snapshot_acquire_once(
			view, &test.profile, test.blocks, guard
		);
	assert(read.result == L3B_ROOT_ACQUIRED);
	assert(read.snapshot == first_snapshot);
	assert(read.ref.location == first.location &&
	       read.ref.identity == first.identity);
	assert(guard->location == first.location);
	assert(l3b_arena_root_publish(
		view, &test.profile, test.blocks, guard, first, next
	));
	assert(view->authority->catalogue.location == next.location);
	assert(guard->location == first.location);
	l3b_root_guard_release(guard);
	next_snapshot->checksum ^= 1;
	read = l3b_accepted_snapshot_acquire_once(
		view, &test.profile, test.blocks, guard
	);
	assert(read.result == L3B_ROOT_UNAVAILABLE && guard->location == 0);
	next_snapshot->checksum ^= 1;
	read = l3b_accepted_snapshot_acquire_once(
		view, &test.profile, test.blocks, guard
	);
	assert(read.result == L3B_ROOT_ACQUIRED);
	assert(read.snapshot == next_snapshot);
	assert(read.ref.location == next.location &&
	       read.ref.identity == next.identity);
	assert(guard->location == next.location);
	l3b_root_guard_release(guard);
	l3b_enrollment_leave(view->slots);
	memory_bfree(&dp->memory_context, storage, bytes);
}

int
main(void) {
	test_snapshot_validation();
	test_snapshot_requires_unique_sorted_names();
	const struct dataplane_ut_config config = {
		.cp_memory = 1u << 25,
		.dp_memory = 1u << 20,
		.worker_count = 1,
	};
	struct dataplane_ut *ut = dataplane_ut_new(&config);
	assert(ut != NULL);
	run_snapshot_root_switch_test(dataplane_ut_shm(ut));
	dataplane_ut_free(ut);
	return 0;
}
