package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_backing.h"
#include "modules/l3b/dataplane/l3b_intent.h"

struct l3b_intent_fixture {
	struct l3b_layout_header layout;
	struct l3b_root root;
	struct l3b_pool_block blocks[2];
	struct l3b_pool_claim claims[2];
	struct l3b_pool_claim outside;
	struct l3b_root_intent intent;
	struct l3b_root_guard guard;
	struct l3b_descriptor_header descriptors[2];
};

#define L3B_TEST_INTENT_POOLS offsetof(struct l3b_intent_fixture, descriptors)
#define L3B_TEST_INTENT_ROSTER offsetof(struct l3b_intent_fixture, guard)
#define L3B_TEST_DESCRIPTOR_BYTES sizeof(struct l3b_descriptor_header)

static const struct l3b_layout_spec l3b_intent_fixture_spec = {
	.instance = 1,
	.digest = {2},
	.authority = {sizeof(struct l3b_layout_header), L3B_TEST_INTENT_ROSTER - sizeof(struct l3b_layout_header)},
	.roster = {L3B_TEST_INTENT_ROSTER, sizeof(struct l3b_root_guard)},
	.pools = {L3B_TEST_INTENT_POOLS, 2 * L3B_TEST_DESCRIPTOR_BYTES},
};

static const struct l3b_layout_extent l3b_intent_geometry[] = {
	{L3B_TEST_INTENT_POOLS, L3B_TEST_DESCRIPTOR_BYTES},
	{L3B_TEST_INTENT_POOLS + L3B_TEST_DESCRIPTOR_BYTES, L3B_TEST_DESCRIPTOR_BYTES},
};

static struct l3b_pool_view l3b_intent_fixture_pool(const struct l3b_layout_header *layout) {
	const struct l3b_layout_extent cells = {offsetof(struct l3b_intent_fixture, claims), 2 * sizeof(struct l3b_pool_claim)};
	return l3b_pool_attach(layout, offsetof(struct l3b_intent_fixture, blocks), l3b_intent_geometry, 2, cells);
}

static bool l3b_intent_fixture_prepare(struct l3b_intent_fixture *fixture, size_t bytes) {
	if (bytes < sizeof(*fixture)) {
		return false;
	}
	struct l3b_layout_header *layout = l3b_layout_begin(fixture, bytes, &l3b_intent_fixture_spec);
	if (layout == NULL) {
		return false;
	}
	fixture->blocks[0].storage = l3b_intent_geometry[0];
	fixture->blocks[1].storage = l3b_intent_geometry[1];
	if (!l3b_layout_publish_ready(layout)) {
		return false;
	}
	const struct l3b_pool_view pool = l3b_intent_fixture_pool(l3b_layout_attach(fixture, bytes, &l3b_intent_fixture_spec));
	const uint64_t first_claim = offsetof(struct l3b_intent_fixture, claims);
	fixture->claims[0] = (struct l3b_pool_claim){.allocation = {l3b_intent_geometry[0].offset, 1}, .participant = 1, .operation = 1};
	fixture->claims[1] = (struct l3b_pool_claim){.allocation = {l3b_intent_geometry[1].offset, 2}, .participant = 1, .operation = 2};
	const struct l3b_root_intent intent = {fixture->claims[0].allocation, fixture->claims[1].allocation, 2};
	if (l3b_pool_claim_block(pool, 0, first_claim, intent.predecessor) == NULL ||
	    l3b_pool_claim_block(pool, 1, first_claim + sizeof(fixture->claims[0]), intent.candidate) == NULL) {
		return false;
	}
	fixture->descriptors[0].operation = fixture->claims[0].operation;
	fixture->descriptors[1].predecessor = intent.predecessor;
	fixture->descriptors[1].operation = intent.operation;
	fixture->intent = intent;
	return l3b_root_publish(&fixture->root, 0, intent.predecessor.location);
}

static bool l3b_intent_fixture_switch(struct l3b_intent_fixture *fixture) {
	return l3b_root_intent_try_publish(l3b_intent_fixture_pool(&fixture->layout),
		&fixture->root, &fixture->guard, &fixture->intent, 1,
		offsetof(struct l3b_intent_fixture, claims[1]));
}

