package testutils

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include <stdlib.h>

#include "modules/l3b/dataplane/l3b_accepted_snapshot.h"
#include "modules/l3b/dataplane/l3b_catalogue.h"

enum l3b_accepted_fixture_mutation {
	L3B_ACCEPTED_FIXTURE_VALID_BOOTSTRAP,
	L3B_ACCEPTED_FIXTURE_VALID_SUCCESSOR,
	L3B_ACCEPTED_FIXTURE_EMPTY,
	L3B_ACCEPTED_FIXTURE_WRONG_PREDECESSOR_LOCATION,
	L3B_ACCEPTED_FIXTURE_WRONG_PREDECESSOR_IDENTITY,
	L3B_ACCEPTED_FIXTURE_PARTIAL_PREDECESSOR,
	L3B_ACCEPTED_FIXTURE_SAME_LOCATION_RECYCLE,
	L3B_ACCEPTED_FIXTURE_WRONG_BLOCK,
	L3B_ACCEPTED_FIXTURE_WRONG_ROLE,
	L3B_ACCEPTED_FIXTURE_WRONG_CLAIM,
	L3B_ACCEPTED_FIXTURE_WRONG_ARENA_IDENTITY,
	L3B_ACCEPTED_FIXTURE_WRONG_ARENA_FORMAT,
	L3B_ACCEPTED_FIXTURE_WRONG_ARENA_BYTES,
	L3B_ACCEPTED_FIXTURE_WRONG_RECORD_IDENTITY,
	L3B_ACCEPTED_FIXTURE_WRONG_RECORD_FORMAT,
	L3B_ACCEPTED_FIXTURE_WRONG_RECORD_BYTES,
	L3B_ACCEPTED_FIXTURE_WRONG_RECORD_STATE,
	L3B_ACCEPTED_FIXTURE_WRONG_CHECKSUM,
	L3B_ACCEPTED_FIXTURE_UNSORTED_NAMES,
	L3B_ACCEPTED_FIXTURE_DUPLICATE_NAMES,
	L3B_ACCEPTED_FIXTURE_INVALID_NAME,
	L3B_ACCEPTED_FIXTURE_ZERO_REVISION,
	L3B_ACCEPTED_FIXTURE_WRONG_MEMBER_REVISION,
	L3B_ACCEPTED_FIXTURE_OVERFLOWED_COUNTS,
	L3B_ACCEPTED_FIXTURE_LEGACY_ROOT,
	L3B_ACCEPTED_FIXTURE_V2_ROOT_MISMATCH,
};

struct l3b_accepted_fixture_result {
	int fd;
	uint64_t incarnation;
	struct l3b_allocation_ref bootstrap;
	struct l3b_allocation_ref successor;
	bool bootstrap_published;
	bool successor_published;
};

static bool l3b_accepted_fixture_profile(
	struct l3b_instance_profile *profile,
	struct l3b_layout_extent blocks[14],
	const uint8_t *digest
) {
	const uint64_t block_bytes = 1024;
	if (!l3b_instance_profile_make(profile, 19, digest,
		(struct l3b_instance_capacity){
			.participants = 1, .guards = 1, .blocks = 14,
			.payload_bytes = 14 * block_bytes,
			.claims_per_participant = 14,
		})) {
		return false;
	}
	uint64_t offset = profile->layout.pools.offset;
	for (size_t index = 0; index < 14; ++index) {
		blocks[index] = (struct l3b_layout_extent){offset, block_bytes};
		offset += block_bytes;
	}
	return true;
}

static void l3b_accepted_fixture_name(
	struct l3b_accepted_name *name, const char *value
) {
	const size_t length = strlen(value);
	memset(name, 0, sizeof(*name));
	name->length = length;
	memcpy(name->bytes, value, length);
}

