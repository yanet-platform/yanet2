package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_instance.h"
#include "modules/l3b/dataplane/l3b_receipts.h"

// Resolve the two blocks of one closed-epoch walk from the attached pool.
//
// The block-11 extent, its absolute offset and its length, and the block-12
// journal bound all come from the same pool. The writer domain must accept its
// arena, must not be admitting and must stand at the closed epoch, and the whole
// slot range must fit in the block-12 extent before any header inside it is
// trusted.
static int owner_epoch_geometry(
	struct l3b_instance_owner *owner,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t receipts_block,
	uint64_t journal_block,
	uint64_t epoch,
	uint64_t *slots,
	uint64_t *receipts_offset,
	uint64_t *receipts_bytes
) {
	if (owner == NULL || profile == NULL || blocks == NULL || slots == NULL ||
	    receipts_offset == NULL || receipts_bytes == NULL || epoch == 0) {
		return 0;
	}
	struct l3b_instance_view *view = &owner->view;
	if (view->layout == NULL || view->authority == NULL) {
		return 0;
	}
	struct l3b_pool_view pool = l3b_instance_profile_attach_pool(
		view->layout, profile, blocks
	);
	if (pool.blocks == NULL || pool.count != profile->blocks ||
	    receipts_block >= pool.count || journal_block >= pool.count) {
		return 0;
	}
	const struct l3b_pool_block *receipts_extent =
		&pool.blocks[receipts_block];
	const struct l3b_pool_block *journal_extent = &pool.blocks[journal_block];
	if (receipts_extent->storage.bytes < sizeof(struct l3b_role_arena) ||
	    journal_extent->storage.bytes <
		    sizeof(struct l3b_role_arena) +
			    sizeof(struct l3b_writer_domain_v1)) {
		return 0;
	}
	const struct l3b_role_arena *receipts_arena = l3b_layout_resolve(
		view->layout, L3B_LAYOUT_POOLS, receipts_extent->storage.offset,
		(size_t)receipts_extent->storage.bytes, L3B_ROLE_ARENA_ALIGNMENT
	);
	const struct l3b_role_arena *journal_arena = l3b_layout_resolve(
		view->layout, L3B_LAYOUT_POOLS, journal_extent->storage.offset,
		(size_t)journal_extent->storage.bytes, L3B_ROLE_ARENA_ALIGNMENT
	);
	if (receipts_arena == NULL || journal_arena == NULL ||
	    receipts_arena->bytes != receipts_extent->storage.bytes ||
	    journal_arena->bytes > journal_extent->storage.bytes) {
		return 0;
	}
	const struct l3b_writer_domain_v1 *domain =
		l3b_writer_domain(journal_arena);
	// Closed means exactly zero. l3b_writer_admitted answers only "is it one",
	// so any other word would pass as closed and an unknown state would be read
	// as an ordinary one.
	if (domain == NULL ||
	    __atomic_load_n(&domain->record.state, __ATOMIC_SEQ_CST) != 0 ||
	    domain->epoch != epoch || domain->mutation_slots == 0) {
		return 0;
	}
	// The domain checks its layout against the arena header it wrote, which is a
	// claim, not the extent length. The slot range is bounded here by the extent
	// itself, before any slot is read.
	uint64_t slots_end;
	if (!l3b_block12_extent(
		    domain->mutation_offset, domain->mutation_slots,
		    L3B_MUTATION_SLOT_BYTES, &slots_end
	    ) ||
	    slots_end > journal_extent->storage.bytes ||
	    slots_end > journal_arena->bytes ||
	    domain->mutation_offset < sizeof(struct l3b_role_arena)) {
		return 0;
	}
	*slots = domain->mutation_slots;
	*receipts_offset = receipts_extent->storage.offset;
	*receipts_bytes = receipts_extent->storage.bytes;

	return 1;
}

