package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "objects/l3b/api/l3b_catalogue.h"
#include "objects/l3b/api/l3b_launch_roster.h"
#include "objects/l3b/api/l3b_instance_profile.h"
#include "objects/l3b/api/l3b_name.h"
#include "modules/l3b/internal/authority/guest_catalogue.h"

static int l3b_snapshot_catalogue(int fd, uint64_t *location, uint64_t *phase) {
        struct l3b_instance_authority snapshot;
        if (pread(fd, &snapshot, sizeof(snapshot), sizeof(struct l3b_layout_header)) != sizeof(snapshot)) return -1;
        *location = snapshot.catalogue.location;
        *phase = snapshot.mutation.phase;
        return 0;
}

struct l3b_unsealed_fixture_profile {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[3];
};

static bool l3b_unsealed_fixture_profile(struct l3b_unsealed_fixture_profile *out, const uint8_t *digest) {
	const uint64_t bytes = sizeof(struct l3b_catalogue);
	if (!l3b_instance_profile_make(&out->profile, 7, digest, (struct l3b_instance_capacity){
		.participants = 1, .guards = 1, .blocks = 3, .payload_bytes = 3 * bytes, .claims_per_participant = 3,
	})) {
		return false;
	}
	const uint64_t offset = out->profile.layout.pools.offset;
	for (size_t i = 0; i < 3; ++i) {
		out->blocks[i] = (struct l3b_layout_extent){offset + i * bytes, bytes};
	}
	return true;
}

struct l3b_fixture_catalogue {
	struct l3b_allocation_header allocation;
	struct l3b_name name;
};

struct l3b_instance_fixture {
	struct l3b_layout_header header;
	struct l3b_instance_authority authority;
	struct l3b_enrollment_slot slots[2];
	struct l3b_pool_block blocks[1];
	struct l3b_pool_claim claims[2][2];
	struct l3b_root_guard guard;
	struct l3b_fixture_catalogue catalogue;
	uint64_t payload;
};

static const struct l3b_instance_capacity l3b_fixture_capacity = {
	.participants = 2,
	.guards = 1,
	.blocks = 1,
	.payload_bytes = sizeof(struct l3b_fixture_catalogue) + sizeof(uint64_t),
	.claims_per_participant = 2,
};

struct l3b_fixture_digest {
	uint8_t bytes[L3B_LAYOUT_DIGEST_BYTES];
};

struct l3b_reopen_fixture_values {
	uint64_t control_participant;
	uint64_t dataplane_participant;
	uint64_t retained_location;
	uint64_t retained_identity;
	uint64_t retained_operation;
	uint64_t second_retained_location;
	uint64_t second_retained_identity;
	uint64_t second_retained_operation;
	uint64_t roster_location;
	uint64_t roster_identity;
	uint64_t roster_operation;
	uint64_t retained_owner;
	uint64_t second_retained_owner;
	uint64_t roster_owner;
	uint64_t retained_block_claim;
	uint64_t second_retained_block_claim;
	uint64_t roster_block_claim;
};

static bool l3b_reopen_fixture_profile(
	struct l3b_instance_profile *profile,
	struct l3b_layout_extent blocks[14],
	struct l3b_fixture_digest digest
) {
	if (!l3b_instance_profile_make(profile, 7, digest.bytes,
		(struct l3b_instance_capacity){
			.participants = 2, .guards = 1, .blocks = 14,
			.payload_bytes = 14 * 64, .claims_per_participant = 14,
		})) {
		return false;
	}
	uint64_t offset = profile->layout.pools.offset;
	for (size_t index = 0; index < 14; ++index) {
		blocks[index] = (struct l3b_layout_extent){offset, 64};
		offset += 64;
	}
	return true;
}

static bool l3b_reopen_fixture_snapshot(
	int fd,
	struct l3b_fixture_digest digest,
	struct l3b_reopen_fixture_values *values
) {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[14];
	if (!l3b_reopen_fixture_profile(&profile, blocks, digest)) {
		return false;
	}
	const struct l3b_layout_header *layout =
		l3b_backing_map(fd, profile.mapping_bytes);
	if (layout == MAP_FAILED) {
		return false;
	}
	const uint32_t phase = __atomic_load_n(&layout->phase, __ATOMIC_SEQ_CST);
	if (phase != L3B_LAYOUT_READY && phase != L3B_LAYOUT_CLOSED) {
		munmap((void *)layout, profile.mapping_bytes);
		return false;
	}
	// Validate the immutable header without reopening the mapped instance.
	struct l3b_layout_header header = *layout;
	header.phase = L3B_LAYOUT_READY;
	if (l3b_layout_attach(&header, profile.mapping_bytes, &profile.layout) == NULL) {
		munmap((void *)layout, profile.mapping_bytes);
		return false;
	}
	struct l3b_instance_view view = l3b_instance_view(layout, profile.participants);
	if (view.layout == NULL || view.authority->slot_count != profile.participants) {
		munmap((void *)layout, profile.mapping_bytes);
		return false;
	}
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view.layout, &profile, blocks);
	const uint64_t second_retained_token = l3b_instance_claim_location(&profile, 0, 5);
	const uint64_t retained_token = l3b_instance_claim_location(&profile, 0, 6);
	const uint64_t roster_token = l3b_instance_claim_location(&profile, 1, 7);
	const struct l3b_pool_claim *second_retained = l3b_pool_claim_record(pool, second_retained_token);
	const struct l3b_pool_claim *retained = l3b_pool_claim_record(pool, retained_token);
	const struct l3b_pool_claim *roster = l3b_pool_claim_record(pool, roster_token);
	const bool valid = pool.blocks != NULL && second_retained != NULL && retained != NULL && roster != NULL;
	if (valid) {
		*values = (struct l3b_reopen_fixture_values){
			.control_participant = view.slots[0].incarnation,
			.dataplane_participant = view.slots[1].incarnation,
			.retained_location = retained->allocation.location,
			.retained_identity = retained->allocation.identity,
			.retained_operation = retained->operation,
			.second_retained_location = second_retained->allocation.location,
			.second_retained_identity = second_retained->allocation.identity,
			.second_retained_operation = second_retained->operation,
			.roster_location = roster->allocation.location,
			.roster_identity = roster->allocation.identity,
			.roster_operation = roster->operation,
			.retained_owner = retained->participant,
			.second_retained_owner = second_retained->participant,
			.roster_owner = roster->participant,
			.retained_block_claim = pool.blocks[6].claim,
			.second_retained_block_claim = pool.blocks[5].claim,
			.roster_block_claim = pool.blocks[7].claim,
		};
	}
	munmap((void *)view.layout, profile.mapping_bytes);
	return valid;
}

static bool l3b_reopen_fixture_seed(
	int fd,
	struct l3b_fixture_digest digest,
	struct l3b_reopen_fixture_values *values
) {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[14];
	if (!l3b_reopen_fixture_profile(&profile, blocks, digest)) {
		return false;
	}
	struct l3b_instance_view view = l3b_instance_attach_profiled(fd, &profile, blocks);
	if (view.layout == NULL) {
		return false;
	}
	if (view.slots[0].incarnation == 0 || view.slots[1].incarnation == 0) {
		munmap((void *)view.layout, profile.mapping_bytes);
		return false;
	}
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view.layout, &profile, blocks);
	const uint64_t second_retained_token = l3b_instance_claim_location(&profile, 0, 5);
	const uint64_t retained_token = l3b_instance_claim_location(&profile, 0, 6);
	const uint64_t roster_token = l3b_instance_claim_location(&profile, 1, 7);
	struct l3b_pool_claim *second_retained = (void *)l3b_pool_claim_record(pool, second_retained_token);
	struct l3b_pool_claim *retained = (void *)l3b_pool_claim_record(pool, retained_token);
	struct l3b_pool_claim *roster = (void *)l3b_pool_claim_record(pool, roster_token);
	const uint64_t identities = l3b_allocation_reserve_ids(&view.authority->identity_high_water, 3);
	struct l3b_allocation_header *second_retained_payload = l3b_layout_resolve(view.layout,
		L3B_LAYOUT_POOLS, blocks[5].offset, sizeof(*second_retained_payload),
		_Alignof(struct l3b_allocation_header));
	struct l3b_allocation_header *retained_payload = l3b_layout_resolve(view.layout,
		L3B_LAYOUT_POOLS, blocks[6].offset, sizeof(*retained_payload),
		_Alignof(struct l3b_allocation_header));
	struct l3b_allocation_header *roster_payload = l3b_layout_resolve(view.layout,
		L3B_LAYOUT_POOLS, blocks[7].offset, sizeof(*roster_payload),
		_Alignof(struct l3b_allocation_header));
	const bool valid = pool.blocks != NULL && second_retained != NULL && retained != NULL && roster != NULL &&
		identities != 0 && second_retained_payload != NULL && retained_payload != NULL && roster_payload != NULL;
	if (valid) {
		*second_retained = (struct l3b_pool_claim){
			{blocks[5].offset, identities}, view.slots[0].incarnation, 51,
		};
		*retained = (struct l3b_pool_claim){
			{blocks[6].offset, identities + 1}, view.slots[0].incarnation, 61,
		};
		*roster = (struct l3b_pool_claim){
			{blocks[7].offset, identities + 2}, view.slots[1].incarnation, 71,
		};
		second_retained_payload->identity = identities;
		retained_payload->identity = identities + 1;
		roster_payload->identity = identities + 2;
		pool.blocks[5].claim = second_retained_token;
		pool.blocks[6].claim = retained_token;
		pool.blocks[7].claim = roster_token;
	}
	munmap((void *)view.layout, profile.mapping_bytes);
	return valid && l3b_reopen_fixture_snapshot(fd, digest, values);
}

static bool l3b_reopen_fixture_force_partial_roster_cleanup(
	int fd, struct l3b_fixture_digest digest
) {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[14];
	if (!l3b_reopen_fixture_profile(&profile, blocks, digest)) {
		return false;
	}
	struct l3b_instance_view view = l3b_instance_attach_profiled(fd, &profile, blocks);
	if (view.layout == NULL) {
		return false;
	}
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view.layout, &profile, blocks);
	const uint64_t token = l3b_instance_claim_location(&profile, 1, 7);
	struct l3b_pool_claim *record = (void *)l3b_pool_claim_record(pool, token);
	const bool valid = pool.blocks != NULL && record != NULL &&
		pool.blocks[7].claim == token && record->operation != 0;
	if (valid) {
		pool.blocks[7].claim = 0;
		record->allocation.location = 0;
		record->allocation.identity = 0;
		record->participant = 0;
	}
	munmap((void *)view.layout, profile.mapping_bytes);
	return valid;
}