static struct l3b_accepted_snapshot_v1 *l3b_accepted_fixture_write(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent blocks[14],
	size_t block,
	uint64_t participant,
	uint64_t arena_identity,
	uint64_t record_identity,
	uint64_t operation,
	struct l3b_allocation_ref predecessor
) {
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	const uint64_t token = l3b_instance_claim_location(profile, 0, block);
	struct l3b_pool_claim *claim = (void *)l3b_pool_claim_record(pool, token);
	struct l3b_role_arena *arena = l3b_layout_resolve(
		view->layout, L3B_LAYOUT_POOLS, blocks[block].offset,
		blocks[block].bytes, _Alignof(struct l3b_role_arena)
	);
	const uint64_t location = blocks[block].offset + sizeof(*arena);
	const size_t row_count = operation == 0 ? 0 : 3;
	const size_t bytes = sizeof(struct l3b_accepted_snapshot_v1) +
		row_count * sizeof(struct l3b_accepted_snapshot_row);
	struct l3b_accepted_snapshot_v1 *snapshot = l3b_layout_resolve(
		view->layout, L3B_LAYOUT_POOLS, location, bytes,
		_Alignof(struct l3b_accepted_snapshot_v1)
	);
	if (pool.blocks == NULL || claim == NULL || arena == NULL || snapshot == NULL) {
		return NULL;
	}
	*claim = (struct l3b_pool_claim){
		{blocks[block].offset, arena_identity}, participant, operation + 1
	};
	pool.blocks[block].claim = token;
	*arena = (struct l3b_role_arena){
		.allocation.identity = arena_identity,
		.format = L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT,
		.role = L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE,
		.bytes = blocks[block].bytes,
		.append_offset = sizeof(*arena) + bytes,
		.retirement_offset = sizeof(*arena),
	};
	memset(snapshot, 0, bytes);
	snapshot->record = (struct l3b_arena_record){
		.allocation.identity = record_identity,
		.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V1,
		.bytes = bytes,
		.operation = operation,
		.state = L3B_ACCEPTED_SNAPSHOT_SEALED,
	};
	snapshot->predecessor = predecessor;
	snapshot->service_revision = operation + 11;
	snapshot->virtual_service_revision = operation + 12;
	snapshot->module_config_revision = operation + 13;
	if (operation != 0) {
		snapshot->service_count = 1;
		snapshot->virtual_service_count = 1;
		snapshot->module_config_count = 1;
		l3b_accepted_fixture_name(&snapshot->rows[0].name, "service-a");
		snapshot->rows[0].record = (struct l3b_allocation_ref){701, 801};
		snapshot->rows[0].member_revision = operation + 21;
		l3b_accepted_fixture_name(&snapshot->rows[1].name, "vs-a");
		snapshot->rows[1].record = (struct l3b_allocation_ref){702, 802};
		l3b_accepted_fixture_name(&snapshot->rows[2].name, "module-a");
		snapshot->rows[2].record = (struct l3b_allocation_ref){703, 803};
	}
	snapshot->checksum = l3b_accepted_snapshot_checksum(snapshot);
	return snapshot;
}