// Build the closed-epoch input from one attached pool.
//
// Both walks and the admission check read the same geometry, so the two blocks,
// the slot count, the block-11 layout and the journal slots are resolved in one
// place. The caller owns the layout storage the input points at.
static int owner_epoch_input(
	struct l3b_instance_owner *owner,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t receipts_block,
	uint64_t journal_block,
	uint64_t epoch_recoveries,
	uint64_t epoch,
	struct l3b_epoch_classification_input *input,
	struct l3b_block11_layout *layout
) {
	if (input == NULL || layout == NULL) {
		return 0;
	}
	uint64_t slots, receipts_offset, receipts_bytes;
	if (!owner_epoch_geometry(
		    owner, profile, blocks, receipts_block, journal_block, epoch,
		    &slots, &receipts_offset, &receipts_bytes
	    )) {
		return 0;
	}
	struct l3b_instance_view *view = &owner->view;
	const struct l3b_pool_view pool = l3b_instance_profile_attach_pool(
		view->layout, profile, blocks
	);
	const struct l3b_pool_block *receipts_extent =
		&pool.blocks[receipts_block];
	const struct l3b_pool_block *journal_extent = &pool.blocks[journal_block];
	uint8_t *receipts = l3b_layout_resolve(
		view->layout, L3B_LAYOUT_POOLS, receipts_extent->storage.offset,
		(size_t)receipts_extent->storage.bytes, L3B_ROLE_ARENA_ALIGNMENT
	);
	const struct l3b_role_arena *journal_arena = l3b_layout_resolve(
		view->layout, L3B_LAYOUT_POOLS, journal_extent->storage.offset,
		(size_t)journal_extent->storage.bytes, L3B_ROLE_ARENA_ALIGNMENT
	);
	if (receipts == NULL || journal_arena == NULL) {
		return 0;
	}
	const struct l3b_writer_domain_v1 *domain =
		l3b_writer_domain(journal_arena);
	if (domain == NULL) {
		return 0;
	}
	struct l3b_block11_capacity receipts_capacity = {
		.mutation_slots = slots,
		.epoch_recoveries = epoch_recoveries,
	};
	if (!l3b_block11_layout(&receipts_capacity, layout) ||
	    layout->total_bytes != receipts_bytes) {
		return 0;
	}
	*input = (struct l3b_epoch_classification_input){
		.view = view,
		.profile = profile,
		.blocks = blocks,
		.block11 = receipts,
		.block11_location = receipts_offset,
		.block11_bytes = receipts_bytes,
		.block11_layout = layout,
		.slots = (const struct l3b_mutation_v1
				  *)((uint8_t *)journal_arena +
				     domain->mutation_offset),
		.slot_count = slots,
		.epoch = epoch,
		.domain_epoch = domain->epoch,
	};

	return 1;
}

// Classify every slot of the closed epoch over that geometry.
static int owner_epoch_classify(
	struct l3b_instance_owner *owner,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t receipts_block,
	uint64_t journal_block,
	uint64_t epoch_recoveries,
	uint64_t epoch,
	struct l3b_epoch_slot_classification *rows,
	uint64_t row_capacity,
	uint64_t *row_count,
	int *verdict
) {
	if (rows == NULL || row_count == NULL || verdict == NULL ||
	    row_capacity == 0) {
		return 0;
	}
	struct l3b_block11_layout layout;
	struct l3b_epoch_classification_input input;
	if (!owner_epoch_input(
		    owner, profile, blocks, receipts_block, journal_block,
		    epoch_recoveries, epoch, &input, &layout
	    ) ||
	    row_capacity < input.slot_count) {
		return 0;
	}
	*row_count = 0;
	*verdict = (int)l3b_epoch_classify_closed(
		&input, rows, row_capacity, row_count
	);

	return 1;
}

// Pre-check the root side of the closed epoch, before any drop is written.
static int owner_epoch_precheck(
	struct l3b_instance_owner *owner,
	const struct l3b_instance_profile *profile,
	const struct l3b_layout_extent *blocks,
	uint64_t receipts_block,
	uint64_t journal_block,
	uint64_t epoch_recoveries,
	uint64_t epoch,
	struct l3b_epoch_root_row *rows,
	uint64_t row_capacity,
	uint64_t *row_count,
	int *verdict
) {
	if (rows == NULL || row_count == NULL || verdict == NULL ||
	    row_capacity == 0) {
		return 0;
	}
	struct l3b_block11_layout layout;
	struct l3b_epoch_classification_input input;
	if (!owner_epoch_input(
		    owner, profile, blocks, receipts_block, journal_block,
		    epoch_recoveries, epoch, &input, &layout
	    ) ||
	    row_capacity < input.slot_count) {
		return 0;
	}
	*row_count = 0;
	*verdict = (int)l3b_epoch_precheck_closed(
		&input, rows, row_capacity, row_count
	);

	return 1;
}

