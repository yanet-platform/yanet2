package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../

#include <stdbool.h>
#include <stdint.h>
#include <string.h>

#include <stdlib.h>
#include <string.h>

#include "objects/l3b/api/l3b_accepted_snapshot.h"
#include "objects/l3b/api/l3b_arena.h"
#include "objects/l3b/api/l3b_instance.h"
#include "objects/l3b/api/l3b_journal.h"
#include "objects/l3b/api/l3b_pool.h"
#include "writer_domain.h"

// This participant's own roster record: it survives both closures and is
// cleared by Leave, which is exactly what a snapshot writer needs.
static bool
go_snapshot_slot_held(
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
	       __atomic_load_n(
		       &view->slots[slot].held_epoch, __ATOMIC_SEQ_CST
	       ) == epoch;
}

// The snapshot arena of one block-0/13 extent.
//
// It is claimed exactly like the block-12 writer arena: the claim names slot 0,
// the arena records the exact extent, and every later append happens inside it.
static struct l3b_role_arena *go_snapshot_arena(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t block
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    (block != L3B_ACCEPTED_SNAPSHOT_BLOCK_A &&
	     block != L3B_ACCEPTED_SNAPSHOT_BLOCK_B)) {
		return NULL;
	}

	return l3b_role_arena_resolve(
		view,
		profile,
		blocks,
		block,
		L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE,
		L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT
	);
}

// Publish the sealed initial snapshot as the catalogue root and prove it.
//
// The existing publication path is used with an empty predecessor, which accepts
// only an exact bootstrap record and takes the root only from zero. The installed
// root is then read back and resolved through the exact resolver, so the bootstrap
// is proved and a second call, which sees a non-zero root, cannot publish again.
//
// The outcomes are distinct: 0 when this call published nothing (the publication
// helper can refuse before the compare/exchange, so 0 does not name the cause), 1
// when the record was taken and proved, 2 when the compare/exchange succeeded but
// the read-back does not prove it. The last case is not a refusal - the record is
// the root, and the caller has to report uncertainty without retrying or
// reopening.
static int
go_snapshot_root_publish(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t location,
	uint64_t identity
) {
	if (view == NULL || profile == NULL || blocks == NULL || epoch == 0 ||
	    incarnation == 0 || location == 0 || identity == 0 ||
	    !go_snapshot_slot_held(view, 0, epoch, incarnation)) {
		return 0;
	}
	const struct l3b_allocation_ref candidate = {location, identity};
	if (!l3b_arena_root_publish(
		    view,
		    profile,
		    blocks,
		    NULL,
		    (struct l3b_allocation_ref){0, 0},
		    candidate
	    )) {
		// Nothing was published by this call; the helper may have refused
		// before the compare/exchange, so this says nothing about the root.
		return 0;
	}
	if (__atomic_load_n(
		    &view->authority->catalogue.location, __ATOMIC_SEQ_CST
	    ) != location ||
	    l3b_accepted_snapshot_resolve_exact(
		    view, profile, blocks, candidate, 0
	    ) == NULL) {
		return 2;
	}

	return 1;
}

// Resolve the current catalogue root as an accepted snapshot.
//
// The existing protected read is used: it acquires the guard, resolves the exact
// record the root names and keeps the guard held until the reference was handed
// out, so this wrapper only copies the reference and releases it.
static bool
go_accepted_root(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    location == NULL || identity == NULL || epoch == 0 ||
	    incarnation == 0 ||
	    !go_snapshot_slot_held(view, 0, epoch, incarnation)) {
		return false;
	}
	size_t count = 0;
	struct l3b_root_guard *guard =
		(void *)l3b_layout_guards(view->layout, &count);
	if (guard == NULL || count == 0) {
		return false;
	}
	const struct l3b_accepted_snapshot_read read =
		l3b_accepted_snapshot_acquire_once(view, profile, blocks, guard);
	if (read.result != L3B_ROOT_ACQUIRED) {
		return false;
	}
	*location = read.ref.location;
	*identity = read.ref.identity;
	l3b_root_guard_release(guard);

	return true;
}