static struct l3b_accepted_fixture_result l3b_accepted_fixture_create(
	enum l3b_accepted_fixture_mutation mutation, const uint8_t *digest
) {
	struct l3b_accepted_fixture_result result = {.fd = -1};
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[14];
	if (!l3b_accepted_fixture_profile(&profile, blocks, digest)) {
		return result;
	}
	struct l3b_instance_owner owner = l3b_instance_create_profiled(&profile, blocks);
	if (owner.fd < 0) {
		return result;
	}
	const struct l3b_instance_view *view = &owner.view;
	result.fd = owner.fd;
	result.incarnation = l3b_instance_assign_once(&owner, 0);
	const uint64_t identities = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 4
	);
	struct l3b_accepted_snapshot_v1 *bootstrap = l3b_accepted_fixture_write(
		view, &profile, blocks, L3B_ACCEPTED_SNAPSHOT_BLOCK_A,
		result.incarnation, identities, identities + 1, 0,
		(struct l3b_allocation_ref){0}
	);
	result.bootstrap = (struct l3b_allocation_ref){
		blocks[L3B_ACCEPTED_SNAPSHOT_BLOCK_A].offset + sizeof(struct l3b_role_arena),
		identities + 1,
	};
	result.successor = (struct l3b_allocation_ref){
		blocks[L3B_ACCEPTED_SNAPSHOT_BLOCK_B].offset + sizeof(struct l3b_role_arena),
		identities + 3,
	};
	if (bootstrap == NULL) {
		goto failed;
	}
	result.bootstrap_published = l3b_arena_root_publish(
		view, &profile, blocks, NULL,
		(struct l3b_allocation_ref){0}, result.bootstrap
	);
	struct l3b_accepted_snapshot_v1 *successor = NULL;
	if (mutation != L3B_ACCEPTED_FIXTURE_VALID_BOOTSTRAP &&
	    mutation != L3B_ACCEPTED_FIXTURE_EMPTY && result.bootstrap_published) {
		successor = l3b_accepted_fixture_write(
			view, &profile, blocks, L3B_ACCEPTED_SNAPSHOT_BLOCK_B,
			result.incarnation, identities + 2, identities + 3, 41,
			result.bootstrap
		);
		struct l3b_root_guard *guard = l3b_layout_resolve(
			view->layout, L3B_LAYOUT_ROSTER, profile.layout.roster.offset,
			sizeof(*guard), _Alignof(struct l3b_root_guard)
		);
		struct l3b_allocation_ref predecessor_arg = result.bootstrap;
		struct l3b_allocation_ref candidate_arg = result.successor;
		switch (mutation) {
		case L3B_ACCEPTED_FIXTURE_WRONG_PREDECESSOR_LOCATION:
			predecessor_arg.location++;
			break;
		case L3B_ACCEPTED_FIXTURE_WRONG_PREDECESSOR_IDENTITY:
			predecessor_arg.identity++;
			break;
		case L3B_ACCEPTED_FIXTURE_PARTIAL_PREDECESSOR:
			predecessor_arg.identity = 0;
			break;
		case L3B_ACCEPTED_FIXTURE_SAME_LOCATION_RECYCLE:
			candidate_arg.location = result.bootstrap.location;
			break;
		default:
			break;
		}
		if (successor != NULL && guard != NULL &&
		    l3b_root_acquire_once(&view->authority->catalogue, guard) ==
			    L3B_ROOT_ACQUIRED) {
			result.successor_published = l3b_arena_root_publish(
				view, &profile, blocks, guard,
				predecessor_arg, candidate_arg
			);
			l3b_root_guard_release(guard);
		}
	}
	if (mutation == L3B_ACCEPTED_FIXTURE_EMPTY) {
		view->authority->catalogue.location = 0;
	}
	struct l3b_accepted_snapshot_v1 *current =
		result.successor_published ? successor : bootstrap;
	struct l3b_role_arena *arena = (void *)((uint8_t *)view->layout +
		(result.successor_published ? blocks[13].offset : blocks[0].offset));
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, &profile, blocks);
	const size_t block = result.successor_published ? 13 : 0;
	struct l3b_pool_claim *claim = (void *)l3b_pool_claim_record(
		pool, l3b_instance_claim_location(&profile, 0, block)
	);
	const bool rejected_lineage =
		mutation == L3B_ACCEPTED_FIXTURE_WRONG_PREDECESSOR_LOCATION ||
		mutation == L3B_ACCEPTED_FIXTURE_WRONG_PREDECESSOR_IDENTITY ||
		mutation == L3B_ACCEPTED_FIXTURE_PARTIAL_PREDECESSOR ||
		mutation == L3B_ACCEPTED_FIXTURE_SAME_LOCATION_RECYCLE;
	bool refresh = true;
	switch (mutation) {
	case L3B_ACCEPTED_FIXTURE_WRONG_BLOCK:
		view->authority->catalogue.location = blocks[1].offset;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_ROLE:
		arena->role++;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_CLAIM:
		pool.blocks[block].claim = 0;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_ARENA_IDENTITY:
		arena->allocation.identity++;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_ARENA_FORMAT:
		arena->format++;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_ARENA_BYTES:
		arena->bytes--;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_RECORD_IDENTITY:
		current->record.allocation.identity++;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_RECORD_FORMAT:
		current->record.format++;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_RECORD_BYTES:
		current->record.bytes--;
		current->checksum = l3b_accepted_snapshot_checksum(current);
		refresh = false;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_RECORD_STATE:
		current->record.state = 0;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_CHECKSUM:
		current->checksum++;
		refresh = false;
		break;
	case L3B_ACCEPTED_FIXTURE_UNSORTED_NAMES:
		current->service_count = 2;
		current->virtual_service_count = 0;
		l3b_accepted_fixture_name(&current->rows[0].name, "z");
		l3b_accepted_fixture_name(&current->rows[1].name, "a");
		current->rows[1].member_revision = 7;
		break;
	case L3B_ACCEPTED_FIXTURE_DUPLICATE_NAMES:
		current->service_count = 2;
		current->virtual_service_count = 0;
		l3b_accepted_fixture_name(&current->rows[0].name, "same");
		l3b_accepted_fixture_name(&current->rows[1].name, "same");
		current->rows[1].member_revision = 7;
		break;
	case L3B_ACCEPTED_FIXTURE_INVALID_NAME:
		current->rows[0].name.bytes[0] = ' ';
		break;
	case L3B_ACCEPTED_FIXTURE_ZERO_REVISION:
		current->service_revision = 0;
		break;
	case L3B_ACCEPTED_FIXTURE_WRONG_MEMBER_REVISION:
		current->rows[1].member_revision = 1;
		break;
	case L3B_ACCEPTED_FIXTURE_OVERFLOWED_COUNTS:
		current->service_count = UINT32_MAX;
		current->checksum = l3b_accepted_snapshot_checksum(current);
		refresh = false;
		break;
	case L3B_ACCEPTED_FIXTURE_LEGACY_ROOT: {
		struct l3b_catalogue *legacy = (void *)((uint8_t *)view->layout + blocks[1].offset);
		memset(legacy, 0, sizeof(*legacy));
		legacy->descriptor.allocation.identity = 99;
		legacy->tag = L3B_CATALOGUE_TAG;
		view->authority->catalogue.location = blocks[1].offset;
		break;
	}
	case L3B_ACCEPTED_FIXTURE_V2_ROOT_MISMATCH:
		claim->allocation.location++;
		break;
	default:
		break;
	}
	if (refresh && !rejected_lineage) {
		current->checksum = l3b_accepted_snapshot_checksum(current);
	}
	munmap((void *)owner.view.layout, profile.mapping_bytes);
	return result;

