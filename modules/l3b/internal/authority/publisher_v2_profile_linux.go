package authority

/*
#cgo CFLAGS: -I../../../../
#include "objects/l3b/api/l3b_guest_profile.h"
#include "objects/l3b/api/l3b_module_config_v2.h"
#include "objects/l3b/api/l3b_publisher_v2_local_profile.h"
#include "objects/l3b/api/l3b_publisher_v2_ready.h"
#include "objects/l3b/api/l3b_service_policy.h"
#include "objects/l3b/api/l3b_session_front_v2.h"
*/
import "C"

import "errors"

// PublisherV2Blocks is the block count the v2 profile identity requires.
//
// It is also the number of claims each participant owns: the identity refuses a
// profile where the two differ (instance_linux.go).
const PublisherV2Blocks = 14

// Block indices the v2 profile reserves for the sealed records.
const (
	PublisherV2ReceiptBlock   = 11
	PublisherV2WriterBlock    = 12
	PublisherV2ReadyBlock     = 7
	PublisherV2SnapshotBlockA = 0
	PublisherV2SnapshotBlockB = 13
)

// PublisherV2ControlplaneSlot is the participant block 12 is bound to.
//
// The writer domain is single-writer by contract, and the launch binds it to the
// control plane's slot: a dataplane participant of the same epoch is not the
// writer.
const PublisherV2ControlplaneSlot = C.L3B_GUEST_CONTROLPLANE_SLOT

// PublisherV2DataplaneSlot is the reader participant of the same cohort.
const PublisherV2DataplaneSlot = C.L3B_GUEST_DATAPLANE_SLOT

// PublisherV2Guards is the guard extent a composition needs.
//
// It is the dataplane's own expression: four control guards plus six per worker.
// The launch names the composition, so the extent is checked exactly rather than
// only for being nonzero.
func PublisherV2Guards(workers uint32) uint32 {
	return uint32(C.l3b_publisher_v2_guards(C.uint32_t(workers)))
}

// PublisherV2RosterBytes is the block-7 extent the protected composition needs.
//
// It is the same arithmetic the dataplane performs in
// l3b_publisher_v2_roster_bytes: a 48-byte roster header, a 24-byte row and an
// 8-byte launch-state cell per worker. cgo exposes the struct sizes, not the
// macro expression, so the sum is written here from the same parts.
func PublisherV2RosterBytes(workers uint32) uint64 {
	return uint64(C.sizeof_struct_l3b_publisher_v2_roster_header) +
		uint64(workers)*(uint64(C.sizeof_struct_l3b_publisher_v2_roster_row)+8)
}

// NewPublisherV2Profile builds the 14-block profile the v2 publisher runs on.
//
// Blocks 11 and 12 are sized from their canonical layouts, so the extent a
// caller provisions is the extent the dataplane resolves: block 11 holds the
// intent cells and the sealed receipts, block 12 the writer domain, the permit
// registry and the journal.
//
// Block 7 is sized from the protected worker composition, because the roster
// cannot fit in the guest bootstrap block even for one worker: its header and one
// row already exceed it. The composition is part of the launch envelope, so both
// participants derive the same extent.
//
// Blocks 2 through 6 hold one local mutation chain, not a production envelope.
//
// NewGuestProfile and the v1 launch path are untouched: this constructor is a
// separate entry and nothing registers it.
func NewPublisherV2Profile(
	instance uint64, participants, guards, workers uint32,
	receipts Block11Capacity, writer Block12Capacity,
) (*InstanceProfile, error) {
	if participants == 0 || guards == 0 {
		return nil, errors.New("publisher_v2 profile requires participants and guards")
	}
	if workers == 0 {
		return nil, errors.New("publisher_v2 profile requires a worker composition")
	}
	receiptBytes, ok := Block11Bytes(receipts)
	if !ok {
		return nil, errors.New("publisher_v2 profile refuses the block-11 capacity")
	}
	writerBytes, ok := Block12Bytes(writer)
	if !ok {
		return nil, errors.New("publisher_v2 profile refuses the block-12 capacity")
	}
	frontBytes := uint64(C.l3b_session_front_local_block_bytes(C.uint32_t(workers)))
	if frontBytes == 0 {
		return nil, errors.New("publisher_v2 profile refuses the session front capacity")
	}
	blocks := make([]uint64, PublisherV2Blocks)
	for index := range blocks {
		blocks[index] = uint64(C.L3B_GUEST_BLOCK_BYTES)
	}
	blocks[ServiceBlock] = uint64(C.L3B_V2_LOCAL_SERVICE_BYTES)
	blocks[VirtualServiceBlock] = uint64(C.L3B_V2_LOCAL_VS_BYTES)
	blocks[VirtualServicePayloadBlock] = uint64(C.L3B_V2_LOCAL_PAYLOAD_BYTES)
	blocks[C.L3B_MODULE_CONFIG_BLOCK] = uint64(C.L3B_MODULE_CONFIG_LOCAL_BLOCK_BYTES)
	blocks[C.L3B_SESSION_FRONT_BLOCK] = frontBytes
	// Both snapshot blocks carry the same bounded composition: an accepted
	// snapshot is the arena header, the 96-byte record header and its rows, so
	// an extent of the guest base is not enough to hold even an empty one.
	// The same arithmetic the dataplane performs, from the same sizes: cgo
	// exposes the struct sizes and the row bound, not the macro expression.
	snapshotBytes := uint64(C.sizeof_struct_l3b_role_arena) +
		uint64(C.sizeof_struct_l3b_accepted_snapshot_v1) +
		uint64(C.L3B_PUBLISHER_V2_SNAPSHOT_ROWS)*
			uint64(C.sizeof_struct_l3b_accepted_snapshot_row)
	if snapshotBytes < uint64(C.L3B_GUEST_BLOCK_BYTES) {
		snapshotBytes = uint64(C.L3B_GUEST_BLOCK_BYTES)
	}
	blocks[PublisherV2SnapshotBlockA] = snapshotBytes
	blocks[PublisherV2SnapshotBlockB] = snapshotBytes
	blocks[PublisherV2ReceiptBlock] = receiptBytes
	blocks[PublisherV2WriterBlock] = writerBytes
	// The exact roster bytes, the same expression the dataplane builds: a floor
	// here would silently differ from the C builder for some composition.
	blocks[PublisherV2ReadyBlock] = PublisherV2RosterBytes(workers)
	// Blocks 1 and 10 carry the Service policy pair. Each extent is one role arena
	// header plus the frozen maximum of one record of that role, because a policy
	// record is not the guest base: the pair would otherwise be claimed and could
	// never be written.
	policyPairBytes := uint64(C.L3B_SERVICE_POLICY_BLOCK_BYTES)
	blocks[ServicePolicyBlock] = policyPairBytes
	blocks[PolicyCountersBlock] = policyPairBytes

	return NewInstanceProfile(
		instance, participants, guards, PublisherV2Blocks, blocks,
	)
}