// Copy the current catalogue root out as one value.
//
// The root is pinned under the guard, resolved exactly and copied while the
// guard is held, so the caller reads one composition that cannot change under
// it. The rows are the packed form of the writer, so a reader cannot invent a
// field the record does not have.
static bool
go_snapshot_read_root(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	uint64_t *location,
	uint64_t *identity,
	uint64_t *service_revision,
	uint64_t *virtual_service_revision,
	uint64_t *module_config_revision,
	uint32_t *services,
	uint32_t *virtual_services,
	uint32_t *module_configs,
	uint8_t *rows,
	uint64_t capacity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    location == NULL || identity == NULL || service_revision == NULL ||
	    virtual_service_revision == NULL ||
	    module_config_revision == NULL || services == NULL ||
	    virtual_services == NULL || module_configs == NULL ||
	    (rows == NULL && capacity != 0) || epoch == 0 ||
	    incarnation == 0 ||
	    !go_snapshot_slot_held(view, 0, epoch, incarnation)) {
		return false;
	}
	size_t count = 0;
	struct l3b_root_guard *guard =
		(void *)l3b_layout_guards(view->layout, &count);
	if (guard == NULL || count == 0) {
		return false;
	}
	const struct l3b_accepted_snapshot_read read =
		l3b_accepted_snapshot_acquire_once(view, profile, blocks, guard);
	if (read.result != L3B_ROOT_ACQUIRED || read.snapshot == NULL) {
		l3b_root_guard_release(guard);
		return false;
	}
	const struct l3b_accepted_snapshot_v1 *snapshot = read.snapshot;
	const uint64_t total = (uint64_t)snapshot->service_count +
			       snapshot->virtual_service_count +
			       snapshot->module_config_count;
	// A caller that only asks for the composition passes no buffer: the row
	// count is the record's own declared number, so it can be read before any
	// memory is sized for it.
	if (rows != NULL) {
		if (total * sizeof(struct l3b_accepted_snapshot_row) >
		    capacity) {
			l3b_root_guard_release(guard);
			return false;
		}
		memcpy(rows, snapshot->rows,
		       total * sizeof(struct l3b_accepted_snapshot_row));
	}
	*location = read.ref.location;
	*identity = read.ref.identity;
	*service_revision = snapshot->service_revision;
	*virtual_service_revision = snapshot->virtual_service_revision;
	*module_config_revision = snapshot->module_config_revision;
	*services = snapshot->service_count;
	*virtual_services = snapshot->virtual_service_count;
	*module_configs = snapshot->module_config_count;
	l3b_root_guard_release(guard);

	return true;
}

// Whether one more record of this size still fits, without moving the cursor.
//
// The cursor is only advanced by the append below, after the identity was
// reserved, so a refusal at either step leaves the arena exactly as it was.
static bool
go_snapshot_room(const struct l3b_role_arena *arena, uint64_t bytes) {
	if (arena == NULL || bytes == 0 ||
	    bytes % L3B_ROLE_ARENA_ALIGNMENT != 0) {
		return false;
	}
	const uint64_t current =
		__atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST);
	if (current < sizeof(struct l3b_role_arena) ||
	    current > arena->bytes ||
	    current > UINT64_MAX - (L3B_ROLE_ARENA_ALIGNMENT - 1)) {
		return false;
	}
	const uint64_t offset = (current + L3B_ROLE_ARENA_ALIGNMENT - 1) /
				L3B_ROLE_ARENA_ALIGNMENT *
				L3B_ROLE_ARENA_ALIGNMENT;

	return offset <= arena->bytes && bytes <= arena->bytes - offset;
}

// Claim and seal the snapshot arena of one block.
//
// A block already claimed, a foreign epoch or another participant is refused
// before any identity is reserved.
static bool
go_snapshot_arena_claim(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	size_t slot,
	uint64_t epoch,
	uint64_t incarnation,
	size_t block
) {
	if (view == NULL || view->layout == NULL || profile == NULL ||
	    blocks == NULL || epoch == 0 || incarnation == 0 ||
	    slot >= view->slot_count || slot != L3B_GUEST_CONTROLPLANE_SLOT ||
	    (block != L3B_ACCEPTED_SNAPSHOT_BLOCK_A &&
	     block != L3B_ACCEPTED_SNAPSHOT_BLOCK_B) ||
	    __atomic_load_n(&view->slots[slot].incarnation, __ATOMIC_SEQ_CST) !=
		    incarnation ||
	    __atomic_load_n(&view->slots[slot].held_epoch, __ATOMIC_SEQ_CST) !=
		    epoch ||
	    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
	    !l3b_instance_profile_has_pool(profile)) {
		return false;
	}
	const struct l3b_pool_view pool =
		l3b_instance_profile_attach_pool(view->layout, profile, blocks);
	if (pool.blocks == NULL || pool.count != profile->blocks) {
		return false;
	}
	const struct l3b_pool_block *extent = &pool.blocks[block];
	if (extent->storage.bytes > UINT32_MAX ||
	    extent->storage.bytes < sizeof(struct l3b_role_arena) ||
	    __atomic_load_n(&extent->claim, __ATOMIC_SEQ_CST) != 0) {
		return false;
	}
	const uint64_t locator =
		l3b_instance_claim_location(profile, slot, block);
	struct l3b_pool_claim *claim =
		(void *)l3b_pool_claim_record(pool, locator);
	if (locator == 0 || claim == NULL || claim->allocation.location != 0 ||
	    claim->allocation.identity != 0 || claim->participant != 0 ||
	    claim->operation != 0) {
		return false;
	}
	const uint64_t identity = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 2
	);
	if (identity == 0) {
		return false;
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
		    arena, claim, L3B_ACCEPTED_SNAPSHOT_ARENA_ROLE,
		    L3B_ACCEPTED_SNAPSHOT_ARENA_FORMAT, extent->storage.bytes
	    )) {
		return false;
	}

	return true;
}