// Confirm that the shared gate is closed at the exact epoch.
//
// l3b_instance_finish_close closes the gate unconditionally and returns false
// whenever an enrolled participant still holds it, which is the normal state
// after a crash, so its return value is not the confirmation. The confirmation is
// the gate state word itself.
//
// The v2 write domain is deliberately not touched here. Closing it is a write into
// block 12, and neither the attached geometry nor the epoch grants the right to
// make that write: the right would have to be proved from the domain's own
// owner_incarnation against an incarnation this owner holds, and this slice has no
// producer for either side. Touching it without that proof would close a domain
// this owner may not own.
//
// status 1 means closed at this epoch, 2 that the gate is not closed for it.
static int owner_admission_closed(
	struct l3b_instance_owner *owner, uint64_t epoch, int *status
) {
	if (owner == NULL || status == NULL || epoch == 0) {
		return 0;
	}
	struct l3b_instance_view *view = &owner->view;
	if (view->layout == NULL || view->authority == NULL) {
		return 0;
	}
	*status = l3b_gate_closed(&view->authority->gate, epoch) ? 1 : 2;

	return 1;
}
*/
import "C"

import (
	"errors"
	"math"
	"runtime"
)

// ClosedEpochVerdict mirrors l3b_epoch_closed_verdict.
type ClosedEpochVerdict uint64

const (
	ClosedEpochUndecided  ClosedEpochVerdict = 0
	ClosedEpochClassified ClosedEpochVerdict = 1
	ClosedEpochUnresolved ClosedEpochVerdict = 2
	ClosedEpochUnreadable ClosedEpochVerdict = 3
)

// ClosedSlotVerdict mirrors l3b_epoch_slot_verdict.
type ClosedSlotVerdict uint64

const (
	ClosedSlotUnavailable        ClosedSlotVerdict = 0
	ClosedSlotUnfinished         ClosedSlotVerdict = 1
	ClosedSlotPending            ClosedSlotVerdict = 2
	ClosedSlotNormal             ClosedSlotVerdict = 3
	ClosedSlotTakeoverAccepted   ClosedSlotVerdict = 4
	ClosedSlotTakeoverUnaccepted ClosedSlotVerdict = 5
)

// ClosedEpochSlot is one slot's classification inside a closed epoch.
type ClosedEpochSlot struct {
	Slot    uint64
	Verdict ClosedSlotVerdict
}

// ClosedEpochRootsVerdict mirrors l3b_epoch_roots_verdict.
type ClosedEpochRootsVerdict uint64

const (
	ClosedRootsUndecided  ClosedEpochRootsVerdict = 0
	ClosedRootsProved     ClosedEpochRootsVerdict = 1
	ClosedRootsUnresolved ClosedEpochRootsVerdict = 2
	ClosedRootsUnreadable ClosedEpochRootsVerdict = 3
)

// ClosedRootVerdict mirrors l3b_epoch_root_verdict.
type ClosedRootVerdict uint64

const (
	ClosedRootUnavailable ClosedRootVerdict = 0
	ClosedRootUnfinished  ClosedRootVerdict = 1
	ClosedRootMatched     ClosedRootVerdict = 2
	ClosedRootMismatch    ClosedRootVerdict = 3
)

// ClosedEpochRootRow is one slot's root verdict in the pre-drop stage.
type ClosedEpochRootRow struct {
	Slot    uint64
	Verdict ClosedRootVerdict
}

// CloseAdmissionForEpoch closes admission for the exact epoch and confirms the
// closure from the shared gate.
//
// FinishClose is called because it closes the gate, but its result is not the
// confirmation: it is false whenever an enrolled participant still holds the
// gate, which is exactly the state a crashed participant leaves behind and the
// state FinishFencedClose exists to clear. Reading that false as "admission did
// not close" would deadlock the recovery branch before the exit proof.
//
// The v2 write domain is not closed here. Closing it writes into block 12, and
// neither the attached geometry nor the epoch grants that right: the right would
// have to be proved from l3b_writer_domain_v1.owner_incarnation against an
// incarnation this owner holds, and this slice has no producer for either side.
// The pre-check stage refuses while the domain is not exactly closed, so an open
// or unknown domain stops the branch there instead of being cleared here.
func (m *InstanceOwner) CloseAdmissionForEpoch(epoch uint64) error {
	if m == nil || m.state == nil || m.state.file == nil {
		return errors.New("l3b admission closure is missing its owner")
	}
	if epoch == 0 {
		return errors.New("l3b admission closure needs an epoch")
	}
	// The gate closes here and stays closed even when the result is false.
	m.FinishClose(epoch)
	var status C.int
	ok := C.owner_admission_closed(&m.state.native, C.uint64_t(epoch), &status)
	if ok == 0 {
		return errors.New("l3b admission closure could not read the gate")
	}
	if uint64(status) != 1 {
		return errors.New("l3b admission is not closed for the exact epoch")
	}

	return nil
}