static uint32_t l3b_test_intent_classification(void) {
	struct l3b_intent_fixture fixture = {0};
	if (!l3b_intent_fixture_prepare(&fixture, sizeof(fixture))) {
		return 1;
	}
	const struct l3b_pool_view pool = l3b_intent_fixture_pool(&fixture.layout);
	const struct l3b_root_intent intent = fixture.intent;
	const uint64_t token = offsetof(struct l3b_intent_fixture, claims[1]);
	if (l3b_root_intent_try_publish(pool, &fixture.root, &fixture.guard, &intent, 2, token) ||
	    l3b_root_intent_try_publish(pool, &fixture.root, &fixture.guard, &intent, 1, token - sizeof(fixture.claims[0])) ||
	    fixture.root.location != intent.predecessor.location || fixture.guard.location != 0) {
		return 2;
	}
	fixture.descriptors[0].operation = 0;
	if (l3b_intent_fixture_switch(&fixture) ||
	    fixture.root.location != intent.predecessor.location || fixture.guard.location != 0) {
		return 11;
	}
	fixture.descriptors[0].operation = fixture.claims[0].operation;
	// A matching offset alone must not accept a stale predecessor.
	fixture.intent.predecessor.identity += 2;
	fixture.descriptors[1].predecessor = fixture.intent.predecessor;
	if (l3b_intent_fixture_switch(&fixture) ||
	    fixture.root.location != intent.predecessor.location || fixture.guard.location != 0) {
		return 3;
	}
	fixture.intent = intent;
	fixture.descriptors[1].predecessor = intent.predecessor;
	struct l3b_root_intent different = intent;
	different.predecessor.identity += 2;
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &intent, 0, 1) != L3B_INTENT_NOT_ACCEPTED ||
	    l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &different, 0, 1) != L3B_INTENT_UNAVAILABLE ||
	    !l3b_intent_fixture_switch(&fixture) || l3b_intent_fixture_switch(&fixture) ||
	    l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &intent, 0, 1) != L3B_INTENT_ACCEPTED) {
		return 4;
	}
	different = intent;
	different.operation++;
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &different, 0, 1) != L3B_INTENT_UNAVAILABLE) {
		return 5;
	}
	different = intent;
	different.candidate.identity++;
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &different, 0, 1) != L3B_INTENT_UNAVAILABLE) {
		return 6;
	}
	different = intent;
	different.predecessor.identity += 2;
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &different, 0, 1) != L3B_INTENT_UNAVAILABLE ||
	    fixture.guard.location != 0 || fixture.root.location != intent.candidate.location) {
		return 7;
	}
	fixture.claims[1].operation++;
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &intent, 0, 1) != L3B_INTENT_UNAVAILABLE) {
		return 8;
	}
	fixture.claims[1].operation--;
	fixture.outside = fixture.claims[1];
	__atomic_store_n(&fixture.blocks[1].claim, offsetof(struct l3b_intent_fixture, outside), __ATOMIC_SEQ_CST);
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &intent, 0, 1) != L3B_INTENT_UNAVAILABLE ||
	    fixture.guard.location != 0 || fixture.root.location != intent.candidate.location) {
		return 10;
	}
	fixture.blocks[1].claim = 0;
	if (l3b_root_intent_classify(pool, &fixture.root, &fixture.guard, &intent, 0, 1) != L3B_INTENT_UNAVAILABLE ||
	    fixture.guard.location != 0) {
		return 9;
	}
	return 0;
}

static bool l3b_test_prepare_intent_fd(int fd, size_t bytes, bool after_switch) {
	void *mapping = l3b_backing_map(fd, bytes);
	if (mapping == MAP_FAILED) {
		return false;
	}
	struct l3b_intent_fixture *fixture = mapping;
	bool ready = l3b_intent_fixture_prepare(fixture, bytes) &&
	       (!after_switch || l3b_intent_fixture_switch(fixture));
	return munmap(mapping, bytes) == 0 && ready;
}

static bool l3b_test_check_intent_fd(int fd, size_t bytes, bool accepted) {
	if (bytes < sizeof(struct l3b_intent_fixture)) {
		return false;
	}
	const struct l3b_layout_header *layout = l3b_backing_attach(fd, bytes, &l3b_intent_fixture_spec);
	if (layout == NULL) {
		return false;
	}
	struct l3b_intent_fixture *fixture = (void *)layout;
	const struct l3b_pool_view pool = l3b_intent_fixture_pool(layout);
	enum l3b_intent_result expected = accepted ? L3B_INTENT_ACCEPTED : L3B_INTENT_NOT_ACCEPTED;
	bool matches = l3b_root_intent_classify(pool, &fixture->root, &fixture->guard, &fixture->intent, 0, 1) == expected;
	return munmap(fixture, bytes) == 0 && matches;
}
*/
import "C"

// RootIntentClassificationFailure returns the failed intent checkpoint, or zero.
func RootIntentClassificationFailure() uint32 {
	return uint32(C.l3b_test_intent_classification())
}

// PrepareSharedIntent leaves a sealed intent before or after its acceptance CAS.
func PrepareSharedIntent(fd, bytes int, accepted bool) bool {
	return bool(C.l3b_test_prepare_intent_fd(C.int(fd), C.size_t(bytes), C.bool(accepted)))
}

// CheckSharedIntent reattaches the backing and checks the current root's intent.
func CheckSharedIntent(fd, bytes int, accepted bool) bool {
	return bool(C.l3b_test_check_intent_fd(C.int(fd), C.size_t(bytes), C.bool(accepted)))
}