// Append one sealed accepted snapshot and return its reference.
//
// The record is built and fully validated in a private buffer first, so a
// composition that breaks the format, length, ordering or checksum rules never
// moves the arena cursor and never publishes a sealed state. Only a verified
// record is copied into the arena, after the cursor gave it a place.
static bool
go_snapshot_seal(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t epoch,
	uint64_t incarnation,
	size_t block,
	uint64_t operation,
	uint64_t predecessor_location,
	uint64_t predecessor_identity,
	uint64_t service_revision,
	uint64_t virtual_service_revision,
	uint64_t module_config_revision,
	uint32_t service_count,
	uint32_t virtual_service_count,
	uint32_t module_config_count,
	const uint8_t *rows,
	uint64_t rows_bytes,
	uint64_t expected_sequence,
	uint64_t expected_start,
	uint64_t expected_end,
	uint64_t *location,
	uint64_t *identity
) {
	if (view == NULL || profile == NULL || blocks == NULL ||
	    location == NULL || identity == NULL || epoch == 0 ||
	    incarnation == 0 || service_revision == 0 ||
	    virtual_service_revision == 0 || module_config_revision == 0 ||
	    !go_snapshot_slot_held(view, 0, epoch, incarnation)) {
		return false;
	}
	const uint64_t row_count =
		(uint64_t)service_count + virtual_service_count +
		module_config_count;
	if (row_count >
	    (UINT64_MAX - sizeof(struct l3b_accepted_snapshot_v1)) /
		    sizeof(struct l3b_accepted_snapshot_row)) {
		return false;
	}
	// The caller passes the row bytes; the record is the header plus them.
	if (rows_bytes !=
	    row_count * sizeof(struct l3b_accepted_snapshot_row)) {
		return false;
	}
	const uint64_t bytes =
		sizeof(struct l3b_accepted_snapshot_v1) + rows_bytes;
	if (bytes > UINT32_MAX || bytes % L3B_ROLE_ARENA_ALIGNMENT != 0 ||
	    (rows_bytes != 0 && rows == NULL)) {
		return false;
	}
	// The initial empty snapshot is the one record without an operation and
	// without a predecessor, and it is the only thing an empty root accepts:
	// once a catalogue exists this form is refused, so it cannot be appended
	// again after admission opened.
	if (operation == 0) {
		if (row_count != 0 || predecessor_location != 0 ||
		    predecessor_identity != 0 ||
		    l3b_gate_open_epoch(&view->authority->gate) != epoch ||
		    __atomic_load_n(
			    &view->authority->catalogue.location, __ATOMIC_SEQ_CST
		    ) != 0) {
			return false;
		}
	} else if (predecessor_location == 0 || predecessor_identity == 0) {
		return false;
	}
	struct l3b_role_arena *arena =
		go_snapshot_arena(view, profile, blocks, block);
	if (arena == NULL) {
		return false;
	}
	// A published snapshot is a normal write: the writer word has to admit and
	// the gate has to be open under the caller's lock. The empty-root
	// initialization above is the one path that runs before admission exists.
	if (operation != 0) {
		struct l3b_role_arena *writer_arena = l3b_role_arena_resolve(
			view,
			profile,
			blocks,
			L3B_WRITER_DOMAIN_BLOCK,
			L3B_WRITER_ARENA_ROLE,
			L3B_WRITER_ARENA_FORMAT
		);
		const struct l3b_writer_domain_v1 *domain =
			l3b_writer_domain(writer_arena);
		if (domain == NULL || domain->epoch != epoch ||
		    domain->owner_incarnation != incarnation ||
		    !l3b_writer_admitted(domain) ||
		    l3b_journal_sequence(domain) != expected_sequence ||
		    l3b_gate_open_epoch(&view->authority->gate) != epoch) {
			return false;
		}
	}
	// Build and check the record with a fixed non-zero placeholder identity:
	// every rule except the identity itself is checked here, so a refused
	// composition spends no identity and moves no cursor.
	const uint64_t placeholder = 1;
	struct l3b_accepted_snapshot_v1 *record = malloc(bytes);
	if (record == NULL) {
		return false;
	}
	memset(record, 0, bytes);
	if (rows_bytes != 0) {
		memcpy(record->rows, rows, rows_bytes);
	}
	record->record.allocation.identity = placeholder;
	record->record.format = L3B_ACCEPTED_SNAPSHOT_FORMAT_V1;
	record->record.bytes = (uint32_t)bytes;
	record->record.operation = operation;
	record->predecessor =
		(struct l3b_allocation_ref){predecessor_location,
					     predecessor_identity};
	record->service_revision = service_revision;
	record->virtual_service_revision = virtual_service_revision;
	record->module_config_revision = module_config_revision;
	record->service_count = service_count;
	record->virtual_service_count = virtual_service_count;
	record->module_config_count = module_config_count;
	record->reserved = 0;
	record->record.state = L3B_ACCEPTED_SNAPSHOT_SEALED;
	record->checksum = l3b_accepted_snapshot_checksum(record);
	// The checker only compares a non-zero location and the identity, so this
	// reference names the arena, not the final cell.
	const struct l3b_allocation_ref provisional = {
		blocks[block].offset + sizeof(struct l3b_role_arena), placeholder
	};
	if (!l3b_accepted_snapshot_valid(record, provisional, operation)) {
		free(record);
		return false;
	}
	// The record is valid, so the room is proved without touching the cursor
	// and only then is the identity spent. A refusal at either step leaves the
	// arena as it was.
	if (!go_snapshot_room(arena, bytes)) {
		free(record);
		return false;
	}
	// Mutation seals must match both ends before spending an identity or room.
	if (operation != 0) {
		const uint64_t cursor = __atomic_load_n(
			&arena->append_offset, __ATOMIC_SEQ_CST
		);
		const uint64_t alignment = L3B_ROLE_ARENA_ALIGNMENT;
		if (expected_start == 0 || expected_end <= expected_start ||
		    expected_end > arena->bytes ||
		    cursor > expected_start ||
		    (cursor + alignment - 1) / alignment * alignment !=
			    expected_start ||
		    bytes != expected_end - expected_start) {
			free(record);
			return false;
		}
	}
	const uint64_t reserved = l3b_allocation_reserve_ids(
		&view->authority->identity_high_water, 1
	);
	if (reserved == 0) {
		free(record);
		return false;
	}
	const uint64_t offset = l3b_role_arena_append(arena, bytes);
	if (offset == 0 ||
	     (operation != 0 &&
	     (offset != expected_start ||
	      __atomic_load_n(&arena->append_offset, __ATOMIC_SEQ_CST) !=
		      expected_end))) {
		free(record);
		return false;
	}
	record->record.allocation.identity = reserved;
	record->checksum = l3b_accepted_snapshot_checksum(record);
	// The body is copied first and the sealed state is published last, so a
	// reader never sees a sealed record over a half-written body.
	struct l3b_accepted_snapshot_v1 *published =
		(void *)((char *)arena + offset);
	record->record.state = 0;
	memcpy(published, record, bytes);
	free(record);
	__atomic_store_n(
		&published->record.state,
		L3B_ACCEPTED_SNAPSHOT_SEALED,
		__ATOMIC_RELEASE
	);
	*location = blocks[block].offset + offset;
	*identity = reserved;

	return true;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"sort"
	"unsafe"
)