static bool fixture_counter_roster(int fd, struct l3b_fixture_digest digest, uint64_t policy_bytes, uint64_t counter_bytes, uint64_t *offset, uint64_t *counter) {
	uint64_t sizes[] = {128, policy_bytes, 304, 304, 80, 176, 2048, 512, 304, 176, counter_bytes, 128, 256, 256};
	struct l3b_instance_profile profile;
	uint64_t total = 0;
	for (size_t i = 0; i < 14; ++i) total += sizes[i];
	if (!l3b_instance_profile_make(&profile, 19, digest.bytes, (struct l3b_instance_capacity){.participants=2,.guards=4,.blocks=14,.payload_bytes=total,.claims_per_participant=14})) return false;
	struct l3b_layout_extent blocks[14];
	uint64_t pos = profile.layout.pools.offset;
	for (size_t i = 0; i < 14; ++i) { blocks[i]=(struct l3b_layout_extent){pos,sizes[i]}; pos+=sizes[i]; }
        struct l3b_instance_view v = l3b_instance_attach_profiled(fd,&profile,blocks);
        if (!v.layout) return false;
        struct l3b_pool_view pool=l3b_instance_profile_attach_pool(v.layout,&profile,blocks);
        uint64_t token=l3b_instance_claim_location(&profile,1,0);
        struct l3b_pool_claim *claim=(void*)l3b_pool_claim_record(pool,token);
        struct l3b_launch_roster *r=(void*)((char*)v.layout+blocks[7].offset);
        if (!claim || !pool.blocks || v.slots[0].incarnation!=2 || v.slots[1].incarnation!=1) { munmap((void*)v.layout,profile.mapping_bytes); return false; }
        v.authority->identity_high_water=20;
        *claim=(struct l3b_pool_claim){{blocks[7].offset,3},1,4};pool.blocks[7].claim=token;
        r->allocation.identity=3; r->dp_incarnation=1; r->expected_count=2; r->format=L3B_ROSTER_FORMAT;
        r->entries[0]=(struct l3b_worker_launch){5,6};r->entries[1]=(struct l3b_worker_launch){7,8};
	*offset=blocks[7].offset+offsetof(struct l3b_launch_roster,ready_count);*counter=blocks[10].offset;
        return munmap((void*)v.layout,profile.mapping_bytes)==0;
}

static struct l3b_instance_owner l3b_unsealed_fixture_create(struct l3b_fixture_digest digest, size_t *bytes) {
	struct l3b_unsealed_fixture_profile fixture;
	if (!l3b_unsealed_fixture_profile(&fixture, digest.bytes)) {
		return (struct l3b_instance_owner){.fd = -1};
	}
	*bytes = fixture.profile.mapping_bytes;
	return l3b_instance_create_profiled(&fixture.profile, fixture.blocks);
}

static struct l3b_instance_view l3b_unsealed_fixture_prepare(
	int fd, struct l3b_fixture_digest digest, uint64_t incarnation, bool settle) {
	struct l3b_unsealed_fixture_profile fixture;
	if (!l3b_unsealed_fixture_profile(&fixture, digest.bytes)) {
		return (struct l3b_instance_view){0};
	}
	const struct l3b_instance_profile *profile = &fixture.profile;
	const struct l3b_instance_view view = l3b_instance_attach_profiled(fd, profile, fixture.blocks);
	if (view.layout == NULL) {
		return view;
	}
	struct l3b_enrollment_slot *held = l3b_instance_enter(&view, 0, 1, incarnation);
	if (held == NULL || !l3b_guest_catalogue_publish(&view, held, profile, fixture.blocks, incarnation)) {
		goto failed;
	}
	const uint64_t operation = l3b_catalogue_mutation_begin(&view, 0, 1, incarnation);
	const uint64_t identity = l3b_allocation_reserve_ids(&view.authority->identity_high_water, settle ? 2 : 1);
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view.layout, profile, fixture.blocks);
	const uint64_t token = l3b_instance_claim_location(profile, 0, 1);
	struct l3b_pool_claim *claim = (void *)l3b_pool_claim_record(pool, token);
	if (operation == 0 || identity == 0 || claim == NULL) {
		goto failed;
	}
	const struct l3b_allocation_ref ref = {fixture.blocks[1].offset, identity};
	*claim = (struct l3b_pool_claim){ref, incarnation, operation};
	const struct l3b_allocation_header *payload = l3b_pool_claim_payload(pool, &pool.blocks[1], token, ref);
	uint64_t free_token = 0;
	if (payload == NULL || payload->identity != 0 ||
	    !__atomic_compare_exchange_n(&pool.blocks[1].claim, &free_token, token,
		false, __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST)) {
		goto failed;
	}
	if (!settle) {
		// Stop before any payload write or leave.
		return view;
	}
	const uint64_t second = l3b_instance_claim_location(profile, 0, 2);
	struct l3b_pool_claim *next = (void *)l3b_pool_claim_record(pool, second);
	if (next == NULL) {
		goto failed;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.block = 2, .cell = 2, .incarnation = incarnation, .epoch = 1,
		.operation = operation, .allocation = {fixture.blocks[2].offset, identity + 1},
	};
	*next = (struct l3b_pool_claim){attempt.allocation, incarnation, operation};
	if (l3b_instance_claim_block(&view, profile, pool, &attempt) == NULL) {
		goto failed;
	}
	l3b_enrollment_leave(held);
	return view;

failed:
	if (held != NULL) {
		l3b_enrollment_leave(held);
	}
	munmap((void *)view.layout, profile->mapping_bytes);
	return (struct l3b_instance_view){0};
}

static bool l3b_unsealed_fixture_release_one(const struct l3b_instance_view *view, struct l3b_fixture_digest digest) {
	struct l3b_unsealed_fixture_profile fixture;
	if (!l3b_unsealed_fixture_profile(&fixture, digest.bytes)) {
		return false;
	}
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view->layout, &fixture.profile, fixture.blocks);
	struct l3b_root_guard *guard = l3b_layout_resolve(view->layout, L3B_LAYOUT_ROSTER,
		fixture.profile.layout.roster.offset, sizeof(*guard), _Alignof(struct l3b_root_guard));
	if (pool.blocks == NULL || !l3b_catalogue_is_drained(view, 1, pool, guard) ||
	    view->authority->catalogue.location != fixture.blocks[0].offset ||
	    view->authority->mutation.phase != L3B_CATALOGUE_PREPARING) {
		return false;
	}
	const uint64_t token = l3b_instance_claim_location(&fixture.profile, 0, 1);
	const struct l3b_pool_claim *claim = l3b_pool_claim_record(pool, token);
	// The owner has delegated one release of an unpublished reservation.
	return pool.blocks[2].claim == l3b_instance_claim_location(&fixture.profile, 0, 2) &&
		claim != NULL && claim->participant == view->authority->mutation.owner &&
		claim->operation == view->authority->mutation.intent.operation &&
		l3b_pool_release_detached(pool, 1, token, claim->allocation, false);
}

static uint32_t l3b_unsealed_fixture_recover(
	struct l3b_instance_owner *owner, struct l3b_fixture_digest digest, uint64_t incarnation, bool partial) {
	struct l3b_unsealed_fixture_profile fixture;
	if (!l3b_unsealed_fixture_profile(&fixture, digest.bytes)) {
		return 1;
	}
	const struct l3b_instance_view *view = &owner->view;
	const struct l3b_instance_profile *profile = &fixture.profile;
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view->layout, profile, fixture.blocks);
	struct l3b_root_guard *guard = l3b_layout_resolve(view->layout, L3B_LAYOUT_ROSTER,
		profile->layout.roster.offset, sizeof(*guard), _Alignof(struct l3b_root_guard));
	if (pool.blocks == NULL || guard == NULL ||
	    (!partial && (l3b_instance_finish_close(owner, 1) ||
		l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard)))) {
		return 2;
	}
	const uint64_t root_token = l3b_instance_claim_location(profile, 0, 0);
	const uint64_t first_token = partial ? 0 : l3b_instance_claim_location(profile, 0, 1);
	const uint64_t second_token = partial ? l3b_instance_claim_location(profile, 0, 2) : 0;
	if (pool.blocks[0].claim != root_token || pool.blocks[1].claim != first_token || pool.blocks[2].claim != second_token ||
	    view->authority->mutation.phase != L3B_CATALOGUE_PREPARING ||
	    view->authority->catalogue.location != fixture.blocks[0].offset ||
	    (partial ? !l3b_catalogue_is_drained(view, 1, pool, guard) :
		!l3b_instance_finish_fenced_close(owner, 1, &incarnation, 1))) {
		return 3;
	}
	if (!l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
	    !l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
	    pool.blocks[0].claim != root_token || pool.blocks[1].claim != 0 || pool.blocks[2].claim != 0 ||
	    view->authority->mutation.phase != L3B_CATALOGUE_ABORTED_UNSEALED ||
	    view->authority->catalogue.location != fixture.blocks[0].offset ||
	    l3b_gate_open_epoch(&view->authority->gate) != 0 || guard->location != 0) {
		return 4;
	}
	return 0;
}

static struct l3b_layout_spec l3b_instance_test_profile(struct l3b_fixture_digest digest) {
	struct l3b_instance_profile profile;
	if (!l3b_instance_profile_make(&profile, 7, digest.bytes, l3b_fixture_capacity) ||
	    profile.mapping_bytes != sizeof(struct l3b_instance_fixture) ||
	    profile.layout.authority.offset != offsetof(struct l3b_instance_fixture, authority) ||
	    profile.block_table != offsetof(struct l3b_instance_fixture, blocks) ||
	    profile.claim_table != offsetof(struct l3b_instance_fixture, claims) ||
	    profile.layout.roster.offset != offsetof(struct l3b_instance_fixture, guard) ||
	    profile.layout.pools.offset != offsetof(struct l3b_instance_fixture, catalogue)) {
		return (struct l3b_layout_spec){0};
	}
	return profile.layout;
}

static void l3b_fixture_name(uint8_t *bytes, size_t length) {
	memset(bytes, 'A', length);
	bytes[length - 1] = '.';
}

static bool l3b_instance_test_initialize(const struct l3b_instance_view *view, void *context __attribute__((unused))) {
	const struct l3b_layout_extent block = {offsetof(struct l3b_instance_fixture, catalogue), sizeof(struct l3b_fixture_catalogue)};
	struct l3b_pool_block *blocks = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		offsetof(struct l3b_instance_fixture, blocks), sizeof(*blocks), _Alignof(struct l3b_pool_block));
	uint64_t *payload = l3b_layout_resolve(view->layout, L3B_LAYOUT_POOLS,
		offsetof(struct l3b_instance_fixture, payload), sizeof(*payload), _Alignof(uint64_t));
	struct l3b_fixture_catalogue *catalogue = l3b_layout_resolve(view->layout, L3B_LAYOUT_POOLS,
		block.offset, sizeof(*catalogue), _Alignof(struct l3b_fixture_catalogue));
	if (blocks == NULL || payload == NULL || catalogue == NULL) {
		return false;
	}
	blocks[0].storage = block;
	uint8_t name[L3B_NAME_MAX];
	l3b_fixture_name(name, sizeof(name));
	if (!l3b_name_set(&catalogue->name, name, sizeof(name))) {
		return false;
	}
	catalogue->allocation.identity = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 2);
	const uint64_t first_participant = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 2);
	view->slots[0].incarnation = first_participant;
	view->slots[1].incarnation = first_participant + 1;
	*payload = 42;
	return catalogue->allocation.identity == 1 && first_participant == 3 &&
		l3b_root_publish(&view->authority->catalogue, 0, block.offset);
}

static struct l3b_enrollment_slot *l3b_fixture_enter(const struct l3b_instance_view *view, size_t slot, uint64_t epoch) {
	return l3b_instance_enter(view, slot, epoch, 3 + slot);
}

struct l3b_instance_fixture_settlement {
	size_t attempts;
	uint64_t epoch;
	uint64_t value;
	bool prove;
};

