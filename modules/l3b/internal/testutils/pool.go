package testutils

/*
#cgo CFLAGS: -I../../../../
#include "modules/l3b/dataplane/l3b_pool.h"

struct l3b_pool_fixture {
	struct l3b_layout_header layout;
	struct l3b_root root;
	uint64_t high_water;
	struct l3b_pool_block blocks[3];
	struct l3b_pool_claim claims[3];
	struct l3b_pool_claim outside;
	struct l3b_root_guard guards[2];
	union {uint64_t identity; uint64_t words[32];} payloads[3];
};

static uint32_t l3b_test_pool_retirement(void) {
	struct l3b_pool_fixture fixture = {0};
	const uint64_t roster = offsetof(struct l3b_pool_fixture, guards);
	const uint64_t pools = offsetof(struct l3b_pool_fixture, payloads);
	const struct l3b_layout_spec spec = {
		.instance = 1,
		.digest = {1},
		.authority = {sizeof(fixture.layout), roster - sizeof(fixture.layout)},
		.roster = {roster, sizeof(fixture.guards)},
		.pools = {pools, sizeof(fixture.payloads)},
	};
	struct l3b_layout_header *layout = l3b_layout_begin(&fixture, sizeof(fixture), &spec);
	if (layout == NULL) {
		return 1;
	}
	const size_t payload_bytes = sizeof(fixture.payloads[0]);
	const size_t count = 2;
	const size_t first_block = 3 - count;
	struct l3b_pool_block *blocks = &fixture.blocks[first_block];
	const uint64_t table = offsetof(struct l3b_pool_fixture, blocks) + first_block * sizeof(*blocks);
	const struct l3b_layout_extent geometry[3] = {
		{pools, payload_bytes},
		{pools + payload_bytes, payload_bytes},
		{pools + 2*payload_bytes, payload_bytes},
	};
	for (size_t i = 0; i < count; ++i) {
		blocks[i].storage = geometry[i];
	}
	const uint64_t first = l3b_allocation_reserve_ids(&fixture.high_water, 3);
	if (first == 0 || !l3b_layout_publish_ready(layout) ||
	    l3b_layout_attach(&fixture, sizeof(fixture), &spec) != layout) {
		return 2;
	}
	const struct l3b_layout_extent cells = {offsetof(struct l3b_pool_fixture, claims), sizeof(fixture.claims)};
	const struct l3b_pool_view pool = l3b_pool_attach(layout, table, geometry, count, cells);
	if (pool.blocks != blocks || pool.count != count) {
		return 9;
	}
	struct l3b_pool_fixture invalid = fixture;
	struct l3b_layout_extent overlap[3] = {geometry[0], geometry[0], geometry[2]};
	invalid.blocks[first_block + 1].storage = overlap[1];
	const struct l3b_layout_header *other = l3b_layout_attach(&invalid, sizeof(invalid), &spec);
	if (other == NULL || l3b_pool_attach(other, table, overlap, count, cells).blocks != NULL ||
	    l3b_pool_attach(layout, table, geometry + 1, 1, cells).blocks != NULL ||
	    l3b_pool_attach(layout, table, geometry, count,
	        (struct l3b_layout_extent){cells.offset, cells.bytes - 1}).blocks != NULL ||
	    l3b_pool_attach(layout, table, geometry, count,
	        (struct l3b_layout_extent){table, cells.bytes}).blocks != NULL) {
		return 10;
	}
	// Present complete metadata at offsets that do not name a claim cell.
	fixture.outside = (struct l3b_pool_claim){.allocation = {pools, first}, .participant = 1, .operation = 1};
	const uint64_t outside = offsetof(struct l3b_pool_fixture, outside);
	const size_t interior = _Alignof(struct l3b_pool_claim);
	memcpy((unsigned char *)&fixture.claims + interior, &fixture.outside, sizeof(fixture.outside));
	if (l3b_pool_claim_block(pool, 0, outside, fixture.outside.allocation) != NULL ||
	    l3b_pool_claim_block(pool, 0, cells.offset + interior, fixture.outside.allocation) != NULL ||
	    blocks[0].claim != 0 || fixture.payloads[0].identity != 0) {
		return 11;
	}
	uint64_t locators[3];
	for (size_t i = 0; i < 3; ++i) {
		fixture.claims[i] = (struct l3b_pool_claim){
			.allocation = {blocks[i % 2].storage.offset, first + i},
			.participant = 1,
			.operation = i + 1,
		};
		locators[i] = offsetof(struct l3b_pool_fixture, claims) + i * sizeof(fixture.claims[0]);
	}
	struct l3b_pool_block *block = &blocks[0];
	struct l3b_root_guard *guard = &fixture.guards[1];
	struct l3b_allocation_ref original = fixture.claims[0].allocation;
	struct l3b_allocation_ref alternate = fixture.claims[1].allocation;
	struct l3b_allocation_ref replacement = fixture.claims[2].allocation;
	fixture.claims[0].operation = 0;
	if (l3b_pool_claim_block(pool, 0, locators[0], original) != NULL) {
		return 7;
	}
	fixture.claims[0].operation = 1;
	if (l3b_pool_claim_block(pool, 2, locators[0], original) != NULL ||
	    l3b_pool_claim_block(pool, 0, locators[0], original) != (void *)&fixture.payloads[0] ||
	    l3b_pool_claim_block(pool, 1, locators[1], alternate) != (void *)&fixture.payloads[1] ||
	    !l3b_root_publish(&fixture.root, 0, original.location) ||
	    l3b_root_acquire_once(&fixture.root, guard) != L3B_ROOT_ACQUIRED ||
	    !l3b_root_publish(&fixture.root, original.location, alternate.location)) {
		return 3;
	}
	struct l3b_root_guard foreign_guard = {original.location};
	if (l3b_pool_release_retired(pool, 0, locators[0], original) ||
	    l3b_pool_claim_block(pool, 0, locators[2], replacement) != NULL ||
	    l3b_allocation_resolve_guarded(layout, &foreign_guard, original, block->storage,
	        sizeof(fixture.payloads[0]), _Alignof(struct l3b_allocation_header)) != NULL ||
	    l3b_allocation_resolve_guarded(layout, guard, original, block->storage,
	        sizeof(fixture.payloads[0]), _Alignof(struct l3b_allocation_header)) != &fixture.payloads[0]) {
		return 4;
	}
	l3b_root_guard_release(guard);
	__atomic_store_n(&block->claim, outside, __ATOMIC_SEQ_CST);
	if (l3b_pool_release_retired(pool, 0, outside, original) ||
	    __atomic_load_n(&block->claim, __ATOMIC_SEQ_CST) != outside) {
		return 12;
	}
	__atomic_store_n(&block->claim, locators[0], __ATOMIC_SEQ_CST);
	fixture.payloads[0].identity = replacement.identity;
	if (l3b_pool_release_retired(pool, 0, locators[0], original)) {
		return 8;
	}
	fixture.payloads[0].identity = original.identity;
	struct l3b_allocation_ref wrong = {original.location, replacement.identity};
	if (l3b_pool_release_retired(pool, 0, locators[0], wrong) ||
	    !l3b_pool_release_retired(pool, 0, locators[0], original) ||
	    l3b_pool_claim_block(pool, 0, locators[2], replacement) != (void *)&fixture.payloads[0] ||
	    l3b_pool_release_retired(pool, 0, locators[0], original)) {
		return 5;
	}
	if (!l3b_root_publish(&fixture.root, alternate.location, replacement.location) ||
	    l3b_root_acquire_once(&fixture.root, guard) != L3B_ROOT_ACQUIRED ||
	    l3b_allocation_resolve_guarded(layout, guard, original, block->storage,
	        sizeof(fixture.payloads[0]), _Alignof(struct l3b_allocation_header)) != NULL ||
	    l3b_allocation_resolve_guarded(layout, guard, replacement, block->storage,
	        sizeof(fixture.payloads[0]), _Alignof(struct l3b_allocation_header)) != &fixture.payloads[0]) {
		return 6;
	}
	l3b_root_guard_release(guard);
	return 0;
}
*/
import "C"

// PoolRetirementFailure returns the failed retirement checkpoint, or zero.
func PoolRetirementFailure() uint32 {
	return uint32(C.l3b_test_pool_retirement())
}