// SnapshotRow is one row of an accepted snapshot: the object's ASCII name, its
// exact reference and the member revision. Only services carry a member
// revision; the other two sections leave it zero.
type SnapshotRow struct {
	Name           string
	Record         AllocationRef
	MemberRevision uint64
}

// AcceptedSnapshot is the composition to seal into blocks 0/13.
//
// The three revisions are taken as given: this package does not decide where a
// revision comes from, it only checks the documented invariants. The sections
// are sorted here by ASCII name, so the caller does not have to pre-sort them.
type AcceptedSnapshot struct {
	Predecessor            AllocationRef
	Services               []SnapshotRow
	VirtualServices        []SnapshotRow
	ModuleConfigs          []SnapshotRow
	ServiceRevision        uint64
	VirtualServiceRevision uint64
	ModuleConfigRevision   uint64
}

// The two blocks an accepted snapshot can live in.
const (
	AcceptedSnapshotBlockA uint32 = 0
	AcceptedSnapshotBlockB uint32 = 13
)

const (
	acceptedNameBytes = 79

	// One packed row: the 80-byte name, the 16-byte reference and the
	// 8-byte member revision, matching struct l3b_accepted_snapshot_row.
	snapshotRowBytes = 104
)

// ClaimSnapshotArena claims and seals the snapshot arena of block 0 or 13.
func (m *InstanceParticipant) ClaimSnapshotArena(epoch uint64, block uint32) error {
	state := m.state
	if state == nil {
		return ErrJournalUnbound
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.slot == nil || state.profile == nil ||
		state.slotIndex != uint32(PublisherV2ControlplaneSlot) ||
		state.incarnation == 0 {
		return ErrJournalUnbound
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	defer pins.Unpin()
	if !bool(C.go_snapshot_arena_claim(
		&state.view,
		&state.profile.native,
		&state.profile.blocks[0],
		C.size_t(state.slotIndex),
		C.uint64_t(epoch),
		C.uint64_t(state.incarnation),
		C.size_t(block),
	)) {
		return ErrJournalRefused
	}

	return nil
}

// SnapshotAppendPlan binds one planned snapshot append to its live writer.
//
// It is not evidence of a reservation after the publisher stops.
type SnapshotAppendPlan struct {
	owner                        *InstanceParticipant
	incarnation, epoch, sequence uint64
	operation                    uint64
	block                        uint32
	predecessor                  AllocationRef
	counts                       [3]int
	start, end                   uint64
}

// SealAcceptedSnapshot appends one sealed accepted snapshot and returns its
// reference. The returned reference is what a journal record publishes as its
// candidate; nothing is made the root here.
//
// The seal checks the plan's context and both ends of its range before spending
// an identity or moving the cursor.
func (m *InstanceParticipant) SealAcceptedSnapshot(
	epoch, operation uint64, snapshot AcceptedSnapshot, block uint32,
	plan SnapshotAppendPlan,
) (AllocationRef, error) {
	var ref AllocationRef
	if operation == 0 {
		// The operation-less record is the bootstrap and has exactly one path.
		return ref, ErrJournalRefused
	}
	if err := snapshot.valid(false); err != nil {
		return ref, err
	}
	rows := snapshot.rows()
	packed := make([]byte, len(rows)*snapshotRowBytes)
	for index, row := range rows {
		base := packed[index*snapshotRowBytes:]
		base[0] = byte(len(row.Name))
		copy(base[1:1+acceptedNameBytes], row.Name)
		putU64(base[80:], row.Record.Location)
		putU64(base[88:], row.Record.Identity)
		putU64(base[96:], row.MemberRevision)
	}
	var location, identity C.uint64_t
	var pins runtime.Pinner
	if len(packed) != 0 {
		pins.Pin(&packed[0])
	}
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	counts := [3]int{len(snapshot.Services), len(snapshot.VirtualServices), len(snapshot.ModuleConfigs)}
	sealed := m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		if plan.owner != m || plan.incarnation != uint64(incarnation) ||
			plan.epoch != epoch || plan.operation != operation ||
			plan.block != block || plan.predecessor != snapshot.Predecessor ||
			plan.counts != counts {
			return false
		}
		var pointer *C.uint8_t
		if len(packed) != 0 {
			pointer = (*C.uint8_t)(unsafe.Pointer(&packed[0]))
		}

		return bool(C.go_snapshot_seal(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			C.size_t(block), C.uint64_t(operation),
			C.uint64_t(snapshot.Predecessor.Location),
			C.uint64_t(snapshot.Predecessor.Identity),
			C.uint64_t(snapshot.ServiceRevision),
			C.uint64_t(snapshot.VirtualServiceRevision),
			C.uint64_t(snapshot.ModuleConfigRevision),
			C.uint32_t(len(snapshot.Services)),
			C.uint32_t(len(snapshot.VirtualServices)),
			C.uint32_t(len(snapshot.ModuleConfigs)),
			pointer, C.uint64_t(len(packed)), C.uint64_t(plan.sequence),
			C.uint64_t(plan.start), C.uint64_t(plan.end),
			&location, &identity,
		))
	})
	if !sealed {
		return ref, ErrJournalRefused
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, nil
}

func (m *InstanceParticipant) withSnapshotMapping(
	operation func(
		*C.struct_l3b_instance_view, *C.struct_l3b_instance_profile,
		*C.struct_l3b_layout_extent, C.uint64_t,
	) bool,
) bool {
	state := m.state
	if state == nil {
		return false
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.slot == nil || state.profile == nil ||
		state.slotIndex != uint32(PublisherV2ControlplaneSlot) ||
		state.incarnation == 0 {
		return false
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	defer pins.Unpin()

	return operation(
		&state.view, &state.profile.native, &state.profile.blocks[0],
		C.uint64_t(state.incarnation),
	)
}

// InitialSnapshotRevision is the non-zero revision an empty list starts from.
const InitialSnapshotRevision uint64 = 1

// SnapshotChange names the list an accepted operation added to or removed from.
//
// The values are the composition change, not the request: 0 means the list is
// untouched (a content replacement, including O19, preserves every revision),
// +1 is a create and -1 a delete. ParentService is the exact service a virtual
// service create or delete belongs to; its member revision advances in the same
// candidate and every other service keeps its value.
type SnapshotChange struct {
	Services        int
	VirtualServices int
	ModuleConfigs   int
	// ParentService and ParentRecord are the exact parent the verified request
	// named: the name identifies the row and the reference proves it is that
	// object, not a different one with the same name.
	ParentService string
	ParentRecord  AllocationRef
}

// AdvanceAcceptedSnapshot returns the candidate composition with the revisions
// Design 3.3 assigns to it.
//
// The three header revisions are the independent composition revisions of the
// Service, virtual-service and module-config lists, taken from the predecessor
// and advanced only for the list the operation changed. They are never derived
// from the request, the token, the incarnation or a publication counter, and an
// increment never wraps to zero.
func AdvanceAcceptedSnapshot(
	previous AcceptedSnapshot, change SnapshotChange,
) (AcceptedSnapshot, error) {
	// One operation changes one list: a create or delete of a virtual service
	// is still a virtual-service change, and its parent Service is touched
	// through the member revision, not through the service composition.
	touched := 0
	for _, count := range []int{
		change.Services, change.VirtualServices, change.ModuleConfigs,
	} {
		if count < -1 || count > 1 {
			return AcceptedSnapshot{}, fmt.Errorf(
				"snapshot change %d is not one create or delete", count,
			)
		}
		if count != 0 {
			touched++
		}
	}
	if touched > 1 {
		return AcceptedSnapshot{}, errors.New(
			"one operation changes one list, not several",
		)
	}
	next := previous
	next.Services = append([]SnapshotRow(nil), previous.Services...)
	next.VirtualServices = append([]SnapshotRow(nil), previous.VirtualServices...)
	next.ModuleConfigs = append([]SnapshotRow(nil), previous.ModuleConfigs...)
	var err error
	if change.Services != 0 {
		next.ServiceRevision, err = advanceRevision(previous.ServiceRevision)
		if err != nil {
			return AcceptedSnapshot{}, err
		}
	}
	if change.ModuleConfigs != 0 {
		next.ModuleConfigRevision, err = advanceRevision(
			previous.ModuleConfigRevision,
		)
		if err != nil {
			return AcceptedSnapshot{}, err
		}
	}
	if change.VirtualServices != 0 {
		next.VirtualServiceRevision, err = advanceRevision(
			previous.VirtualServiceRevision,
		)
		if err != nil {
			return AcceptedSnapshot{}, err
		}
		// The parent service of the virtual service advances with it; a
		// create or delete that names no exact parent is not applied.
		if change.ParentService == "" {
			return AcceptedSnapshot{}, errors.New(
				"a virtual-service create or delete requires its parent service",
			)
		}
		parent := -1
		for index, row := range next.Services {
			if row.Name == change.ParentService {
				parent = index
				break
			}
		}
		if parent < 0 {
			return AcceptedSnapshot{}, fmt.Errorf(
				"parent service %q is not in the predecessor",
				change.ParentService,
			)
		}
		// The parent is the object the request named, not another one that
		// happens to carry the same name.
		if change.ParentRecord.Location == 0 ||
			change.ParentRecord.Identity == 0 ||
			next.Services[parent].Record != change.ParentRecord {
			return AcceptedSnapshot{}, fmt.Errorf(
				"parent service %q is not the referenced object",
				change.ParentService,
			)
		}
		next.Services[parent].MemberRevision, err = advanceRevision(
			next.Services[parent].MemberRevision,
		)
		if err != nil {
			return AcceptedSnapshot{}, err
		}
	}

	return next, nil
}

// advanceRevision advances one revision without ever wrapping to zero.
func advanceRevision(revision uint64) (uint64, error) {
	if revision == 0 {
		return 0, errors.New("accepted snapshot revision is zero")
	}
	if revision == ^uint64(0) {
		return 0, errors.New("accepted snapshot revision cannot advance")
	}

	return revision + 1, nil
}

// EmptyAcceptedSnapshot is the initial accepted state: three non-zero revisions
// of empty lists and no predecessor.
func EmptyAcceptedSnapshot() AcceptedSnapshot {
	return AcceptedSnapshot{
		ServiceRevision:        InitialSnapshotRevision,
		VirtualServiceRevision: InitialSnapshotRevision,
		ModuleConfigRevision:   InitialSnapshotRevision,
	}
}

// BootstrapAcceptedSnapshotRoot seals the initial accepted snapshot and publishes
// it as the catalogue root in one step.
//
// Both halves run inside the same participant lock, so the empty root cannot be
// observed twice by two bootstraps: the record is appended and the root is taken
// in the same window, and the installed root is read back before returning. This
// is the only path that writes an operation-less snapshot; the ordinary seal
// refuses that form.
func (m *InstanceParticipant) BootstrapAcceptedSnapshotRoot(epoch uint64) (AllocationRef, error) {
	var ref AllocationRef
	initial := EmptyAcceptedSnapshot()
	if err := initial.valid(true); err != nil {
		return ref, err
	}
	var location, identity C.uint64_t
	// The seal receives the addresses of both words; the publish below receives
	// their values. The pin covers the call that does take the addresses.
	var pins runtime.Pinner
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	// The status is separate from the mapping: a root that was published and
	// cannot be read back is not a refusal, and the caller must not treat it as
	// one.
	status := 0
	published := m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		if !bool(C.go_snapshot_seal(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			C.size_t(AcceptedSnapshotBlockA), 0, 0, 0,
			C.uint64_t(initial.ServiceRevision),
			C.uint64_t(initial.VirtualServiceRevision),
			C.uint64_t(initial.ModuleConfigRevision),
			0, 0, 0, nil, 0, 0, 0, 0, &location, &identity,
		)) {
			return true
		}
		status = int(C.go_snapshot_root_publish(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			location, identity,
		))

		return true
	})
	if !published {
		return ref, ErrJournalUnbound
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}
	switch status {
	case 1:
		return ref, nil
	case 2:
		// The record is the root but the read-back does not prove it. The
		// caller must not retry, reopen the backing or admit on top of this.
		return ref, ErrJournalUnavailable
	default:
		// The record was sealed but this call did not publish it, so it is not
		// an installed root and is not returned as one.
		return AllocationRef{}, ErrJournalRefused
	}
}

// AcceptedSnapshotRoot returns the accepted snapshot the catalogue root names.
//
// It is a read: the root is pinned under a guard and resolved exactly, so a caller
// can prove which record is current without trusting a location alone.
func (m *InstanceParticipant) AcceptedSnapshotRoot(epoch uint64) (AllocationRef, bool) {
	var ref AllocationRef
	var location, identity C.uint64_t
	var pins runtime.Pinner
	pins.Pin(&location)
	pins.Pin(&identity)
	defer pins.Unpin()
	found := m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		return bool(C.go_accepted_root(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			&location, &identity,
		))
	})
	if !found {
		return ref, false
	}
	ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}

	return ref, true
}

