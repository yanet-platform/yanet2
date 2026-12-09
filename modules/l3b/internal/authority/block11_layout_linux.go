package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_receipts.h"

static unsigned long block11_intent_bytes(void) {
	return sizeof(struct l3b_journal_intent_v1);
}

static unsigned long block11_d1_bytes(void) {
	return sizeof(struct l3b_d1_receipt_v1);
}

static unsigned long block11_d2_bytes(void) {
	return sizeof(struct l3b_d2_receipt_v1);
}

static unsigned long block11_outcome_bytes(void) {
	return sizeof(struct l3b_outcome_receipt_v1);
}

static unsigned long block11_settlement_bytes(void) {
	return sizeof(struct l3b_epoch_settlement_v1);
}

static unsigned long block11_recovery_prefix_bytes(void) {
	return sizeof(struct l3b_epoch_recovery_v1);
}

static unsigned long block11_prefix_bytes(void) {
	return sizeof(struct l3b_role_arena);
}

static unsigned long block11_alignment(void) {
	return L3B_ROLE_ARENA_ALIGNMENT;
}

static unsigned long block11_manifest_cell_bytes(void) {
	return L3B_MANIFEST_CELL_BYTES;
}

static int block11_fits_total(
	unsigned long long total, unsigned long long extent
) {
	struct l3b_block11_layout layout = {0};
	layout.total_bytes = total;
	return l3b_block11_fits(&layout, extent);
}

static int block11_layout_field(
	const struct l3b_block11_capacity *capacity, int field,
	unsigned long long *value
) {
	// 0 d1 offset, 1 d2 offset, 2 outcome offset, 3 recovery offset,
	// 4 total, 5 intent offset, 6 manifest offset.
	struct l3b_block11_layout layout;
	if (!l3b_block11_layout(capacity, &layout)) {
		return 0;
	}
	switch (field) {
	case 0:
		*value = layout.d1_offset;
		break;
	case 1:
		*value = layout.d2_offset;
		break;
	case 2:
		*value = layout.outcome_offset;
		break;
	case 3:
		*value = layout.recovery_offset;
		break;
	case 4:
		*value = layout.total_bytes;
		break;
	case 5:
		*value = layout.intent_offset;
		break;
	case 6:
		*value = layout.manifest_offset;
		break;
	default:
		return 0;
	}

	return 1;
}
*/
import "C"

// Block11Capacity is the caller-supplied provisioning of block 11. Neither
// count has a default: the profile that provisions block 11 does not exist yet.
type Block11Capacity struct {
	MutationSlots   uint64
	EpochRecoveries uint64
}

// Block11Bytes returns the exact block-11 size, or false when the capacities
// are refused.
func Block11Bytes(capacity Block11Capacity) (uint64, bool) {
	native := C.struct_l3b_block11_capacity{
		mutation_slots:   C.uint64_t(capacity.MutationSlots),
		epoch_recoveries: C.uint64_t(capacity.EpochRecoveries),
	}
	geometry, ok := block11Geometry(&native)
	if !ok {
		return 0, false
	}

	return geometry.TotalBytes, true
}

// Block11Geometry is the block-11 geometry a provisioned instance reports.
type Block11Geometry struct {
	Capacity       Block11Capacity
	IntentOffset   uint64
	D1Offset       uint64
	D2Offset       uint64
	OutcomeOffset  uint64
	RecoveryOffset uint64
	// ManifestOffset is the in-block offset of the operation-manifest array:
	// one fixed cell per journal slot, at L3B_MANIFEST_CELL_BYTES each.
	ManifestOffset uint64
	TotalBytes     uint64
}

// Block11LayoutOf returns the canonical geometry of a capacity, or false when
// the capacities are refused. It is the same single layout Block11Bytes uses.
func Block11LayoutOf(capacity Block11Capacity) (Block11Geometry, bool) {
	native := C.struct_l3b_block11_capacity{
		mutation_slots:   C.uint64_t(capacity.MutationSlots),
		epoch_recoveries: C.uint64_t(capacity.EpochRecoveries),
	}

	return block11Geometry(&native)
}

func block11Geometry(native *C.struct_l3b_block11_capacity) (Block11Geometry, bool) {
	var fields [7]C.ulonglong
	for field := range fields {
		if C.block11_layout_field(native, C.int(field), &fields[field]) == 0 {
			return Block11Geometry{}, false
		}
	}

	return Block11Geometry{
		Capacity: Block11Capacity{
			MutationSlots:   uint64(native.mutation_slots),
			EpochRecoveries: uint64(native.epoch_recoveries),
		},
		IntentOffset:   uint64(fields[5]),
		D1Offset:       uint64(fields[0]),
		D2Offset:       uint64(fields[1]),
		OutcomeOffset:  uint64(fields[2]),
		RecoveryOffset: uint64(fields[3]),
		ManifestOffset: uint64(fields[6]),
		TotalBytes:     uint64(fields[4]),
	}, true
}

// Block11Fits reports whether a provisioned extent is exactly the computed
// layout. A larger extent is refused: block 11 has nothing to append behind the
// recovery record. The carrier bound (uint32 bytes) is the C rule, so the check
// is asked of C rather than restated here.
func Block11Fits(layout Block11Geometry, extentBytes uint64) bool {
	return C.block11_fits_total(
		C.ulonglong(layout.TotalBytes), C.ulonglong(extentBytes),
	) != 0
}

// Block11ManifestCellBytes is the fixed step of the operation-manifest array,
// one cell per journal slot.
func Block11ManifestCellBytes() uint64 {
	return uint64(C.block11_manifest_cell_bytes())
}

// Block11Sizes reports the sealed record sizes the layout is built from.
func Block11Sizes() (intent, d1, d2, outcome, settlement, recoveryPrefix, prefix, alignment uint64) {
	return uint64(C.block11_intent_bytes()),
		uint64(C.block11_d1_bytes()),
		uint64(C.block11_d2_bytes()),
		uint64(C.block11_outcome_bytes()),
		uint64(C.block11_settlement_bytes()),
		uint64(C.block11_recovery_prefix_bytes()),
		uint64(C.block11_prefix_bytes()),
		uint64(C.block11_alignment())
}

// Block11OutcomeClasses reports the three sealed outcome classes.
func Block11OutcomeClasses() (normalDrop, acceptedTakeover, unacceptedTakeover uint64) {
	return uint64(C.L3B_OUTCOME_NORMAL_DROP),
		uint64(C.L3B_OUTCOME_ACCEPTED_TAKEOVER),
		uint64(C.L3B_OUTCOME_UNACCEPTED_TAKEOVER)
}
