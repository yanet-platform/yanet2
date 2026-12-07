package testutils

/*
#cgo CFLAGS: -I../../../../
#include <stdlib.h>

#include "modules/l3b/dataplane/l3b_launch_roster.h"

enum l3b_roster_v3_test_mutation {
	L3B_ROSTER_V3_VALID,
	L3B_ROSTER_V3_TRUNCATED_TOTAL,
	L3B_ROSTER_V3_TRUNCATED_BLOCK,
	L3B_ROSTER_V3_WRONG_VECTOR_OFFSET,
	L3B_ROSTER_V3_WRONG_VECTOR_COUNT,
	L3B_ROSTER_V3_MISALIGNED_VECTOR,
	L3B_ROSTER_V3_UNKNOWN_STATE,
	L3B_ROSTER_V3_MALFORMED_CLOSED,
	L3B_ROSTER_V3_MALFORMED_CLOSED_AFTER_ACCEPT,
	L3B_ROSTER_V3_WRONG_CLAIM,
	L3B_ROSTER_V3_WRONG_INCARNATION,
	L3B_ROSTER_V3_WRONG_IDENTITY,
	L3B_ROSTER_V3_WRONG_OPERATION,
	L3B_ROSTER_V3_BAD_WORKER,
	L3B_ROSTER_V3_BAD_JOURNAL,
};

struct l3b_roster_v3_test_result {
	uint64_t identity;
	uint64_t incarnation;
	uint64_t count;
	struct l3b_roster_ref generic_ref;
	uint64_t receipts[2];
	uint64_t states[2];
	bool closed;
	bool generic_accepted;
	bool drained;
	bool drained_after_mismatch;
};

struct l3b_roster_v2_test_result {
	bool direct_accepted;
	bool generic_accepted;
	bool drained;
};

static bool l3b_roster_test_fixture(
	struct l3b_instance_profile *profile,
	struct l3b_layout_extent blocks[8],
	void **mapping,
	struct l3b_instance_view *view,
	struct l3b_pool_view *pool,
	struct l3b_pool_claim **claim,
	uint64_t *token
) {
	const uint64_t block_bytes = 256;
	const uint8_t digest[L3B_LAYOUT_DIGEST_BYTES] = {1};
	const struct l3b_instance_capacity capacity = {
		.participants = 2,
		.guards = 1,
		.blocks = 8,
		.payload_bytes = 8 * block_bytes,
		.claims_per_participant = 8,
	};
	if (!l3b_instance_profile_make(profile, 7, digest, capacity)) {
		return false;
	}
	for (size_t idx = 0; idx < 8; ++idx) {
		blocks[idx] = (struct l3b_layout_extent){
			profile->layout.pools.offset + idx * block_bytes,
			block_bytes,
		};
	}
	*mapping = calloc(1, profile->mapping_bytes);
	if (*mapping == NULL) {
		return false;
	}
	struct l3b_layout_header *layout =
		l3b_layout_begin(*mapping, profile->mapping_bytes, &profile->layout);
	if (layout == NULL) {
		free(*mapping);
		*mapping = NULL;
		return false;
	}
	*view = l3b_instance_view(layout, profile->participants);
	const struct l3b_instance_pool_spec pool_spec = {profile, blocks};
	if (view->layout == NULL ||
	    !l3b_instance_initialize_pool(view, (void *)&pool_spec)) {
		free(*mapping);
		*mapping = NULL;
		return false;
	}
	*pool = l3b_instance_profile_attach_pool(layout, profile, blocks);
	*token = l3b_instance_claim_location(profile, 1, 0);
	*claim = (void *)l3b_pool_claim_record(*pool, *token);
	if (pool->blocks == NULL || *token == 0 || *claim == NULL) {
		free(*mapping);
		*mapping = NULL;
		return false;
	}
	return true;
}

static bool l3b_test_roster_v3(
	enum l3b_roster_v3_test_mutation mutation,
	bool closed,
	struct l3b_roster_v3_test_result *result
) {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[8];
	void *mapping = NULL;
	struct l3b_instance_view view;
	struct l3b_pool_view pool;
	struct l3b_pool_claim *claim;
	uint64_t token;
	if (!l3b_roster_test_fixture(
		    &profile, blocks, &mapping, &view, &pool, &claim, &token
	    )) {
		return false;
	}

	const uint64_t identity = 100;
	const uint64_t incarnation = 41;
	const uint64_t count = 2;
	const uint64_t vector_offset =
		sizeof(struct l3b_launch_roster_v3) +
		count * L3B_ROSTER_ROW_BYTES;
	const uint64_t total_bytes = vector_offset + count * sizeof(uint64_t);
	struct l3b_launch_roster_v3 *roster =
		(void *)((uint8_t *)mapping + blocks[7].offset);
	struct l3b_worker_receipts *receipts =
		(void *)(roster->entries + count);
	uint64_t *states = (void *)((uint8_t *)roster + vector_offset);

	view.slots[1].incarnation = incarnation;
	*claim = (struct l3b_pool_claim){
		.allocation = {blocks[7].offset, identity},
		.participant = incarnation,
		.operation = identity + 1,
	};
	pool.blocks[7].claim = token;
	*roster = (struct l3b_launch_roster_v3){
		.allocation.identity = identity,
		.dp_incarnation = incarnation,
		.ready_count = count,
		.expected_count = count,
		.format = L3B_ROSTER_FORMAT_V3,
		.total_bytes = total_bytes,
		.launch_states_offset = vector_offset,
		.launch_states_count = count,
		.launch_closed = closed ? 1 : 0,
	};
	roster->entries[0] = (struct l3b_worker_launch){identity + 2, identity + 3};
	roster->entries[1] = (struct l3b_worker_launch){identity + 4, identity + 5};
	receipts[0].drained = identity + 2;
	receipts[1].drained = identity + 4;
	states[0] = L3B_LAUNCH_STARTING;
	states[1] = L3B_LAUNCH_STARTED;

	switch (mutation) {
	case L3B_ROSTER_V3_VALID:
		break;
	case L3B_ROSTER_V3_TRUNCATED_TOTAL:
		roster->total_bytes--;
		break;
	case L3B_ROSTER_V3_TRUNCATED_BLOCK:
		blocks[7].bytes = sizeof(*roster) - 1;
		break;
	case L3B_ROSTER_V3_WRONG_VECTOR_OFFSET:
		roster->launch_states_offset += sizeof(uint64_t);
		break;
	case L3B_ROSTER_V3_WRONG_VECTOR_COUNT:
		roster->launch_states_count--;
		break;
	case L3B_ROSTER_V3_MISALIGNED_VECTOR:
		roster->launch_states_offset++;
		break;
	case L3B_ROSTER_V3_UNKNOWN_STATE:
		states[1] = L3B_LAUNCH_STARTED + 1;
		break;
	case L3B_ROSTER_V3_MALFORMED_CLOSED:
		roster->launch_closed = 2;
		break;
	case L3B_ROSTER_V3_MALFORMED_CLOSED_AFTER_ACCEPT:
		break;
	case L3B_ROSTER_V3_WRONG_CLAIM:
		pool.blocks[7].claim++;
		break;
	case L3B_ROSTER_V3_WRONG_INCARNATION:
		roster->dp_incarnation++;
		break;
	case L3B_ROSTER_V3_WRONG_IDENTITY:
		claim->allocation.identity++;
		break;
	case L3B_ROSTER_V3_WRONG_OPERATION:
		claim->operation++;
		break;
	case L3B_ROSTER_V3_BAD_WORKER:
		roster->entries[1].worker++;
		break;
	case L3B_ROSTER_V3_BAD_JOURNAL:
		roster->entries[1].journal++;
		break;
	}

	struct l3b_launch_roster_v3_view roster_view;
	const bool accepted = l3b_read_launch_roster_v3(
		&view, &profile, blocks, &roster_view
	);
	struct l3b_roster_ref generic_ref = {0};
	const bool generic_accepted = l3b_read_launch_roster(
		&view, &profile, blocks, &generic_ref
	);
	const bool drained = l3b_launch_roster_drained(&view, &profile, blocks);
	receipts[1].drained++;
	const bool drained_after_mismatch =
		l3b_launch_roster_drained(&view, &profile, blocks);
	receipts[1].drained--;
	if (accepted && mutation == L3B_ROSTER_V3_MALFORMED_CLOSED_AFTER_ACCEPT) {
		__atomic_store_n(&roster->launch_closed, 2, __ATOMIC_RELEASE);
	}
	if (result != NULL) {
		*result = (struct l3b_roster_v3_test_result){
			.identity = accepted ? roster_view.ref.identity : 0,
			.incarnation = accepted ? roster_view.ref.incarnation : 0,
			.count = accepted ? roster_view.ref.count : 0,
			.generic_ref = generic_ref,
			.receipts = {
				accepted ? roster_view.receipts[0].drained : 0,
				accepted ? roster_view.receipts[1].drained : 0,
			},
			.states = {
				accepted ? l3b_launch_roster_v3_state(&roster_view, 0) : 0,
				accepted ? l3b_launch_roster_v3_state(&roster_view, 1) : 0,
			},
			.closed = accepted && l3b_launch_roster_v3_closed(&roster_view),
			.generic_accepted = generic_accepted,
			.drained = drained,
			.drained_after_mismatch = drained_after_mismatch,
		};
	}
	free(mapping);
	return accepted;
}

static void l3b_test_roster_v2(struct l3b_roster_v2_test_result *result) {
	*result = (struct l3b_roster_v2_test_result){0};
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[8];
	void *mapping = NULL;
	struct l3b_instance_view view;
	struct l3b_pool_view pool;
	struct l3b_pool_claim *claim;
	uint64_t token;
	if (!l3b_roster_test_fixture(
		    &profile, blocks, &mapping, &view, &pool, &claim, &token
	    )) {
		return;
	}

	const uint64_t identity = 100;
	const uint64_t incarnation = 41;
	struct l3b_launch_roster *roster =
		(void *)((uint8_t *)mapping + blocks[7].offset);
	view.slots[1].incarnation = incarnation;
	*claim = (struct l3b_pool_claim){
		.allocation = {blocks[7].offset, identity},
		.participant = incarnation,
		.operation = identity + 1,
	};
	pool.blocks[7].claim = token;
	*roster = (struct l3b_launch_roster){
		.allocation.identity = identity,
		.dp_incarnation = incarnation,
		.ready_count = 2,
		.expected_count = 2,
		.format = L3B_ROSTER_FORMAT,
	};
	roster->entries[0] = (struct l3b_worker_launch){identity + 2, identity + 3};
	roster->entries[1] = (struct l3b_worker_launch){identity + 4, identity + 5};
	struct l3b_worker_receipts *receipts =
		l3b_launch_roster_receipts(roster, 2);
	receipts[0].drained = identity + 2;
	receipts[1].drained = identity + 4;

	struct l3b_roster_ref direct_ref;
	result->direct_accepted = l3b_read_launch_roster_v2(
		&view, &profile, blocks, &direct_ref
	);
	struct l3b_roster_ref generic_ref;
	result->generic_accepted = l3b_read_launch_roster(
		&view, &profile, blocks, &generic_ref
	);
	result->drained = l3b_launch_roster_drained(&view, &profile, blocks);
	free(mapping);
	result->direct_accepted = result->direct_accepted &&
		direct_ref.identity == identity && direct_ref.incarnation == incarnation &&
		direct_ref.count == 2;
	result->generic_accepted = result->generic_accepted &&
		generic_ref.identity == identity &&
		generic_ref.incarnation == incarnation && generic_ref.count == 2;
}
*/
import "C"