// AcceptedSnapshotRootState is the whole composition the current root names.
type AcceptedSnapshotRootState struct {
	Ref                    AllocationRef
	Services               []SnapshotRow
	VirtualServices        []SnapshotRow
	ModuleConfigs          []SnapshotRow
	ServiceRevision        uint64
	VirtualServiceRevision uint64
	ModuleConfigRevision   uint64
}

// ResolveAcceptedSnapshotRoot reads the current accepted inventory.
//
// The root is proved exactly and copied under its guard, so the caller builds a
// successor from one composition that cannot move under it. The row count is read
// first and the copy then has to bring exactly that composition: a root that moved
// between the two reads is refused, never mixed.
func (m *InstanceParticipant) ResolveAcceptedSnapshotRoot(
	epoch uint64,
) (AcceptedSnapshotRootState, error) {
	var out AcceptedSnapshotRootState
	var probeServices, probeVirtualServices, probeModuleConfigs C.uint32_t
	var probePins runtime.Pinner
	probePins.Pin(&probeServices)
	probePins.Pin(&probeVirtualServices)
	probePins.Pin(&probeModuleConfigs)
	defer probePins.Unpin()
	probed := m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		var location, identity C.uint64_t
		var serviceRevision, virtualServiceRevision, moduleConfigRevision C.uint64_t
		// The probe reads nothing but these words, and every one of them is a Go
		// pointer handed to C for this call.
		var inner runtime.Pinner
		inner.Pin(&location)
		inner.Pin(&identity)
		inner.Pin(&serviceRevision)
		inner.Pin(&virtualServiceRevision)
		inner.Pin(&moduleConfigRevision)
		defer inner.Unpin()

		return bool(C.go_snapshot_read_root(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			&location, &identity,
			&serviceRevision, &virtualServiceRevision,
			&moduleConfigRevision,
			&probeServices, &probeVirtualServices, &probeModuleConfigs,
			nil, 0,
		))
	})
	if !probed {
		return out, ErrJournalRefused
	}
	rowCount := uint64(probeServices) + uint64(probeVirtualServices) +
		uint64(probeModuleConfigs)
	packed := make([]byte, int(rowCount)*snapshotRowBytes)
	var location, identity C.uint64_t
	var serviceRevision, virtualServiceRevision, moduleConfigRevision C.uint64_t
	var pins runtime.Pinner
	if len(packed) != 0 {
		pins.Pin(&packed[0])
	}
	pins.Pin(&location)
	pins.Pin(&identity)
	pins.Pin(&serviceRevision)
	pins.Pin(&virtualServiceRevision)
	pins.Pin(&moduleConfigRevision)
	defer pins.Unpin()
	var services, virtualServices, moduleConfigs C.uint32_t
	pins.Pin(&services)
	pins.Pin(&virtualServices)
	pins.Pin(&moduleConfigs)
	copied := m.withSnapshotMapping(func(
		view *C.struct_l3b_instance_view, profile *C.struct_l3b_instance_profile,
		blocks *C.struct_l3b_layout_extent, incarnation C.uint64_t,
	) bool {
		var pointer *C.uint8_t
		if len(packed) != 0 {
			pointer = (*C.uint8_t)(unsafe.Pointer(&packed[0]))
		}

		return bool(C.go_snapshot_read_root(
			view, profile, blocks, C.uint64_t(epoch), incarnation,
			&location, &identity,
			&serviceRevision, &virtualServiceRevision,
			&moduleConfigRevision,
			&services, &virtualServices, &moduleConfigs,
			pointer, C.uint64_t(len(packed)),
		))
	})
	if !copied || services != probeServices ||
		virtualServices != probeVirtualServices ||
		moduleConfigs != probeModuleConfigs {
		return out, ErrJournalRefused
	}
	out.Ref = AllocationRef{Location: uint64(location), Identity: uint64(identity)}
	out.ServiceRevision = uint64(serviceRevision)
	out.VirtualServiceRevision = uint64(virtualServiceRevision)
	out.ModuleConfigRevision = uint64(moduleConfigRevision)
	rows := make([]SnapshotRow, int(rowCount))
	for index := range rows {
		base := packed[index*snapshotRowBytes:]
		length := int(base[0])
		rows[index] = SnapshotRow{
			Name:           string(base[1 : 1+length]),
			Record:         AllocationRef{Location: getU64(base[80:]), Identity: getU64(base[88:])},
			MemberRevision: getU64(base[96:]),
		}
	}
	at := 0
	out.Services = rows[at : at+int(services)]
	at += int(services)
	out.VirtualServices = rows[at : at+int(virtualServices)]
	at += int(virtualServices)
	out.ModuleConfigs = rows[at : at+int(moduleConfigs)]

	return out, nil
}