failed:
	munmap((void *)owner.view.layout, profile.mapping_bytes);
	close(owner.fd);
	return (struct l3b_accepted_fixture_result){.fd = -1};
}

static uint64_t l3b_accepted_fixture_guard_location(
	int fd, const uint8_t *digest
) {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[14];
	if (!l3b_accepted_fixture_profile(&profile, blocks, digest)) {
		return UINT64_MAX;
	}
	// Inspect the guard even when the scenario deliberately closed admission
	// or corrupted a pool claim. The outer layout is still checked exactly.
	const struct l3b_layout_header *layout =
		l3b_backing_attach(fd, profile.mapping_bytes, &profile.layout);
	if (layout == NULL) {
		return UINT64_MAX;
	}
	struct l3b_root_guard *guard = l3b_layout_resolve(
		layout, L3B_LAYOUT_ROSTER, profile.layout.roster.offset,
		sizeof(*guard), _Alignof(struct l3b_root_guard)
	);
	const uint64_t location = guard == NULL ? UINT64_MAX : guard->location;
	munmap((void *)layout, profile.mapping_bytes);
	return location;
}

static bool l3b_accepted_fixture_close(int fd, const uint8_t *digest, uint64_t epoch) {
	struct l3b_instance_profile profile;
	struct l3b_layout_extent blocks[14];
	if (!l3b_accepted_fixture_profile(&profile, blocks, digest)) {
		return false;
	}
	struct l3b_instance_view view =
		l3b_instance_attach_profiled(fd, &profile, blocks);
	if (view.layout == NULL) {
		return false;
	}
	const bool closed = __atomic_compare_exchange_n(
		&view.authority->gate.state, &epoch, epoch | L3B_GATE_CLOSED_BIT,
		false, __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST
	);
	munmap((void *)view.layout, profile.mapping_bytes);
	return closed;
}
*/
import "C"