// PrecheckClosedEpoch proves the root side of the closed epoch before any drop
// is written.
//
// No slot of the epoch has an outcome receipt yet at this point, so this asks for
// what can be proved now: every slot reached a decided outcome at the single CAS,
// and no reservation cell was left open or partial. Which class the drop will
// carry, and whether a takeover is proved over the whole old composition, are
// questions of the stage that writes the drop and of the receipt check that
// follows it.
//
// It requires the same fenced close as the receipt stage: the epoch is closed, the
// old composition's exit is proved and its dead enrolment is cleared, and only
// then is the root read. The writer domain must also be exactly closed, so a
// domain that still admits or holds an unknown state stops the read instead of
// being read through.
func (m *InstanceOwner) PrecheckClosedEpoch(
	profile *InstanceProfile, receipts Block11Capacity, epoch uint64,
) (ClosedEpochRootsVerdict, []ClosedEpochRootRow, error) {
	if m == nil || m.state == nil || m.state.file == nil || profile == nil {
		return ClosedRootsUnreadable, nil, errors.New("l3b closed-epoch pre-check is missing its owner or profile")
	}
	if epoch == 0 || m.state.fencedEpoch != epoch {
		return ClosedRootsUnreadable, nil, errors.New("l3b closed-epoch pre-check requires a successful fenced close for the same epoch")
	}
	if receipts.MutationSlots == 0 {
		return ClosedRootsUnreadable, nil, errors.New("l3b closed-epoch pre-check needs a slot count")
	}
	if len(profile.blocks) <= PublisherV2WriterBlock {
		return ClosedRootsUnreadable, nil, errors.New("l3b profile does not carry the two blocks the walk reads")
	}
	var pins runtime.Pinner
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	var slots, receiptsOffset, receiptsBytes C.uint64_t
	ok := C.owner_epoch_geometry(
		&m.state.native,
		&profile.native,
		&profile.blocks[0],
		C.uint64_t(PublisherV2ReceiptBlock),
		C.uint64_t(PublisherV2WriterBlock),
		C.uint64_t(epoch),
		&slots,
		&receiptsOffset,
		&receiptsBytes,
	)
	if ok == 0 {
		return ClosedRootsUnreadable, nil, errors.New("l3b closed-epoch pre-check refused the attached layout")
	}
	if uint64(slots) != receipts.MutationSlots {
		return ClosedRootsUnreadable, nil, errors.New("l3b mapping carries another slot count than the caller passed")
	}
	if uint64(slots) > math.MaxInt {
		return ClosedRootsUnreadable, nil, errors.New("l3b slot count does not fit a row buffer")
	}
	expected, fits := Block11Bytes(receipts)
	if !fits || expected != uint64(receiptsBytes) {
		return ClosedRootsUnreadable, nil, errors.New("l3b block-11 count does not match the mapping extent")
	}
	rows := make([]C.struct_l3b_epoch_root_row, int(slots))
	var count C.uint64_t
	var verdict C.int
	ok = C.owner_epoch_precheck(
		&m.state.native,
		&profile.native,
		&profile.blocks[0],
		C.uint64_t(PublisherV2ReceiptBlock),
		C.uint64_t(PublisherV2WriterBlock),
		C.uint64_t(receipts.EpochRecoveries),
		C.uint64_t(epoch),
		&rows[0],
		C.uint64_t(len(rows)),
		&count,
		&verdict,
	)
	if ok == 0 {
		return ClosedRootsUnreadable, nil, errors.New("l3b closed-epoch pre-check refused the attached layout")
	}
	if uint64(count) > uint64(len(rows)) {
		return ClosedRootsUnreadable, nil, errors.New("l3b closed-epoch pre-check overran its row buffer")
	}
	out := make([]ClosedEpochRootRow, int(count))
	for index := range out {
		out[index] = ClosedEpochRootRow{
			Slot:    uint64(rows[index].slot),
			Verdict: ClosedRootVerdict(rows[index].verdict),
		}
	}

	return ClosedEpochRootsVerdict(verdict), out, nil
}