// RosterV3Mutation identifies one isolated corruption of a canonical roster.
type RosterV3Mutation uint32

const (
	RosterV3Valid RosterV3Mutation = iota
	RosterV3TruncatedTotal
	RosterV3TruncatedBlock
	RosterV3WrongVectorOffset
	RosterV3WrongVectorCount
	RosterV3MisalignedVector
	RosterV3UnknownState
	RosterV3MalformedClosed
	RosterV3MalformedClosedAfterAccept
	RosterV3WrongClaim
	RosterV3WrongIncarnation
	RosterV3WrongIdentity
	RosterV3WrongOperation
	RosterV3BadWorker
	RosterV3BadJournal
)

// RosterV3View is the observable portion of an accepted roster.
type RosterV3View struct {
	Identity             uint64
	Incarnation          uint64
	Count                uint64
	GenericIdentity      uint64
	GenericIncarnation   uint64
	GenericCount         uint64
	Receipts             [2]uint64
	States               [2]uint64
	Closed               bool
	GenericAccepted      bool
	Drained              bool
	DrainedAfterMismatch bool
}

// ReadRosterV3Fixture returns the view produced from one test-owned image.
func ReadRosterV3Fixture(mutation RosterV3Mutation, closed bool) (RosterV3View, bool) {
	var result C.struct_l3b_roster_v3_test_result
	accepted := C.l3b_test_roster_v3(
		C.enum_l3b_roster_v3_test_mutation(mutation),
		C.bool(closed),
		&result,
	)
	return RosterV3View{
		Identity:             uint64(result.identity),
		Incarnation:          uint64(result.incarnation),
		Count:                uint64(result.count),
		GenericIdentity:      uint64(result.generic_ref.identity),
		GenericIncarnation:   uint64(result.generic_ref.incarnation),
		GenericCount:         uint64(result.generic_ref.count),
		Receipts:             [2]uint64{uint64(result.receipts[0]), uint64(result.receipts[1])},
		States:               [2]uint64{uint64(result.states[0]), uint64(result.states[1])},
		Closed:               bool(result.closed),
		GenericAccepted:      bool(result.generic_accepted),
		Drained:              bool(result.drained),
		DrainedAfterMismatch: bool(result.drained_after_mismatch),
	}, bool(accepted)
}

// RosterV2Acceptance reports the readers' results for a canonical v2 image.
type RosterV2Acceptance struct {
	Direct  bool
	Generic bool
	Drained bool
}

// ReadRosterV2Fixture returns the observations made while its image is live.
func ReadRosterV2Fixture() RosterV2Acceptance {
	var result C.struct_l3b_roster_v2_test_result
	C.l3b_test_roster_v2(&result)
	return RosterV2Acceptance{
		Direct:  bool(result.direct_accepted),
		Generic: bool(result.generic_accepted),
		Drained: bool(result.drained),
	}
}
