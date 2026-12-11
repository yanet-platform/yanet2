#include <assert.h>
#include <stdlib.h>

#include "modules/l3b/dataplane/l3b_accepted_snapshot.h"

static void
test_snapshot_validation(void) {
	struct l3b_accepted_snapshot_v1 snapshot = {
		.record =
			{
				.allocation = {.identity = 1},
				.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V1,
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
	const size_t bytes = sizeof(struct l3b_accepted_snapshot_v1) +
			     2 * sizeof(struct l3b_accepted_snapshot_row);
	struct l3b_accepted_snapshot_v1 *snapshot = calloc(1, bytes);
	assert(snapshot != NULL);
	*snapshot = (struct l3b_accepted_snapshot_v1){
		.record =
			{
				.allocation = {.identity = 2},
				.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V1,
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
		.record = {.location = 24, .identity = 4},
		.member_revision = 1,
	};
	snapshot->rows[1] = (struct l3b_accepted_snapshot_row){
		.name = {.length = 1, .bytes = "b"},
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
	free(snapshot);
}

int
main(void) {
	test_snapshot_validation();
	test_snapshot_requires_unique_sorted_names();
	return 0;
}
