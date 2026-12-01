package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "objects/l3b/api/l3b_accepted_snapshot.h"

struct l3b_go_accepted_snapshot_read {
	enum l3b_root_acquire_result result;
	const struct l3b_accepted_snapshot_v1 *snapshot;
	struct l3b_allocation_ref ref;
	struct l3b_root_guard *guard;
	struct l3b_enrollment_slot *held;
	bool closed;
};

static const struct l3b_accepted_snapshot_row *
l3b_go_accepted_snapshot_rows(const struct l3b_accepted_snapshot_v1 *snapshot) {
	return snapshot->rows;
}

static struct l3b_go_accepted_snapshot_read
l3b_go_accepted_snapshot_acquire(
	const struct l3b_instance_view *view,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint32_t slot,
	uint64_t epoch,
	uint64_t incarnation
) {
	struct l3b_go_accepted_snapshot_read out = {0};
	if (view == NULL || view->layout == NULL || view->authority == NULL ||
	    profile == NULL || blocks == NULL ||
	    slot >= profile->layout.roster.bytes / sizeof(struct l3b_root_guard)) {
		out.result = L3B_ROOT_UNAVAILABLE;
		return out;
	}
	out.held = l3b_instance_enter(view, slot, epoch, incarnation);
	if (out.held == NULL) {
		out.closed = epoch != 0 && (epoch & L3B_GATE_CLOSED_BIT) == 0 &&
			__atomic_load_n(&view->authority->gate.state, __ATOMIC_SEQ_CST) ==
				(epoch | L3B_GATE_CLOSED_BIT);
		out.result = L3B_ROOT_UNAVAILABLE;
		return out;
	}
	out.guard = l3b_layout_resolve(
		view->layout,
		L3B_LAYOUT_ROSTER,
		profile->layout.roster.offset + slot * sizeof(*out.guard),
		sizeof(*out.guard),
		_Alignof(struct l3b_root_guard)
	);
	const struct l3b_accepted_snapshot_read read =
		l3b_accepted_snapshot_acquire_once(view, profile, blocks, out.guard);
	out.result = read.result;
	out.snapshot = read.snapshot;
	out.ref = read.ref;
	if (out.result != L3B_ROOT_ACQUIRED) {
		l3b_enrollment_leave(out.held);
		out.held = NULL;
		out.guard = NULL;
	}
	return out;
}
*/
import "C"

import (
	"errors"
	"runtime"
	"unsafe"
)

var ErrAcceptedSnapshotUnpublished = errors.New("l3b accepted snapshot root is unpublished")
var ErrAcceptedSnapshotClosed = errors.New("guarded l3b accepted snapshot read refused: epoch closed")

// AcceptedSnapshotRow is an immutable copied authority member.
type AcceptedSnapshotRow struct {
	Name           string
	Record         AllocationReference
	MemberRevision uint64
}

// AcceptedSnapshot is an immutable copy of one accepted authority root.
type AcceptedSnapshot struct {
	Reference              AllocationReference
	Predecessor            AllocationReference
	AcceptingOperation     uint64
	ServiceRevision        uint64
	VirtualServiceRevision uint64
	ModuleConfigRevision   uint64
	serviceRows            []AcceptedSnapshotRow
	virtualServiceRows     []AcceptedSnapshotRow
	moduleConfigRows       []AcceptedSnapshotRow
}

// ServiceRows returns a copy of the accepted service partition.
func (m AcceptedSnapshot) ServiceRows() []AcceptedSnapshotRow {
	return append([]AcceptedSnapshotRow(nil), m.serviceRows...)
}

// VirtualServiceRows returns a copy of the accepted virtual-service partition.
func (m AcceptedSnapshot) VirtualServiceRows() []AcceptedSnapshotRow {
	return append([]AcceptedSnapshotRow(nil), m.virtualServiceRows...)
}

// ModuleConfigRows returns a copy of the accepted module-config partition.
func (m AcceptedSnapshot) ModuleConfigRows() []AcceptedSnapshotRow {
	return append([]AcceptedSnapshotRow(nil), m.moduleConfigRows...)
}

// ReadAcceptedSnapshot copies one exact v2 authority root while its mapped
// guard remains held.
func (m *InstanceParticipant) ReadAcceptedSnapshot(slot uint32, epoch, incarnation uint64) (AcceptedSnapshot, error) {
	state := m.state
	if state == nil {
		return AcceptedSnapshot{}, errors.New("missing l3b participant")
	}
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.view.layout == nil || state.slot != nil {
		return AcceptedSnapshot{}, errors.New("l3b participant unavailable")
	}
	var pins runtime.Pinner
	pins.Pin(&state.view)
	pins.Pin(&state.profile.native)
	pins.Pin(&state.profile.blocks[0])
	defer pins.Unpin()
	read := C.l3b_go_accepted_snapshot_acquire(
		&state.view,
		&state.profile.native,
		&state.profile.blocks[0],
		C.uint32_t(slot),
		C.uint64_t(epoch),
		C.uint64_t(incarnation),
	)
	switch read.result {
	case C.L3B_ROOT_EMPTY:
		return AcceptedSnapshot{}, ErrAcceptedSnapshotUnpublished
	case C.L3B_ROOT_ACQUIRED:
		defer C.l3b_enrollment_leave(read.held)
		defer C.l3b_root_guard_release(read.guard)
		snapshot := read.snapshot
		serviceCount := int(snapshot.service_count)
		virtualServiceCount := int(snapshot.virtual_service_count)
		moduleConfigCount := int(snapshot.module_config_count)
		totalCount := serviceCount + virtualServiceCount + moduleConfigCount
		var rows []C.struct_l3b_accepted_snapshot_row
		if totalCount != 0 {
			rows = unsafe.Slice(
				C.l3b_go_accepted_snapshot_rows(snapshot),
				totalCount,
			)
		}
		copied := make([]AcceptedSnapshotRow, len(rows))
		for idx := range rows {
			nameBytes := unsafe.Slice((*byte)(unsafe.Pointer(&rows[idx].name.bytes[0])), int(rows[idx].name.length))
			copied[idx] = AcceptedSnapshotRow{
				Name: string(nameBytes),
				Record: AllocationReference{
					Location: uint64(rows[idx].record.location),
					Identity: uint64(rows[idx].record.identity),
				},
				MemberRevision: uint64(rows[idx].member_revision),
			}
		}
		return AcceptedSnapshot{
			Reference:              AllocationReference{Location: uint64(read.ref.location), Identity: uint64(read.ref.identity)},
			Predecessor:            AllocationReference{Location: uint64(snapshot.predecessor.location), Identity: uint64(snapshot.predecessor.identity)},
			AcceptingOperation:     uint64(snapshot.record.operation),
			ServiceRevision:        uint64(snapshot.service_revision),
			VirtualServiceRevision: uint64(snapshot.virtual_service_revision),
			ModuleConfigRevision:   uint64(snapshot.module_config_revision),
			serviceRows:            copied[:serviceCount],
			virtualServiceRows:     copied[serviceCount : serviceCount+virtualServiceCount],
			moduleConfigRows:       copied[serviceCount+virtualServiceCount:],
		}, nil
	default:
		if read.closed {
			return AcceptedSnapshot{}, ErrAcceptedSnapshotClosed
		}
		return AcceptedSnapshot{}, errors.New("guarded l3b accepted snapshot read refused")
	}
}