// ClassifyClosedEpoch classifies every slot of the closed epoch against the
// catalogue root.
//
// This is the closed branch of one owner: it demands a successful
// FinishFencedClose for the same epoch, so the pidfd proof of the old
// composition's exit is part of the path rather than of a comment, and it refuses
// to read the mapping after Close.
//
// Geometry comes from one attached pool: the block-11 extent and the block-12
// journal. The writer domain must accept its arena, must be exactly closed - the
// state word zero, not merely "not one" - and must stand at this epoch; the whole
// slot range must fit inside the block-12
// extent, and the block-11 layout rebuilt from the provisioned counts must equal
// the block-11 extent length. Rows are classifications, not settlement records.
func (m *InstanceOwner) ClassifyClosedEpoch(
	profile *InstanceProfile, receipts Block11Capacity, epoch uint64,
) (ClosedEpochVerdict, []ClosedEpochSlot, error) {
	if m == nil || m.state == nil || m.state.file == nil || profile == nil {
		return ClosedEpochUnreadable, nil, errors.New("l3b closed-epoch classification is missing its owner or profile")
	}
	if epoch == 0 || m.state.fencedEpoch != epoch {
		return ClosedEpochUnreadable, nil, errors.New("l3b closed-epoch classification requires a successful fenced close for the same epoch")
	}
	if receipts.MutationSlots == 0 {
		return ClosedEpochUnreadable, nil, errors.New("l3b closed-epoch classification needs a slot count")
	}
	if len(profile.blocks) <= PublisherV2WriterBlock {
		return ClosedEpochUnreadable, nil, errors.New("l3b profile does not carry the two blocks the walk reads")
	}
	var pins runtime.Pinner
	pins.Pin(&profile.native)
	pins.Pin(&profile.blocks[0])
	defer pins.Unpin()
	var slots, receiptsOffset, receiptsBytes C.uint64_t
	ok := C.owner_epoch_geometry(
		&m.state.native,
		&profile.native,
		&profile.blocks[0],
		C.uint64_t(PublisherV2ReceiptBlock),
		C.uint64_t(PublisherV2WriterBlock),
		C.uint64_t(epoch),
		&slots,
		&receiptsOffset,
		&receiptsBytes,
	)
	if ok == 0 {
		return ClosedEpochUnreadable, nil, errors.New("l3b closed-epoch classification refused the attached layout")
	}
	if uint64(slots) != receipts.MutationSlots {
		return ClosedEpochUnreadable, nil, errors.New("l3b mapping carries another slot count than the caller passed")
	}
	if uint64(slots) > math.MaxInt {
		return ClosedEpochUnreadable, nil, errors.New("l3b slot count does not fit a row buffer")
	}
	expected, fits := Block11Bytes(receipts)
	if !fits || expected != uint64(receiptsBytes) {
		return ClosedEpochUnreadable, nil, errors.New("l3b block-11 count does not match the mapping extent")
	}
	rows := make([]C.struct_l3b_epoch_slot_classification, int(slots))
	var count C.uint64_t
	var verdict C.int
	ok = C.owner_epoch_classify(
		&m.state.native,
		&profile.native,
		&profile.blocks[0],
		C.uint64_t(PublisherV2ReceiptBlock),
		C.uint64_t(PublisherV2WriterBlock),
		C.uint64_t(receipts.EpochRecoveries),
		C.uint64_t(epoch),
		&rows[0],
		C.uint64_t(len(rows)),
		&count,
		&verdict,
	)
	if ok == 0 {
		return ClosedEpochUnreadable, nil, errors.New("l3b closed-epoch classification refused the attached layout")
	}
	if uint64(count) > uint64(len(rows)) {
		return ClosedEpochUnreadable, nil, errors.New("l3b closed-epoch classification overran its row buffer")
	}
	out := make([]ClosedEpochSlot, int(count))
	for index := range out {
		out[index] = ClosedEpochSlot{
			Slot:    uint64(rows[index].slot),
			Verdict: ClosedSlotVerdict(rows[index].verdict),
		}
	}

	return ClosedEpochVerdict(verdict), out, nil
}