static bool l3b_instance_test_settle(const struct l3b_instance_view *view, uint64_t epoch, void *context) {
	struct l3b_instance_fixture_settlement *settlement = context;
	++settlement->attempts;
	uint64_t *payload = l3b_layout_resolve(view->layout, L3B_LAYOUT_POOLS,
		offsetof(struct l3b_instance_fixture, payload), sizeof(*payload), _Alignof(uint64_t));
	if (epoch != settlement->epoch || payload == NULL || *payload != settlement->value ||
	    __atomic_load_n(&view->layout->phase, __ATOMIC_SEQ_CST) != L3B_LAYOUT_CLOSED ||
	    l3b_gate_open_epoch(&view->authority->gate) != 0) {
		return false;
	}
	if (epoch == 1) {
		*payload = settlement->prove ? 44 : 43;
	}
	return settlement->prove;
}

static struct l3b_instance_owner l3b_instance_test_create(struct l3b_fixture_digest digest) {
	const struct l3b_layout_spec expected = l3b_instance_test_profile(digest);
	return l3b_instance_create(sizeof(struct l3b_instance_fixture), &expected,
		2, l3b_instance_test_initialize, NULL);
}

static bool l3b_instance_test_reopen(struct l3b_instance_owner *owner) {
	struct l3b_instance_fixture_settlement settlement = {.epoch = 1, .value = 42, .prove = true};
	return l3b_instance_settle_and_reopen(owner, 1, l3b_instance_test_settle, &settlement);
}

static uint32_t l3b_instance_test_child(int fd, struct l3b_fixture_digest digest, uint64_t epoch, size_t slot, uint64_t expected_value) {
	const size_t bytes = sizeof(struct l3b_instance_fixture);
	const struct l3b_layout_spec expected = l3b_instance_test_profile(digest);
	// Do not count failure to map the sealed descriptor as an expected rejection.
	void *base = l3b_backing_map(fd, bytes);
	if (base == MAP_FAILED || munmap(base, bytes) != 0) {
		return 4;
	}
	errno = 0;
	struct l3b_instance_view view = l3b_instance_attach(fd, bytes, &expected, 2);
	if (view.layout == NULL) {
		return errno == EINVAL ? 1 : 4;
	}
	struct l3b_enrollment_slot *held = l3b_fixture_enter(&view, slot, epoch);
	uint32_t result = 2;
	if (held != NULL) {
		const uint64_t *payload = l3b_layout_resolve(view.layout, L3B_LAYOUT_POOLS,
			offsetof(struct l3b_instance_fixture, payload), sizeof(*payload), _Alignof(uint64_t));
		struct l3b_root_guard *guard = l3b_layout_resolve(view.layout, L3B_LAYOUT_ROSTER,
			expected.roster.offset, sizeof(*guard), _Alignof(struct l3b_root_guard));
		const struct l3b_layout_extent block = {expected.pools.offset, sizeof(struct l3b_fixture_catalogue)};
		const struct l3b_layout_extent claim_cells = {offsetof(struct l3b_instance_fixture, claims), sizeof(((struct l3b_instance_fixture *)0)->claims)};
		const struct l3b_pool_view pool = l3b_pool_attach(view.layout,
			offsetof(struct l3b_instance_fixture, blocks), &block, 1, claim_cells);
		bool catalogue_proved = false;
		if (pool.blocks != NULL && guard != NULL && l3b_root_acquire_once(&view.authority->catalogue, guard) == L3B_ROOT_ACQUIRED) {
			const struct l3b_fixture_catalogue *catalogue = l3b_allocation_resolve_guarded(view.layout, guard,
				(struct l3b_allocation_ref){block.offset, 1}, block, sizeof(*catalogue), _Alignof(struct l3b_fixture_catalogue));
			uint8_t name[L3B_NAME_MAX];
			l3b_fixture_name(name, sizeof(name));
			catalogue_proved = catalogue != NULL && memcmp(catalogue->name.bytes, name, sizeof(name)) == 0 &&
				catalogue->name.bytes[sizeof(name)] == '\0';
			l3b_root_guard_release(guard);
		}
		result = held == &view.slots[slot] &&
			__atomic_load_n(&view.slots[slot].held_epoch, __ATOMIC_SEQ_CST) == epoch &&
			__atomic_load_n(&view.slots[1 - slot].held_epoch, __ATOMIC_SEQ_CST) == 0 &&
			payload != NULL && *payload == expected_value && catalogue_proved &&
			__atomic_load_n(&view.authority->identity_high_water, __ATOMIC_SEQ_CST) == 4 ? 0 : 3;
		l3b_enrollment_leave(held);
	}
	munmap((void *)view.layout, bytes);
	return result;
}

static bool l3b_instance_test_rejects_short_attach(const struct l3b_layout_spec *short_profile) {
	const size_t bytes = sizeof(struct l3b_instance_fixture);
	int fd = l3b_backing_create(bytes);
	if (fd < 0) {
		return false;
	}
	struct l3b_instance_fixture *fixture = l3b_backing_map(fd, bytes);
	if (fixture == MAP_FAILED) {
		close(fd);
		return false;
	}
	struct l3b_layout_header *header = l3b_layout_begin(fixture, bytes, short_profile);
	fixture->authority.gate.state = 1;
	fixture->authority.slot_count = 2;
	bool ready = header != NULL && l3b_layout_publish_ready(header);
	munmap(fixture, bytes);
	const struct l3b_layout_header *envelope = ready ? l3b_backing_attach(fd, bytes, short_profile) : NULL;
	bool rejected = false;
	if (envelope != NULL) {
		munmap((void *)envelope, bytes);
		struct l3b_instance_view participant = l3b_instance_attach(fd, bytes, short_profile, 2);
		rejected = participant.layout == NULL;
		if (!rejected) {
			munmap((void *)participant.layout, bytes);
		}
	}
	close(fd);
	return rejected;
}

static uint32_t l3b_test_instance_admission(struct l3b_fixture_digest digest) {
	const size_t bytes = sizeof(struct l3b_instance_fixture);
	const size_t pools = offsetof(struct l3b_instance_fixture, payload);
	const struct l3b_layout_spec expected = l3b_instance_test_profile(digest);
	struct l3b_layout_spec truncated = expected;
	truncated.authority.bytes = offsetof(struct l3b_instance_fixture, blocks) -
		truncated.authority.offset - 1;
	struct l3b_instance_owner short_owner = l3b_instance_create(bytes, &truncated, 2, l3b_instance_test_initialize, NULL);
	if (short_owner.fd >= 0) {
		munmap((void *)short_owner.view.layout, bytes);
		close(short_owner.fd);
		return 8;
	}
	if (!l3b_instance_test_rejects_short_attach(&truncated)) {
		return 9;
	}
	struct l3b_instance_owner owner = l3b_instance_test_create(digest);
	if (owner.fd < 0) {
		return 1;
	}
	struct l3b_layout_spec wrong = expected;
	wrong.digest[0]++;
	struct l3b_instance_view participant = l3b_instance_attach(owner.fd, bytes, &expected, 2);
	uint32_t failure = 2;
	if (participant.layout == NULL) {
		goto done;
	}
	const uint64_t *payload = l3b_layout_resolve(participant.layout, L3B_LAYOUT_POOLS, pools, sizeof(*payload), _Alignof(uint64_t));
	if (payload == NULL || *payload != 42 || l3b_instance_attach(owner.fd, bytes, &wrong, 2).layout != NULL ||
	    l3b_instance_attach(owner.fd, bytes, &expected, 1).layout != NULL ||
	    l3b_fixture_enter(&participant, 2, 1) != NULL ||
	    l3b_instance_enter(&participant, 1, 1, 3) != NULL ||
	    l3b_instance_enter(&participant, 0, 1, 0) != NULL) {
		goto mapped;
	}
	failure = 3;
	struct l3b_instance_fixture_settlement settlement = {.epoch = 1, .value = 42};
	struct l3b_enrollment_slot *held = l3b_fixture_enter(&participant, 1, 1);
	if (held == NULL || l3b_instance_finish_close(&owner, 2) || l3b_instance_finish_close(&owner, 1) ||
	    l3b_instance_attach(owner.fd, bytes, &expected, 2).layout != NULL ||
	    l3b_fixture_enter(&participant, 0, 1) != NULL ||
	    l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle, &settlement) || settlement.attempts != 0) {
		goto mapped;
	}
	l3b_enrollment_leave(held);
	failure = 4;
	if (l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle, &settlement) ||
	    !l3b_instance_finish_close(&owner, 1) || settlement.attempts != 0) {
		goto mapped;
	}
	// Model an entrant paused between publishing HELD and rechecking the gate.
	__atomic_store_n(&participant.slots[1].held_epoch, 1, __ATOMIC_SEQ_CST);
	if (l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle, &settlement) || settlement.attempts != 0) {
		goto mapped;
	}
	l3b_enrollment_leave(&participant.slots[1]);
	failure = 5;
	if (l3b_instance_settle_and_reopen(&owner, 2, l3b_instance_test_settle, &settlement) ||
	    l3b_instance_settle_and_reopen(&owner, 1, NULL, NULL) || settlement.attempts != 0 ||
	    l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle, &settlement) || settlement.attempts != 1 ||
	    *payload != 43 ||
	    l3b_instance_attach(owner.fd, bytes, &expected, 2).layout != NULL ||
	    l3b_fixture_enter(&participant, 0, 2) != NULL) {
		goto mapped;
	}
	settlement.value = 43;
	settlement.prove = true;
	if (!l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle, &settlement) || settlement.attempts != 2 ||
	    l3b_fixture_enter(&participant, 1, 1) != NULL ||
	    l3b_instance_finish_close(&owner, 1)) {
		goto mapped;
	}
	held = l3b_fixture_enter(&participant, 1, 2);
	if (held == NULL || *payload != 44) {
		goto mapped;
	}
	l3b_enrollment_leave(held);
	failure = 6;
	struct l3b_instance_view replacement = l3b_instance_attach(owner.fd, bytes, &expected, 2);
	if (replacement.layout == NULL) {
		goto mapped;
	}
	held = l3b_fixture_enter(&replacement, 1, 2);
	const uint64_t *reopened_payload = l3b_layout_resolve(replacement.layout, L3B_LAYOUT_POOLS, pools, sizeof(*payload), _Alignof(uint64_t));
	bool saw_settlement = held != NULL && reopened_payload != NULL && *reopened_payload == 44;
	if (held != NULL) {
		l3b_enrollment_leave(held);
	}
	munmap((void *)replacement.layout, bytes);
	if (!saw_settlement) {
		goto mapped;
	}
	settlement.epoch = 2;
	settlement.value = 44;
	if (!l3b_instance_finish_close(&owner, 2) ||
	    !l3b_instance_settle_and_reopen(&owner, 2, l3b_instance_test_settle, &settlement) || settlement.attempts != 3) {
		goto mapped;
	}
	held = l3b_fixture_enter(&participant, 1, 3);
	if (held == NULL) {
		goto mapped;
	}
	l3b_enrollment_leave(held);
	// Skip unused epochs to exercise the encoding boundary, not allocation time.
	const uint64_t last = L3B_GATE_CLOSED_BIT - 1;
	__atomic_store_n(&owner.view.authority->gate.state, last - 1, __ATOMIC_SEQ_CST);
	settlement.epoch = last - 1;
	failure = 7;
	if (!l3b_instance_finish_close(&owner, last - 1) ||
	    !l3b_instance_settle_and_reopen(&owner, last - 1, l3b_instance_test_settle, &settlement) ||
	    settlement.attempts != 4) {
		goto mapped;
	}
	held = l3b_fixture_enter(&participant, 1, last);
	if (held == NULL) {
		goto mapped;
	}
	l3b_enrollment_leave(held);
	if (!l3b_instance_finish_close(&owner, last)) {
		goto mapped;
	}
	settlement.epoch = last;
	if (!l3b_instance_settle_and_reopen(&owner, last, l3b_instance_test_settle, &settlement) && settlement.attempts == 4 &&
	    l3b_gate_drained(&owner.view.authority->gate, last, owner.view.slots, owner.view.slot_count) &&
	    __atomic_load_n(&owner.view.layout->phase, __ATOMIC_SEQ_CST) == L3B_LAYOUT_CLOSED) {
		failure = 0;
	}