// rows returns the three sections in the documented order.
func (m AcceptedSnapshot) rows() []SnapshotRow {
	rows := make([]SnapshotRow, 0,
		len(m.Services)+len(m.VirtualServices)+len(m.ModuleConfigs))
	rows = append(rows, m.Services...)
	rows = append(rows, m.VirtualServices...)
	rows = append(rows, m.ModuleConfigs...)

	return rows
}

// valid checks the invariants of the snapshot record before anything is written.
//
// The initial empty snapshot is the one record without an operation and without
// a predecessor; its three revisions are still non-zero, so a reader can tell it
// from an uninitialized record.
func (m AcceptedSnapshot) valid(initial bool) error {
	if initial {
		if len(m.Services)+len(m.VirtualServices)+len(m.ModuleConfigs) != 0 {
			return errors.New("the initial accepted snapshot has no rows")
		}
		if m.Predecessor.Location != 0 || m.Predecessor.Identity != 0 {
			return errors.New("the initial accepted snapshot has no predecessor")
		}
	} else if m.Predecessor.Location == 0 || m.Predecessor.Identity == 0 {
		return errors.New("accepted snapshot requires a predecessor")
	}
	if m.ServiceRevision == 0 || m.VirtualServiceRevision == 0 ||
		m.ModuleConfigRevision == 0 {
		return errors.New("accepted snapshot requires three revisions")
	}
	// An empty composition is legal: deleting the last object leaves a
	// predecessor, three revisions and no rows.
	for _, section := range []struct {
		name     string
		rows     []SnapshotRow
		services bool
	}{
		{"services", m.Services, true},
		{"virtual services", m.VirtualServices, false},
		{"module configs", m.ModuleConfigs, false},
	} {
		names := make([]string, 0, len(section.rows))
		for _, row := range section.rows {
			if err := checkName(row.Name); err != nil {
				return fmt.Errorf("%s: %w", section.name, err)
			}
			names = append(names, row.Name)
			if row.Record.Location == 0 || row.Record.Identity == 0 {
				return fmt.Errorf("%s %q: empty record reference", section.name, row.Name)
			}
			if section.services && row.MemberRevision == 0 {
				return fmt.Errorf("%s %q: service row requires a member revision", section.name, row.Name)
			}
			if !section.services && row.MemberRevision != 0 {
				return fmt.Errorf("%s %q: member revision belongs to a service", section.name, row.Name)
			}
		}
		if !sort.StringsAreSorted(names) {
			return fmt.Errorf("%s: rows are not in ASCII order", section.name)
		}
	}

	return nil
}

func checkName(name string) error {
	if len(name) == 0 || len(name) > acceptedNameBytes {
		return fmt.Errorf("%q: name length out of range", name)
	}
	for _, char := range []byte(name) {
		if (char < 'A' || char > 'Z') && (char < 'a' || char > 'z') &&
			(char < '0' || char > '9') && char != '_' && char != '-' &&
			char != '.' {
			return fmt.Errorf("%q: name contains %q", name, char)
		}
	}

	return nil
}

func putU64(target []byte, value uint64) {
	for index := 0; index < 8; index++ {
		target[index] = byte(value >> (8 * index))
	}
}

// getU64 reads the same little-endian word putU64 writes.
func getU64(source []byte) uint64 {
	var value uint64
	for index := 7; index >= 0; index-- {
		value = value<<8 | uint64(source[index])
	}

	return value
}