import (
	"os"
	"runtime"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

const (
	AcceptedFixtureValidBootstrap uint32 = iota
	AcceptedFixtureValidSuccessor
	AcceptedFixtureEmpty
	AcceptedFixtureWrongPredecessorLocation
	AcceptedFixtureWrongPredecessorIdentity
	AcceptedFixturePartialPredecessor
	AcceptedFixtureSameLocationRecycle
	AcceptedFixtureWrongBlock
	AcceptedFixtureWrongRole
	AcceptedFixtureWrongClaim
	AcceptedFixtureWrongArenaIdentity
	AcceptedFixtureWrongArenaFormat
	AcceptedFixtureWrongArenaBytes
	AcceptedFixtureWrongRecordIdentity
	AcceptedFixtureWrongRecordFormat
	AcceptedFixtureWrongRecordBytes
	AcceptedFixtureWrongRecordState
	AcceptedFixtureWrongChecksum
	AcceptedFixtureUnsortedNames
	AcceptedFixtureDuplicateNames
	AcceptedFixtureInvalidName
	AcceptedFixtureZeroRevision
	AcceptedFixtureWrongMemberRevision
	AcceptedFixtureOverflowedCounts
	AcceptedFixtureLegacyRoot
	AcceptedFixtureV2RootMismatch
)

// AcceptedSnapshotFixture owns a mapped authority backing and its publication facts.
type AcceptedSnapshotFixture struct {
	File               *os.File
	BlockBytes         []uint64
	Incarnation        uint64
	BootstrapLocation  uint64
	BootstrapIdentity  uint64
	SuccessorLocation  uint64
	SuccessorIdentity  uint64
	BootstrapPublished bool
	SuccessorPublished bool
}

// NewAcceptedSnapshotFixture creates one deterministic native authority root.
func NewAcceptedSnapshotFixture(mutation uint32) AcceptedSnapshotFixture {
	digest := authority.BootstrapLayoutDigest()
	var nativeDigest [C.L3B_LAYOUT_DIGEST_BYTES]C.uint8_t
	for idx := range digest {
		nativeDigest[idx] = C.uint8_t(digest[idx])
	}
	var pins runtime.Pinner
	pins.Pin(&nativeDigest[0])
	defer pins.Unpin()
	result := C.l3b_accepted_fixture_create(
		C.enum_l3b_accepted_fixture_mutation(mutation),
		&nativeDigest[0],
	)
	fixture := AcceptedSnapshotFixture{
		BlockBytes:         []uint64{1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024},
		Incarnation:        uint64(result.incarnation),
		BootstrapLocation:  uint64(result.bootstrap.location),
		BootstrapIdentity:  uint64(result.bootstrap.identity),
		SuccessorLocation:  uint64(result.successor.location),
		SuccessorIdentity:  uint64(result.successor.identity),
		BootstrapPublished: bool(result.bootstrap_published),
		SuccessorPublished: bool(result.successor_published),
	}
	if result.fd >= 0 {
		fixture.File = os.NewFile(uintptr(result.fd), "l3b-accepted-snapshot")
	}
	return fixture
}

// AcceptedSnapshotGuardLocation reads the fixture's mapped guard location.
func AcceptedSnapshotGuardLocation(file *os.File) uint64 {
	if file == nil {
		return ^uint64(0)
	}
	digest := authority.BootstrapLayoutDigest()
	var nativeDigest [C.L3B_LAYOUT_DIGEST_BYTES]C.uint8_t
	for idx := range digest {
		nativeDigest[idx] = C.uint8_t(digest[idx])
	}
	var pins runtime.Pinner
	pins.Pin(&nativeDigest[0])
	defer pins.Unpin()
	return uint64(C.l3b_accepted_fixture_guard_location(C.int(file.Fd()), &nativeDigest[0]))
}

// CloseAcceptedSnapshotEpoch closes the fixture's current admission epoch.
func CloseAcceptedSnapshotEpoch(file *os.File, epoch uint64) bool {
	if file == nil {
		return false
	}
	digest := authority.BootstrapLayoutDigest()
	var nativeDigest [C.L3B_LAYOUT_DIGEST_BYTES]C.uint8_t
	for idx := range digest {
		nativeDigest[idx] = C.uint8_t(digest[idx])
	}
	var pins runtime.Pinner
	pins.Pin(&nativeDigest[0])
	defer pins.Unpin()
	return bool(C.l3b_accepted_fixture_close(
		C.int(file.Fd()),
		&nativeDigest[0],
		C.uint64_t(epoch),
	))
}