mapped:
	munmap((void *)participant.layout, bytes);
done:
	munmap((void *)owner.view.layout, bytes);
	close(owner.fd);
	return failure;
}

static bool l3b_name_test_roundtrip(size_t length) {
	uint8_t bytes[L3B_NAME_MAX + 1];
	l3b_fixture_name(bytes, sizeof(bytes));
	struct l3b_name name;
	memset(&name, 0x7f, sizeof(name));
	if (length == 0 || length > L3B_NAME_MAX) {
		return !l3b_name_set(&name, bytes, length) && name.bytes[0] == 0x7f;
	}
	if (!l3b_name_set(&name, bytes, length) || memcmp(name.bytes, bytes, length) != 0) {
		return false;
	}
	for (size_t idx = length; idx < sizeof(name); ++idx) {
		if (name.bytes[idx] != '\0') {
			return false;
		}
	}
	const struct l3b_name original = name;
	const uint8_t rejected[] = {0, ' ', 0x80};
	for (size_t idx = 0; idx < sizeof(rejected); ++idx) {
		bytes[length - 1] = rejected[idx];
		if (l3b_name_set(&name, bytes, length) || memcmp(&name, &original, sizeof(name)) != 0) {
			return false;
		}
	}
	return true;
}

static bool l3b_profile_test_invalid_capacity(void) {
	const uint8_t digest[L3B_LAYOUT_DIGEST_BYTES] = {1};
	const struct l3b_instance_capacity cases[] = {
		{0, 1, 1, 8, 1}, {1, 0, 1, 8, 1}, {1, 1, 0, 8, 1}, {1, 1, 1, 7, 1},
		{UINT64_MAX, 1, 1, 8, 1}, {1, UINT64_MAX, 1, 8, 1},
		{1, 1, UINT64_MAX, 8, 1}, {1, 1, 1, UINT64_MAX, 1},
		{1, 1, 1, 8, 0},
		{1, 1, 1, 8, UINT64_MAX / sizeof(struct l3b_pool_claim) + 1},
		{2, 1, 1, 8, INT64_MAX / sizeof(struct l3b_pool_claim) / 2 + 1},
	};
	for (size_t idx = 0; idx < sizeof(cases) / sizeof(cases[0]); ++idx) {
		struct l3b_instance_profile profile = {.mapping_bytes = 7};
		if (l3b_instance_profile_make(&profile, 1, digest, cases[idx]) || profile.mapping_bytes != 7) {
			return false;
		}
	}
	return true;
}

static bool l3b_instance_test_claim_cells(const struct l3b_instance_profile *profile, const struct l3b_layout_header *layout) {
	const size_t stride = sizeof(struct l3b_pool_claim);
	uint64_t next = profile->block_table + 2 * sizeof(struct l3b_pool_block);
	for (size_t slot = 0; slot < 2; ++slot) {
		for (size_t index = 0; index < 2; ++index) {
			uint64_t offset = l3b_instance_claim_location(profile, slot, index);
			const struct l3b_pool_claim *cell = l3b_layout_resolve(layout, L3B_LAYOUT_AUTHORITY,
				offset, stride, _Alignof(struct l3b_pool_claim));
			if (offset != next || cell == NULL || cell->allocation.location != 0 ||
			    cell->allocation.identity != 0 || cell->participant != 0 || cell->operation != 0) {
				return false;
			}
			next += stride;
		}
	}
	return next == profile->layout.roster.offset &&
		l3b_instance_claim_location(profile, 2, 0) == 0 &&
		l3b_instance_claim_location(profile, 0, 2) == 0 &&
		l3b_instance_claim_location(profile, SIZE_MAX, SIZE_MAX) == 0;
}

static bool l3b_instance_test_mutation_slot(const struct l3b_instance_view *view,
	uint64_t participant, uint64_t other) {
	const struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	if (l3b_catalogue_mutation_begin(view, 0, 2, participant) != 0 ||
	    l3b_catalogue_mutation_begin(view, 0, 1, other) != 0 || mutation->owner != 0) {
		return false;
	}
	const uint64_t operation = l3b_catalogue_mutation_begin(view, 0, 1, participant);
	if (operation == 0 || mutation->owner != participant || mutation->epoch != 1 ||
	    mutation->phase != L3B_CATALOGUE_PREPARING ||
	    l3b_catalogue_mutation_begin(view, 0, 1, participant) != 0 ||
	    l3b_catalogue_mutation_begin(view, 1, 1, other) != 0) {
		return false;
	}
	// This fixture observes the slot, not the authority of its references.
	const struct l3b_root_intent intent = {{8, 1}, {16, 2}, operation};
	struct l3b_root_intent invalid = intent;
	invalid.operation++;
	if (l3b_catalogue_mutation_seal(view, 0, 1, participant, &invalid) ||
	    l3b_catalogue_mutation_seal(view, 1, 1, other, &intent) ||
	    l3b_catalogue_mutation_seal(view, 0, 2, participant, &intent) ||
	    mutation->phase != L3B_CATALOGUE_PREPARING || mutation->intent.candidate.location != 0 ||
	    !l3b_catalogue_mutation_seal(view, 0, 1, participant, &intent)) {
		return false;
	}
	invalid = intent;
	invalid.candidate.identity++;
	return !l3b_catalogue_mutation_seal(view, 0, 1, participant, &invalid) &&
		mutation->phase == L3B_CATALOGUE_READY && mutation->intent.operation == operation &&
		mutation->intent.predecessor.location == intent.predecessor.location &&
		mutation->intent.predecessor.identity == intent.predecessor.identity &&
		mutation->intent.candidate.location == intent.candidate.location &&
		mutation->intent.candidate.identity == intent.candidate.identity &&
		view->authority->catalogue.location == 0;
}

static bool l3b_instance_test_claim_binding(struct l3b_instance_owner *owner,
	const struct l3b_instance_view *view, const struct l3b_instance_profile *profile,
	struct l3b_pool_view pool) {
	const uint64_t participant = l3b_instance_assign_once(owner, 0);
	const uint64_t other = l3b_instance_assign_once(owner, 1);
	const uint64_t identity = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 1);
	const struct l3b_instance_claim_attempt attempt = {
		.slot = 0, .cell = 0, .block = 0, .epoch = 1,
		.incarnation = participant, .operation = 9,
		.allocation = {pool.blocks[0].storage.offset, identity},
	};
	const uint64_t cell = l3b_instance_claim_location(profile, 0, 0);
	const uint64_t foreign = l3b_instance_claim_location(profile, 1, 0);
	struct l3b_pool_claim *record = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		cell, sizeof(*record), _Alignof(struct l3b_pool_claim));
	struct l3b_pool_claim *foreign_record = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		foreign, sizeof(*foreign_record), _Alignof(struct l3b_pool_claim));
	const struct l3b_allocation_header *payload = l3b_layout_resolve(view->layout, L3B_LAYOUT_POOLS,
		attempt.allocation.location, sizeof(*payload), _Alignof(struct l3b_allocation_header));
	if (participant == 0 || other == 0 || other == participant || identity == 0 ||
	    record == NULL || foreign_record == NULL || payload == NULL) {
		return false;
	}
	// The fixture can supply sealed-looking bytes independently of admission.
	*record = (struct l3b_pool_claim){attempt.allocation, participant, attempt.operation};
	*foreign_record = *record;
	if (l3b_instance_claim_block(view, profile, pool, &attempt) != NULL ||
	    l3b_catalogue_mutation_begin(view, 0, 1, participant) != 0) {
		return false;
	}
	struct l3b_enrollment_slot *held = l3b_instance_enter(view, 0, 1, participant);
	struct l3b_enrollment_slot *other_held = l3b_instance_enter(view, 1, 1, other);
	struct l3b_instance_claim_attempt invalid[] = {attempt, attempt, attempt, attempt};
	invalid[0].slot = 1;
	invalid[0].incarnation = other;
	invalid[1].incarnation = other;
	invalid[2].operation++;
	invalid[3].epoch++;
	bool matched = held != NULL && other_held != NULL;
	for (size_t i = 0; matched && i < sizeof(invalid) / sizeof(invalid[0]); ++i) {
		matched = l3b_instance_claim_block(view, profile, pool, &invalid[i]) == NULL &&
			pool.blocks[0].claim == 0 && payload->identity == 0;
	}
	matched = matched && l3b_instance_claim_block(view, profile, pool, &attempt) == payload &&
		pool.blocks[0].claim == cell && payload->identity == identity &&
		l3b_instance_test_mutation_slot(view, participant, other);
	if (other_held != NULL) {
		l3b_enrollment_leave(other_held);
	}
	if (held != NULL) {
		l3b_enrollment_leave(held);
	}
	return matched && l3b_pool_release_retired(pool, 0, cell, attempt.allocation) &&
		pool.blocks[0].claim == 0;
}

static uint32_t l3b_instance_test_profiled_pool(struct l3b_fixture_digest digest) {
	struct l3b_instance_profile profile;
	const struct l3b_instance_capacity capacity = {
		.participants = 2, .guards = 2, .blocks = 2,
		.payload_bytes = 32, .claims_per_participant = 2,
	};
	if (!l3b_instance_profile_make(&profile, 7, digest.bytes, capacity)) {
		return 1;
	}
	const uint64_t start = profile.layout.pools.offset;
	const struct l3b_layout_extent blocks[] = {{start, 16}, {start + 16, 16}};
	const struct l3b_layout_extent overlapping[] = {{start, 16}, {start + 8, 16}};
	const struct l3b_layout_extent different[] = {{start, 8}, {start + 8, 24}};
	struct l3b_instance_owner rejected = l3b_instance_create_profiled(&profile, overlapping);
	if (rejected.fd >= 0) {
		munmap((void *)rejected.view.layout, profile.mapping_bytes);
		close(rejected.fd);
		return 2;
	}
	struct l3b_instance_owner owner = l3b_instance_create_profiled(&profile, blocks);
	if (owner.fd < 0) {
		return 3;
	}
	uint32_t failure = 4;
	struct l3b_instance_view view = l3b_instance_attach_profiled(owner.fd, &profile, different);
	if (view.layout != NULL) {
		goto attached;
	}
	struct l3b_instance_profile alias = profile;
	alias.block_table -= sizeof(struct l3b_enrollment_slot);
	failure = 5;
	view = l3b_instance_attach_profiled(owner.fd, &alias, blocks);
	if (view.layout != NULL) {
		goto attached;
	}
	alias = profile;
	alias.claim_table = alias.block_table;
	failure = 6;
	view = l3b_instance_attach_profiled(owner.fd, &alias, blocks);
	if (view.layout != NULL || l3b_instance_claim_location(&alias, 0, 0) != 0) {
		goto attached;
	}
	// The backing size alone must not admit a different claim roster.
	struct l3b_instance_capacity wrong_capacity = capacity;
	wrong_capacity.claims_per_participant = 1;
	wrong_capacity.guards += 2 * sizeof(struct l3b_pool_claim) / sizeof(struct l3b_root_guard);
	failure = 7;
	if (!l3b_instance_profile_make(&alias, 7, digest.bytes, wrong_capacity) ||
	    alias.mapping_bytes != profile.mapping_bytes || alias.layout.pools.offset != start) {
		goto done;
	}
	view = l3b_instance_attach_profiled(owner.fd, &alias, blocks);
	if (view.layout != NULL) {
		goto attached;
	}
	failure = 8;
	view = l3b_instance_attach_profiled(owner.fd, &profile, blocks);
	if (view.layout == NULL) {
		goto done;
	}
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view.layout, &profile, blocks);
	failure = 9;
	if (pool.blocks != NULL && pool.blocks[0].claim == 0 && pool.blocks[1].claim == 0 &&
	    view.authority->catalogue.location == 0 && view.authority->identity_high_water == 0 &&
	    l3b_instance_test_claim_cells(&profile, view.layout)) {
		failure = l3b_instance_test_claim_binding(&owner, &view, &profile, pool) ? 0 : 10;
	}
attached:
	if (view.layout != NULL) {
		munmap((void *)view.layout, profile.mapping_bytes);
	}
done:
	munmap((void *)owner.view.layout, profile.mapping_bytes);
	close(owner.fd);
	return failure;
}

enum l3b_catalogue_fixture_cut {
	L3B_CUT_NONE,
	L3B_CUT_BEFORE_CAS,
	L3B_CUT_PREPARING,
	L3B_CUT_SEALING,
};

struct l3b_catalogue_fixture_settlement {
	struct l3b_pool_view pool;
	struct l3b_root_guard *guards[3];
};

static bool l3b_instance_test_settle_catalogue(
	const struct l3b_instance_view *view, uint64_t epoch, void *context
) {
	const struct l3b_catalogue_fixture_settlement *settlement = context;
	return l3b_catalogue_settle_first_pair_closed(view, epoch, settlement->pool, settlement->guards) != L3B_INTENT_UNAVAILABLE;
}

static uint32_t l3b_instance_test_catalogue(struct l3b_fixture_digest digest, enum l3b_catalogue_fixture_cut cut) {
	const size_t bytes = sizeof(struct l3b_catalogue) + 2 * sizeof(struct l3b_catalogue_entry);
	const size_t handle_bytes = sizeof(struct l3b_handle);
	const size_t descriptor_bytes = sizeof(struct l3b_handle_descriptor);
	const struct l3b_instance_capacity capacity = {
		.participants = 1, .guards = 4, .blocks = 7,
		.payload_bytes = bytes + 2 * handle_bytes + 2 * descriptor_bytes + sizeof(struct l3b_catalogue) + sizeof(struct l3b_allocation_header),
		.claims_per_participant = 7,
	};
	struct l3b_instance_profile profile;
	if (!l3b_instance_profile_make(&profile, 7, digest.bytes, capacity)) {
		return 1;
	}
	const uint64_t start = profile.layout.pools.offset;
	const struct l3b_layout_extent blocks[] = {
		{start, bytes}, {start + bytes, handle_bytes}, {start + bytes + handle_bytes, handle_bytes},
		{start + bytes + 2 * handle_bytes, descriptor_bytes},
		{start + bytes + 2 * handle_bytes + descriptor_bytes, sizeof(struct l3b_catalogue)},
		{start + bytes + 2 * handle_bytes + descriptor_bytes + sizeof(struct l3b_catalogue), descriptor_bytes},
		{start + bytes + 2 * handle_bytes + 2 * descriptor_bytes + sizeof(struct l3b_catalogue), sizeof(struct l3b_allocation_header)},
	};
	const struct l3b_layout_extent block = blocks[0];
	struct l3b_instance_owner owner = l3b_instance_create_profiled(&profile, blocks);
	if (owner.fd < 0) {
		return 2;
	}
	uint32_t failure = 3;
	const struct l3b_instance_view *view = &owner.view;
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(view->layout, &profile, blocks);
	struct l3b_root_guard *guard = l3b_layout_resolve(view->layout, L3B_LAYOUT_ROSTER,
		profile.layout.roster.offset, 4 * sizeof(*guard), _Alignof(struct l3b_root_guard));
	const uint64_t participant = l3b_instance_assign_once(&owner, 0);
	const uint64_t identity = l3b_allocation_reserve_ids(&view->authority->identity_high_water, 8);
	const uint64_t cell = l3b_instance_claim_location(&profile, 0, 0);
	struct l3b_pool_claim *claim = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		cell, sizeof(*claim), _Alignof(struct l3b_pool_claim));
	struct l3b_enrollment_slot *held = l3b_instance_enter(view, 0, 1, participant);
	if (guard == NULL || claim == NULL || held == NULL || identity == 0) {
		goto done;
	}
	if (l3b_catalogue_acquire_once(pool, &view->authority->catalogue, guard).result != L3B_ROOT_EMPTY ||
	    guard->location != 0) {
		goto done;
	}
	const struct l3b_instance_claim_attempt empty_attempt = {
		.cell = 4, .block = 4, .epoch = 1, .incarnation = participant,
		.operation = identity + 5, .allocation = {blocks[4].offset, identity + 4},
	};
	const uint64_t empty_cell = l3b_instance_claim_location(&profile, 0, 4);
	struct l3b_pool_claim *empty_claim = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		empty_cell, sizeof(*empty_claim), _Alignof(struct l3b_pool_claim));
	if (empty_claim == NULL) {
		goto done;
	}
	*empty_claim = (struct l3b_pool_claim){empty_attempt.allocation, participant, empty_attempt.operation};
	struct l3b_catalogue *empty = (void *)l3b_instance_claim_block(view, &profile, pool, &empty_attempt);
	if (empty == NULL) {
		goto done;
	}
	empty->descriptor.operation = empty_attempt.operation;
	empty->tag = L3B_CATALOGUE_TAG;
	if (!l3b_root_publish(&view->authority->catalogue, 0, empty_attempt.allocation.location)) {
		goto done;
	}
	const uint64_t operation = l3b_catalogue_mutation_begin(view, 0, 1, participant);
	if (operation == 0) {
		goto done;
	}
	const struct l3b_instance_claim_attempt attempt = {
		.epoch = 1, .incarnation = participant, .operation = operation, .allocation = {block.offset, identity},
	};
	*claim = (struct l3b_pool_claim){attempt.allocation, participant, attempt.operation};
	struct l3b_catalogue *catalogue = (void *)l3b_instance_claim_block(view, &profile, pool, &attempt);
	if (catalogue == NULL) {
		goto done;
	}
	struct l3b_handle *handles[2];
	struct l3b_allocation_ref refs[2];
	struct l3b_allocation_ref parent = {0};
	for (size_t index = 1; index <= 2; ++index) {
		struct l3b_instance_claim_attempt handle_attempt = attempt;
		handle_attempt.cell = index;
		handle_attempt.block = index;
		handle_attempt.allocation = (struct l3b_allocation_ref){blocks[index].offset, identity + index};
		const uint64_t token = l3b_instance_claim_location(&profile, 0, index);
		struct l3b_pool_claim *record = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
			token, sizeof(*record), _Alignof(struct l3b_pool_claim));
		if (record == NULL) {
			goto done;
		}
		*record = (struct l3b_pool_claim){handle_attempt.allocation, participant, attempt.operation};
		struct l3b_handle *handle = (void *)l3b_instance_claim_block(view, &profile, pool, &handle_attempt);
		if (handle == NULL) {
			goto done;
		}
		const bool service = index == 1;
		uint8_t name[L3B_NAME_MAX];
		memset(name, service ? 's' : 'v', sizeof(name));
		if (!l3b_name_set(&handle->name, name, service ? 80 : sizeof(name))) {
			goto done;
		}
		handle->tag = L3B_HANDLE_TAG;
		handle->kind = service ? L3B_CATALOGUE_SERVICE : L3B_CATALOGUE_VIRTUAL_SERVICE;
		handle->parent = parent;
		parent = handle_attempt.allocation;
		handles[index - 1] = handle;
		refs[index - 1] = handle_attempt.allocation;
	}
	struct l3b_instance_claim_attempt descriptor_attempt = attempt;
	descriptor_attempt.cell = 3;
	descriptor_attempt.block = 3;
	descriptor_attempt.allocation = (struct l3b_allocation_ref){blocks[3].offset, identity + 3};
	const uint64_t descriptor_cell = l3b_instance_claim_location(&profile, 0, 3);
	struct l3b_pool_claim *descriptor_claim = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		descriptor_cell, sizeof(*descriptor_claim), _Alignof(struct l3b_pool_claim));
	if (descriptor_claim == NULL) {
		goto done;
	}
	*descriptor_claim = (struct l3b_pool_claim){descriptor_attempt.allocation, participant, attempt.operation};
	if (cut == L3B_CUT_PREPARING || cut == L3B_CUT_SEALING) {
		failure = 15;
		if (cut == L3B_CUT_PREPARING) {
			// Model the cut after installing the token and before the first payload write.
			struct l3b_allocation_header *payload = l3b_pool_claim_payload(pool, &pool.blocks[3],
				descriptor_cell, descriptor_attempt.allocation);
			uint64_t free_token = 0;
			if (payload == NULL || payload->identity != 0 ||
			    !__atomic_compare_exchange_n(&pool.blocks[3].claim, &free_token,
				descriptor_cell, false, __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST)) {
				goto done;
			}
		} else {
			if (l3b_instance_claim_block(view, &profile, pool, &descriptor_attempt) == NULL) {
				goto done;
			}
			// Neither intent reference is authoritative until both have been sealed.
			__atomic_store_n(&view->authority->mutation.phase, L3B_CATALOGUE_SEALING, __ATOMIC_SEQ_CST);
			view->authority->mutation.intent.predecessor = empty_attempt.allocation;
		}
		const uint64_t phase = view->authority->mutation.phase;
		if (l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard)) {
			goto done;
		}
		l3b_enrollment_leave(held);
		held = NULL;
		if (!l3b_instance_finish_close(&owner, 1) ||
		    l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_UNAVAILABLE ||
		    l3b_catalogue_abort_first_pair_closed(view, 2, pool, guard)) {
			goto done;
		}
		__atomic_store_n(&guard[3].location, descriptor_attempt.allocation.location, __ATOMIC_SEQ_CST);
		if (l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
		    view->authority->mutation.phase != phase) {
			goto done;
		}
		for (size_t i = 0; i < 5; ++i) {
			if (pool.blocks[i].claim != l3b_instance_claim_location(&profile, 0, i)) {
				goto done;
			}
		}
		l3b_root_guard_release(guard + 3);
		if (!l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
		    !l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
		    view->authority->mutation.phase != L3B_CATALOGUE_ABORTED_UNSEALED ||
		    pool.blocks[4].claim != empty_cell ||
		    view->authority->catalogue.location != empty_attempt.allocation.location ||
		    l3b_gate_open_epoch(&view->authority->gate) != 0) {
			goto done;
		}
		for (size_t i = 0; i < 4; ++i) {
			if (pool.blocks[i].claim != 0) {
				goto done;
			}
		}
		failure = 0;
		goto done;
	}
	struct l3b_handle_descriptor *descriptor = (void *)l3b_instance_claim_block(view, &profile, pool, &descriptor_attempt);
	if (descriptor == NULL) {
		goto done;
	}
	const struct l3b_allocation_ref service = refs[0];
	descriptor->header.operation = attempt.operation;
	descriptor->kind = L3B_CATALOGUE_SERVICE;
	descriptor->tag = L3B_HANDLE_DESCRIPTOR_TAG;
	descriptor->handle = service;
	if (!l3b_root_publish(&handles[0]->descriptor, 0, blocks[3].offset)) {
		goto done;
	}
	const struct l3b_catalogue_first_pair write = {
		.epoch = 1, .owner = participant, .intent = {empty_attempt.allocation, attempt.allocation, operation},
		.catalogue_token = cell, .service = service, .member_revision = 10, .vs = refs[1],
	};
	struct l3b_root_guard *const write_guards[] = {guard, guard + 1, guard + 2, guard + 3};
	struct l3b_catalogue_first_pair rejected = write;
	rejected.intent.candidate = descriptor_attempt.allocation;
	rejected.catalogue_token = descriptor_cell;
	failure = 10;
	if (l3b_catalogue_publish_first_pair(view, pool, &rejected, write_guards)) {
		goto done;
	}
	rejected = write;
	++rejected.intent.predecessor.identity;
	if (l3b_catalogue_publish_first_pair(view, pool, &rejected, write_guards)) {
		goto done;
	}
	const struct l3b_allocation_ref rejected_parents[] = {
		empty_attempt.allocation, {service.location, service.identity + 1}, refs[1], {0},
	};
	for (size_t idx = 0; idx < sizeof(rejected_parents) / sizeof(rejected_parents[0]); ++idx) {
		handles[1]->parent = rejected_parents[idx];
		if (l3b_catalogue_publish_first_pair(view, pool, &write, write_guards) ||
		    view->authority->catalogue.location != empty_attempt.allocation.location ||
		    view->authority->mutation.phase != L3B_CATALOGUE_PREPARING ||
		    catalogue->tag != 0 || catalogue->count != 0 || guard[0].location != 0 ||
		    guard[1].location != 0 || guard[2].location != 0 || guard[3].location != 0) {
			goto done;
		}
	}
	handles[1]->parent = service;
	failure = 16;
	if (l3b_catalogue_publish_first_pair(view, pool, &write, write_guards) ||
	    view->authority->catalogue.location != empty_attempt.allocation.location ||
	    view->authority->mutation.phase != L3B_CATALOGUE_PREPARING ||
	    catalogue->tag != 0 || catalogue->count != 0) {
		goto done;
	}
	const struct l3b_instance_claim_attempt vs_descriptor_attempt = {
		.cell = 5, .block = 5, .epoch = 1, .incarnation = participant,
		.operation = operation, .allocation = {blocks[5].offset, identity + 6},
	};
	const uint64_t vs_descriptor_cell = l3b_instance_claim_location(&profile, 0, 5);
	struct l3b_pool_claim *vs_descriptor_claim = l3b_layout_resolve(view->layout, L3B_LAYOUT_AUTHORITY,
		vs_descriptor_cell, sizeof(*vs_descriptor_claim), _Alignof(struct l3b_pool_claim));
	if (vs_descriptor_claim == NULL) {
		goto done;
	}
	*vs_descriptor_claim = (struct l3b_pool_claim){vs_descriptor_attempt.allocation, participant, operation};
	struct l3b_handle_descriptor *vs_descriptor = (void *)l3b_instance_claim_block(view, &profile, pool, &vs_descriptor_attempt);
	if (vs_descriptor == NULL) {
		goto done;
	}
	vs_descriptor->header.operation = operation;
	vs_descriptor->kind = L3B_CATALOGUE_VIRTUAL_SERVICE;
	vs_descriptor->tag = L3B_HANDLE_DESCRIPTOR_TAG;
	vs_descriptor->handle = refs[1];
	if (!l3b_root_publish(&handles[1]->descriptor, 0, blocks[5].offset)) {
		goto done;
	}
	// An exact-looking descriptor from another operation cannot establish the dependency.
	vs_descriptor_claim->operation = empty_attempt.operation;
	vs_descriptor->header.operation = empty_attempt.operation;
	if (l3b_catalogue_publish_first_pair(view, pool, &write, write_guards) ||
	    view->authority->catalogue.location != empty_attempt.allocation.location ||
	    view->authority->mutation.phase != L3B_CATALOGUE_PREPARING ||
	    catalogue->tag != 0 || catalogue->count != 0 ||
	    guard[0].location != 0 || guard[1].location != 0 || guard[2].location != 0 || guard[3].location != 0) {
		goto done;
	}
	vs_descriptor_claim->operation = operation;
	vs_descriptor->header.operation = operation;
	if (cut == L3B_CUT_BEFORE_CAS) {
		failure = 13;
		// Keep the last guard busy so the writer seals but cannot enter CAS.
		if (l3b_root_acquire_once(&view->authority->catalogue, guard + 3) != L3B_ROOT_ACQUIRED ||
		    l3b_catalogue_publish_first_pair(view, pool, &write, write_guards) ||
		    view->authority->mutation.phase != L3B_CATALOGUE_READY ||
		    view->authority->catalogue.location != empty_attempt.allocation.location ||
		    guard[3].location != empty_attempt.allocation.location) {
			goto done;
		}
		l3b_root_guard_release(guard + 3);
		l3b_enrollment_leave(held);
		held = NULL;
		if (!l3b_instance_finish_close(&owner, 1)) {
			goto done;
		}
		// A sealed but inconsistent claim must not prove nonacceptance.
		claim->operation = empty_attempt.operation;
		const enum l3b_intent_result mismatch = l3b_catalogue_classify_closed(view, 1, pool, guard);
		const enum l3b_intent_result aborted_mismatch = l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards);
		claim->operation = operation;
		if (mismatch != L3B_INTENT_UNAVAILABLE || aborted_mismatch != L3B_INTENT_UNAVAILABLE || guard->location != 0 ||
		    l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_NOT_ACCEPTED ||
		    l3b_catalogue_retire_empty_closed(view, 1, pool, write_guards) ||
		    l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_NOT_ACCEPTED ||
		    view->authority->catalogue.location != empty_attempt.allocation.location ||
		    view->authority->mutation.phase != L3B_CATALOGUE_READY ||
		    view->authority->mutation.retired_token != 0 ||
		    pool.blocks[0].claim != cell || pool.blocks[4].claim != empty_cell ||
		    guard[0].location != 0 || guard[1].location != 0 ||
		    guard[2].location != 0 || guard[3].location != 0) {
			goto done;
		}
		for (size_t index = 1; index < 4; ++index) {
			if (pool.blocks[index].claim != l3b_instance_claim_location(&profile, 0, index)) {
				goto done;
			}
		}
		failure = 14;
		descriptor_claim->participant = participant + 1;
		const bool aborted_foreign = l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard);
		descriptor_claim->participant = participant;
		if (aborted_foreign || view->authority->mutation.phase != L3B_CATALOGUE_READY ||
		    pool.blocks[4].claim != empty_cell) {
			goto done;
		}
		// A reader on the last reservation must prevent every release.
		__atomic_store_n(&guard[3].location, vs_descriptor_attempt.allocation.location, __ATOMIC_SEQ_CST);
		if (l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
		    view->authority->mutation.phase != L3B_CATALOGUE_READY ||
		    pool.blocks[4].claim != empty_cell || pool.blocks[5].claim != vs_descriptor_cell) {
			goto done;
		}
		for (size_t index = 0; index < 4; ++index) {
			if (pool.blocks[index].claim != l3b_instance_claim_location(&profile, 0, index)) {
				goto done;
			}
		}
		l3b_root_guard_release(guard + 3);
		if (l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_NOT_ACCEPTED ||
		    view->authority->mutation.phase != L3B_CATALOGUE_ABORTED) {
			goto done;
		}
		// Model an interruption before the terminal store, with no reuse.
		__atomic_store_n(&view->authority->mutation.phase, L3B_CATALOGUE_ABORTING, __ATOMIC_SEQ_CST);
		if (l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_NOT_ACCEPTED ||
		    l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_NOT_ACCEPTED ||
		    view->authority->mutation.phase != L3B_CATALOGUE_ABORTED ||
		    pool.blocks[4].claim != empty_cell ||
		    view->authority->catalogue.location != empty_attempt.allocation.location ||
		    pool.blocks[5].claim != 0 || l3b_gate_open_epoch(&view->authority->gate) != 0) {
			goto done;
		}
		for (size_t index = 0; index < 4; ++index) {
			if (pool.blocks[index].claim != 0) {
				goto done;
			}
		}
		failure = 0;
		goto done;
	}
	const struct l3b_instance_claim_attempt extra_attempt = {
		.cell = 6, .block = 6, .epoch = 1, .incarnation = participant,
		.operation = operation, .allocation = {blocks[6].offset, identity + 7},
	};
	const uint64_t extra_cell = l3b_instance_claim_location(&profile, 0, 6);
	struct l3b_pool_claim *extra_claim = (void *)l3b_pool_claim_record(pool, extra_cell);
	if (extra_claim == NULL) {
		goto done;
	}
	*extra_claim = (struct l3b_pool_claim){extra_attempt.allocation, participant, operation};
	if (l3b_instance_claim_block(view, &profile, pool, &extra_attempt) == NULL) {
		goto done;
	}
	failure = 4;
	if (!l3b_catalogue_publish_first_pair(view, pool, &write, write_guards) ||
	    l3b_catalogue_mutation_begin(view, 0, 1, participant) != 0 ||
	    l3b_catalogue_publish_first_pair(view, pool, &write, write_guards) ||
	    l3b_root_intent_classify(pool, &view->authority->catalogue, guard, &view->authority->mutation.intent, 4, 0) != L3B_INTENT_ACCEPTED ||
	    l3b_catalogue_resolve_guarded(view->layout, guard, attempt.allocation, block) != NULL ||
	    l3b_root_acquire_once(&view->authority->catalogue, guard) != L3B_ROOT_ACQUIRED) {
		goto done;
	}
	failure = 5;
	const struct l3b_catalogue *seen = l3b_catalogue_resolve_guarded(view->layout, guard, attempt.allocation, block);
	const struct l3b_allocation_ref wrong = {block.offset, identity + 1};
	const struct l3b_layout_extent short_block = {block.offset, bytes - 1};
	if (seen != catalogue || l3b_catalogue_entry_at(seen, 0) != &catalogue->entries[0] ||
	    l3b_catalogue_entry_at(seen, 1) != &catalogue->entries[1] || l3b_catalogue_entry_at(seen, 2) != NULL ||
	    l3b_catalogue_resolve_guarded(view->layout, guard, wrong, block) != NULL ||
	    l3b_catalogue_resolve_guarded(view->layout, guard, attempt.allocation, short_block) != NULL) {
		goto done;
	}
	failure = 7;
	const struct l3b_allocation_ref child = catalogue->entries[1].handle;
	const struct l3b_allocation_ref stale_child = {child.location, child.identity + 1};
	struct l3b_root_guard foreign_guard = {0};
	if (l3b_catalogue_acquire_handle(pool, guard, attempt.allocation, 0, 1, &foreign_guard, 2) != NULL ||
	    foreign_guard.location != 0 ||
	    l3b_handle_acquire_referenced(pool, guard + 1, 2, stale_child, L3B_CATALOGUE_VIRTUAL_SERVICE) != NULL ||
	    guard[1].location != 0 ||
	    l3b_catalogue_acquire_handle(pool, guard, attempt.allocation, 0, 1, guard, 2) != NULL ||
	    guard[0].location != block.offset ||
	    l3b_catalogue_acquire_handle(pool, guard, attempt.allocation, 0, 1, guard + 1, 1) != NULL ||
	    guard[1].location != 0 ||
	    l3b_handle_acquire_parent(pool, guard + 1, child, 2, guard + 2, 1) != NULL ||
	    guard[2].location != 0 ||
	    l3b_catalogue_acquire_handle(pool, guard, attempt.allocation, 0, 1, guard + 1, 2) != handles[1]) {
		goto done;
	}
	l3b_root_guard_release(guard);
	if (l3b_handle_acquire_parent(pool, guard + 1, stale_child, 2, guard + 2, 1) != NULL ||
	    guard[2].location != 0 ||
	    l3b_handle_acquire_parent(pool, guard + 1, child, 2, guard + 2, 1) != handles[0] ||
	    guard[1].location != child.location || guard[2].location != blocks[1].offset ||
	    strlen(handles[0]->name.bytes) != 80 || strlen(handles[1]->name.bytes) != L3B_NAME_MAX) {
		goto done;
	}
	failure = 9;
	const struct l3b_descriptor_read selected = l3b_handle_acquire_descriptor(pool, guard + 2, service, guard + 3);
	if (selected.result != L3B_ROOT_ACQUIRED || selected.header != &descriptor->header ||
	    guard[3].location != blocks[3].offset || guard[2].location != service.location ||
	    l3b_handle_acquire_descriptor(pool, guard + 2, service, guard + 3).result != L3B_ROOT_GUARD_BUSY ||
	    guard[3].location != blocks[3].offset) {
		goto done;
	}
	const struct l3b_descriptor_read selected_vs = l3b_handle_acquire_descriptor(pool, guard + 1, child, guard);
	if (selected_vs.result != L3B_ROOT_ACQUIRED || selected_vs.header != &vs_descriptor->header) {
		goto done;
	}
	l3b_root_guard_release(guard);
	l3b_root_guard_release(guard + 3);
	// No descriptor reader remains while the fixture injects a stale binding.
	descriptor->handle.identity++;
	if (l3b_handle_acquire_descriptor(pool, guard + 2, service, guard + 3).result != L3B_ROOT_UNAVAILABLE ||
	    guard[3].location != 0 || guard[2].location != service.location) {
		goto done;
	}
	descriptor->handle = service;
	descriptor->kind = L3B_CATALOGUE_VIRTUAL_SERVICE;
	if (l3b_handle_acquire_descriptor(pool, guard + 2, service, guard + 3).result != L3B_ROOT_UNAVAILABLE ||
	    guard[3].location != 0 || guard[2].location != service.location) {
		goto done;
	}
	descriptor->kind = L3B_CATALOGUE_SERVICE;
	l3b_root_guard_release(guard + 2);
	if (l3b_handle_acquire_descriptor(pool, guard + 2, service, guard + 3).result != L3B_ROOT_UNAVAILABLE ||
	    guard[3].location != 0) {
		goto done;
	}
	l3b_root_guard_release(guard + 1);
	failure = 8;
	struct l3b_root *root = &view->authority->catalogue;
	const struct l3b_catalogue_read read = l3b_catalogue_acquire_once(pool, root, guard);
	if (read.result != L3B_ROOT_ACQUIRED || read.catalogue != catalogue ||
	    read.ref.location != block.offset || read.ref.identity != identity ||
	    l3b_catalogue_acquire_once(pool, root, guard).result != L3B_ROOT_GUARD_BUSY ||
	    guard->location != block.offset) {
		goto done;
	}
	l3b_root_guard_release(guard);
	// The isolated fixture injects inconsistent authority with no other reader.
	__atomic_store_n(&root->location, block.offset + sizeof(uint64_t), __ATOMIC_SEQ_CST);
	if (l3b_catalogue_acquire_once(pool, root, guard).result != L3B_ROOT_UNAVAILABLE || guard->location != 0) {
		goto done;
	}
	__atomic_store_n(&root->location, block.offset, __ATOMIC_SEQ_CST);
	__atomic_store_n(&pool.blocks[0].claim, 0, __ATOMIC_SEQ_CST);
	if (l3b_catalogue_acquire_once(pool, root, guard).result != L3B_ROOT_UNAVAILABLE || guard->location != 0) {
		goto done;
	}
	__atomic_store_n(&pool.blocks[0].claim, cell, __ATOMIC_SEQ_CST);
	claim->allocation.identity++;
	if (l3b_catalogue_acquire_once(pool, root, guard).result != L3B_ROOT_UNAVAILABLE || guard->location != 0) {
		goto done;
	}
	claim->allocation.identity = identity;
	claim->operation++;
	if (l3b_catalogue_acquire_once(pool, root, guard).result != L3B_ROOT_UNAVAILABLE || guard->location != 0) {
		goto done;
	}
	claim->operation = attempt.operation;
	if (l3b_catalogue_acquire_once(pool, root, guard).result != L3B_ROOT_ACQUIRED) {
		goto done;
	}
	// No other reader exists; inject malformed records without handing off this mapping.
	failure = 6;
	catalogue->count = UINT32_MAX;
	if (l3b_catalogue_resolve_guarded(view->layout, guard, attempt.allocation, block) != NULL) {
		goto done;
	}
	catalogue->count = 2;
	catalogue->entries[0].member_revision = 0;
	catalogue->entries[1].kind = 99;
	if (l3b_catalogue_entry_at(seen, 0) != NULL || l3b_catalogue_entry_at(seen, 1) != NULL) {
		goto done;
	}
	catalogue->tag = 0;
	if (l3b_catalogue_resolve_guarded(view->layout, guard, attempt.allocation, block) != NULL) {
		goto done;
	}
	catalogue->tag = L3B_CATALOGUE_TAG;
	catalogue->entries[0].member_revision = write.member_revision;
	catalogue->entries[1].kind = L3B_CATALOGUE_VIRTUAL_SERVICE;
	l3b_root_guard_release(guard);
	failure = 11;
	if (l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_UNAVAILABLE ||
	    l3b_instance_finish_close(&owner, 1) ||
	    l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_UNAVAILABLE) {
		goto done;
	}
	l3b_enrollment_leave(held);
	held = NULL;
	if (!l3b_instance_finish_close(&owner, 1) ||
	    l3b_catalogue_classify_closed(view, 2, pool, guard) != L3B_INTENT_UNAVAILABLE ||
	    l3b_catalogue_classify_closed(view, 1, pool, &foreign_guard) != L3B_INTENT_UNAVAILABLE) {
		goto done;
	}
	claim->participant = 0;
	if (l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_UNAVAILABLE ||
	    guard->location != 0) {
		goto done;
	}
	claim->participant = participant;
	catalogue->tag = 0;
	if (l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_UNAVAILABLE ||
	    guard->location != 0) {
		goto done;
	}
	catalogue->tag = L3B_CATALOGUE_TAG;
	if (l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_ACCEPTED ||
	    l3b_catalogue_classify_closed(view, 1, pool, guard) != L3B_INTENT_ACCEPTED ||
	    l3b_catalogue_abort_first_pair_closed(view, 1, pool, guard) ||
	    root->location != attempt.allocation.location || guard->location != 0 ||
	    pool.blocks[0].claim != cell || pool.blocks[4].claim != empty_cell) {
		goto done;
	}
	failure = 12;
	struct l3b_catalogue_mutation *mutation = &view->authority->mutation;
	// No intent branch owns this unrelated locator, even with a sealed claim.
	__atomic_store_n(&root->location, extra_attempt.allocation.location, __ATOMIC_SEQ_CST);
	const enum l3b_intent_result unknown_root = l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards);
	const uint64_t observed_root = __atomic_load_n(&root->location, __ATOMIC_SEQ_CST);
	__atomic_store_n(&root->location, attempt.allocation.location, __ATOMIC_SEQ_CST);
	if (unknown_root != L3B_INTENT_UNAVAILABLE || observed_root != extra_attempt.allocation.location ||
	    l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_UNAVAILABLE ||
	    mutation->phase != L3B_CATALOGUE_READY || mutation->retired_token != 0 ||
	    pool.blocks[4].claim != empty_cell || pool.blocks[6].claim != extra_cell ||
	    root->location != attempt.allocation.location || l3b_gate_open_epoch(&view->authority->gate) != 0 ||
	    guard[0].location != 0 || guard[1].location != 0 || guard[2].location != 0 || guard[3].location != 0) {
		goto done;
	}
	// The isolated fixture knows the extra block was never referenced.
	if (!l3b_pool_release_detached(pool, 6, extra_cell, extra_attempt.allocation, true)) {
		goto done;
	}
	vs_descriptor_claim->participant = participant + 1;
	const bool retired_foreign = l3b_catalogue_retire_empty_closed(view, 1, pool, write_guards);
	vs_descriptor_claim->participant = participant;
	if (retired_foreign || mutation->phase != L3B_CATALOGUE_READY || mutation->retired_token != 0 ||
	    pool.blocks[4].claim != empty_cell || pool.blocks[5].claim != vs_descriptor_cell ||
	    root->location != attempt.allocation.location || l3b_gate_open_epoch(&view->authority->gate) != 0 ||
	    guard[0].location != 0 || guard[1].location != 0 || guard[2].location != 0 || guard[3].location != 0) {
		goto done;
	}
	// An old guard not cleared by drain must prevent a release.
	struct l3b_catalogue_fixture_settlement settlement = {.pool = pool, .guards = {guard, guard + 1, guard + 2}};
	__atomic_store_n(&guard[3].location, empty_attempt.allocation.location, __ATOMIC_SEQ_CST);
	if (l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle_catalogue, &settlement) ||
	    l3b_gate_open_epoch(&view->authority->gate) != 0 || view->layout->phase != L3B_LAYOUT_CLOSED ||
	    mutation->phase != L3B_CATALOGUE_RETIRING || mutation->retired_token != empty_cell ||
	    pool.blocks[4].claim != empty_cell || pool.blocks[0].claim != cell) {
		goto done;
	}
	l3b_root_guard_release(guard + 3);
	if (l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_ACCEPTED ||
	    mutation->phase != L3B_CATALOGUE_RETIRED || pool.blocks[4].claim != 0) {
		goto done;
	}
	// Model an interruption after FREE but before the terminal phase store.
	__atomic_store_n(&mutation->phase, L3B_CATALOGUE_RETIRING, __ATOMIC_SEQ_CST);
	++vs_descriptor->handle.identity;
	const bool retired_stale = l3b_catalogue_retire_empty_closed(view, 1, pool, write_guards);
	vs_descriptor->handle = refs[1];
	if (retired_stale || mutation->phase != L3B_CATALOGUE_RETIRING || pool.blocks[4].claim != 0 ||
	    root->location != attempt.allocation.location || l3b_gate_open_epoch(&view->authority->gate) != 0 ||
	    guard[0].location != 0 || guard[1].location != 0 || guard[2].location != 0 || guard[3].location != 0) {
		goto done;
	}
	if (l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_ACCEPTED ||
	    l3b_catalogue_settle_first_pair_closed(view, 1, pool, write_guards) != L3B_INTENT_ACCEPTED ||
	    mutation->phase != L3B_CATALOGUE_RETIRED || pool.blocks[4].claim != 0 ||
	    pool.blocks[0].claim != cell || root->location != attempt.allocation.location ||
	    l3b_gate_open_epoch(&view->authority->gate) != 0) {
		goto done;
	}
	failure = 15;
	if (!l3b_instance_settle_and_reopen(&owner, 1, l3b_instance_test_settle_catalogue, &settlement) ||
	    l3b_instance_enter(view, 0, 1, participant) != NULL ||
	    l3b_gate_open_epoch(&view->authority->gate) != 2 || view->layout->phase != L3B_LAYOUT_READY) {
		goto done;
	}
	held = l3b_instance_enter(view, 0, 2, participant);
	if (held == NULL) {
		goto done;
	}
	const struct l3b_catalogue_read reopened = l3b_catalogue_acquire_once(pool, root, guard);
	if (reopened.result != L3B_ROOT_ACQUIRED || reopened.ref.location != attempt.allocation.location ||
	    reopened.ref.identity != attempt.allocation.identity || pool.blocks[4].claim != 0) {
		goto done;
	}
	failure = 0;
done:
	if (guard != NULL) {
		for (size_t index = 0; index < 4; ++index) {
			l3b_root_guard_release(guard + index);
		}
	}
	if (held != NULL) {
		l3b_enrollment_leave(held);
	}
	munmap((void *)view->layout, profile.mapping_bytes);
	close(owner.fd);
	return failure;
}
*/
import "C"

import (
	"errors"
	"io"
	"os"
	"unsafe"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

func fixtureBootstrapDigest() C.struct_l3b_fixture_digest {
	var digest C.struct_l3b_fixture_digest
	for idx, value := range authority.BootstrapLayoutDigest() {
		digest.bytes[idx] = C.uint8_t(value)
	}
	return digest
}

// UnsealedCatalogue keeps the owner mapping across an interrupted preparation.
type UnsealedCatalogue struct {
	owner       C.struct_l3b_instance_owner
	bytes       C.size_t
	File        *os.File
	Incarnation uint64
}

// NewUnsealedCatalogue creates a fixture with one assigned writer.
func NewUnsealedCatalogue() *UnsealedCatalogue {
	var bytes C.size_t
	owner := C.l3b_unsealed_fixture_create(fixtureBootstrapDigest(), &bytes)
	if owner.fd < 0 {
		return nil
	}
	fixture := &UnsealedCatalogue{owner: owner, bytes: bytes, File: os.NewFile(uintptr(owner.fd), "l3b-unsealed-catalogue")}
	fixture.Incarnation = uint64(C.l3b_instance_assign_once(&fixture.owner, 0))
	return fixture
}

// PrepareUnsealedCatalogue leaves the writer enrolled at the reservation cut.
func PrepareUnsealedCatalogue(fd uintptr, incarnation uint64) bool {
	view := C.l3b_unsealed_fixture_prepare(C.int(fd), fixtureBootstrapDigest(), C.uint64_t(incarnation), false)
	return view.layout != nil
}

// PreparePartialRelease stages two reservations and hands off enrollment.
// The returned function releases one reservation after the owner closes.
func PreparePartialRelease(fd uintptr, incarnation uint64) func() bool {
	view := C.l3b_unsealed_fixture_prepare(C.int(fd), fixtureBootstrapDigest(), C.uint64_t(incarnation), true)
	if view.layout == nil {
		return nil
	}
	return func() bool { return bool(C.l3b_unsealed_fixture_release_one(&view, fixtureBootstrapDigest())) }
}

// FinishClose checks whether normal closure can drain the writer.
func (m *UnsealedCatalogue) FinishClose() bool {
	return bool(C.l3b_instance_finish_close(&m.owner, 1))
}

// Recover verifies release after the test has proved the exact child exited.
func (m *UnsealedCatalogue) Recover(partialRelease bool) uint32 {
	return uint32(C.l3b_unsealed_fixture_recover(&m.owner, fixtureBootstrapDigest(), C.uint64_t(m.Incarnation), C.bool(partialRelease)))
}

// Close discards the fixture after its only child exits.
func (m *UnsealedCatalogue) Close() error {
	result, err := C.munmap(unsafe.Pointer(m.owner.view.layout), m.bytes)
	closeErr := m.File.Close()
	if result != 0 {
		return errors.Join(err, closeErr)
	}
	return closeErr
}

// RetainedInstance keeps the test owner's live mapping and sealed descriptor.
type RetainedInstance struct {
	owner C.struct_l3b_instance_owner
	File  *os.File
}

// ReopenFixtureValues exposes exact claim and participant state from the fixture.
type ReopenFixtureValues struct {
	ControlParticipant uint64
	DataParticipant    uint64
	RetainedLocation   uint64
	RetainedIdentity   uint64
	RetainedOperation  uint64
	SecondLocation     uint64
	SecondIdentity     uint64
	SecondOperation    uint64
	RosterLocation     uint64
	RosterIdentity     uint64
	RosterOperation    uint64
	RetainedOwner      uint64
	SecondOwner        uint64
	RosterOwner        uint64
	RetainedBlockClaim uint64
	SecondBlockClaim   uint64
	RosterBlockClaim   uint64
}

func reopenFixtureValues(values C.struct_l3b_reopen_fixture_values) ReopenFixtureValues {
	return ReopenFixtureValues{
		ControlParticipant: uint64(values.control_participant),
		DataParticipant:    uint64(values.dataplane_participant),
		RetainedLocation:   uint64(values.retained_location),
		RetainedIdentity:   uint64(values.retained_identity),
		RetainedOperation:  uint64(values.retained_operation),
		SecondLocation:     uint64(values.second_retained_location),
		SecondIdentity:     uint64(values.second_retained_identity),
		SecondOperation:    uint64(values.second_retained_operation),
		RosterLocation:     uint64(values.roster_location),
		RosterIdentity:     uint64(values.roster_identity),
		RosterOperation:    uint64(values.roster_operation),
		RetainedOwner:      uint64(values.retained_owner),
		SecondOwner:        uint64(values.second_retained_owner),
		RosterOwner:        uint64(values.roster_owner),
		RetainedBlockClaim: uint64(values.retained_block_claim),
		SecondBlockClaim:   uint64(values.second_retained_block_claim),
		RosterBlockClaim:   uint64(values.roster_block_claim),
	}
}

// SeedReopenClaims installs exact retained and roster claims in an owner fixture.
func SeedReopenClaims(file *os.File) (ReopenFixtureValues, bool) {
	var values C.struct_l3b_reopen_fixture_values
	if file == nil || !C.l3b_reopen_fixture_seed(C.int(file.Fd()), fixtureBootstrapDigest(), &values) {
		return ReopenFixtureValues{}, false
	}
	return reopenFixtureValues(values), true
}

// SnapshotReopenClaims returns every seeded claim field without changing it.
func SnapshotReopenClaims(file *os.File) (ReopenFixtureValues, bool) {
	var values C.struct_l3b_reopen_fixture_values
	if file == nil || !C.l3b_reopen_fixture_snapshot(C.int(file.Fd()), fixtureBootstrapDigest(), &values) {
		return ReopenFixtureValues{}, false
	}
	return reopenFixtureValues(values), true
}

// ForcePartialRosterCleanup leaves only the operation commit marker installed.
func ForcePartialRosterCleanup(file *os.File) bool {
	return file != nil && bool(C.l3b_reopen_fixture_force_partial_roster_cleanup(
		C.int(file.Fd()), fixtureBootstrapDigest(),
	))
}

// NewRetainedInstance creates a fixture instance with two assigned slots.
func NewRetainedInstance() *RetainedInstance {
	owner := C.l3b_instance_test_create(fixtureBootstrapDigest())
	if owner.fd < 0 {
		return nil
	}
	return &RetainedInstance{owner: owner, File: os.NewFile(uintptr(owner.fd), "l3b-retained-instance")}
}

// FinishClose drains and closes epoch 1 without replacing the backing.
func (m *RetainedInstance) FinishClose() bool {
	return bool(C.l3b_instance_finish_close(&m.owner, 1))
}

// SettleAndReopen records the fixture settlement and opens epoch 2.
func (m *RetainedInstance) SettleAndReopen() bool {
	return bool(C.l3b_instance_test_reopen(&m.owner))
}

// Close releases the owner's mapping and descriptor after children exit.
func (m *RetainedInstance) Close() error {
	result, err := C.munmap(unsafe.Pointer(m.owner.view.layout), C.sizeof_struct_l3b_instance_fixture)
	closeErr := m.File.Close()
	if result != 0 {
		return errors.Join(err, closeErr)
	}
	return closeErr
}

// CheckRetainedInstance reports the point where a child failed to attach,
// enroll, or read the expected value from the inherited descriptor.
func CheckRetainedInstance(fd uintptr, wrongProfile bool, epoch uint64, slot uint, value uint64) uint32 {
	digest := fixtureBootstrapDigest()
	if wrongProfile {
		digest.bytes[0] ^= 1
	}
	return uint32(C.l3b_instance_test_child(C.int(fd), digest, C.uint64_t(epoch), C.size_t(slot), C.uint64_t(value)))
}

// InstanceAdmissionFailure returns the failed admission checkpoint, or zero.
func InstanceAdmissionFailure() uint32 {
	return uint32(C.l3b_test_instance_admission(fixtureBootstrapDigest()))
}

// CheckNativeName proves exact byte storage at a supplied length boundary.
func CheckNativeName(length uint) bool {
	return bool(C.l3b_name_test_roundtrip(C.size_t(length)))
}

// CheckInvalidInstanceCapacity exercises the checked profile arithmetic.
func CheckInvalidInstanceCapacity() bool {
	return bool(C.l3b_profile_test_invalid_capacity())
}

// ProfiledPoolFailure returns the failed pool-bootstrap checkpoint, or zero.
func ProfiledPoolFailure() uint32 {
	return uint32(C.l3b_instance_test_profiled_pool(fixtureBootstrapDigest()))
}

// CatalogueFailure returns the failed guarded catalogue checkpoint, or zero.
func CatalogueFailure() uint32 {
	return uint32(C.l3b_instance_test_catalogue(fixtureBootstrapDigest(), C.L3B_CUT_NONE))
}

// UnacceptedCatalogueFailure reports the first failed pre-CAS catalogue check.
func UnacceptedCatalogueFailure() uint32 {
	return uint32(C.l3b_instance_test_catalogue(fixtureBootstrapDigest(), C.L3B_CUT_BEFORE_CAS))
}

// UnsealedCatalogueFailure reports the first failed interrupted preparation check.
func UnsealedCatalogueFailure(sealing bool) uint32 {
	cut := C.enum_l3b_catalogue_fixture_cut(C.L3B_CUT_PREPARING)
	if sealing {
		cut = C.L3B_CUT_SEALING
	}
	return uint32(C.l3b_instance_test_catalogue(fixtureBootstrapDigest(), cut))
}

// CatalogueSnapshot reads the catalogue location and mutation phase from a quiescent fixture.
func CatalogueSnapshot(file *os.File) (uint64, uint64, error) {
	var location, phase C.uint64_t
	if C.l3b_snapshot_catalogue(C.int(file.Fd()), &location, &phase) != 0 {
		return 0, 0, io.ErrUnexpectedEOF
	}
	return uint64(location), uint64(phase), nil
}

// PrepareCounterRoster installs two worker rows without marking the roster ready.
func PrepareCounterRoster(file *os.File, policyBytes, counterBytes uint64) (readyOffset, descriptorOffset int64, ok bool) {
	var ready, descriptor C.uint64_t
	ok = bool(C.fixture_counter_roster(C.int(file.Fd()), fixtureBootstrapDigest(), C.uint64_t(policyBytes), C.uint64_t(counterBytes), &ready, &descriptor))
	return int64(ready), int64(descriptor), ok
}
