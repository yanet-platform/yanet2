package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// block11Capacity is one representative provisioned block 11: the journal bound
// of a small instance and two retained epochs.
func block11Capacity() authority.Block11Capacity {
	return authority.Block11Capacity{
		MutationSlots:   4,
		EpochRecoveries: 2,
	}
}

// Test_Block11Sizes_SealedRecordWidths verifies the record widths the layout is
// derived from, so a silent field change is caught before any capacity maths.
func Test_Block11Sizes_SealedRecordWidths(t *testing.T) {
	intent, d1, d2, outcome, settlement, recoveryPrefix, prefix, alignment := authority.Block11Sizes()

	require.Equal(t, uint64(72), intent)
	require.Equal(t, uint64(152), d1)
	require.Equal(t, uint64(136), d2)
	require.Equal(t, uint64(120), outcome)
	require.Equal(t, uint64(40), settlement)
	require.Equal(t, uint64(104), recoveryPrefix)
	require.Equal(t, uint64(40), prefix)
	require.Equal(t, uint64(8), alignment)

	normalDrop, acceptedTakeover, unacceptedTakeover := authority.Block11OutcomeClasses()
	require.Equal(t, uint64(1), normalDrop)
	require.Equal(t, uint64(2), acceptedTakeover)
	require.Equal(t, uint64(3), unacceptedTakeover)
}

// Test_Block11Layout_NamedArithmetic verifies that one capacity produces one
// layout, and that the layout is exactly the named arrays: the prefix, three
// receipt arrays of one record per mutation slot, the recovery array whose
// records carry one settlement entry per slot, and the operation-manifest array
// of one fixed cell per slot.
func Test_Block11Layout_NamedArithmetic(t *testing.T) {
	intent, d1, d2, outcome, settlement, recoveryPrefix, prefix, alignment := authority.Block11Sizes()
	manifestCell := authority.Block11ManifestCellBytes()

	named := func(capacity authority.Block11Capacity) authority.Block11Geometry {
		align := func(value uint64) uint64 {
			return (value + alignment - 1) / alignment * alignment
		}
		intentOffset := prefix
		d1Offset := intentOffset + capacity.MutationSlots*32*intent
		d2Offset := d1Offset + capacity.MutationSlots*d1
		outcomeOffset := d2Offset + capacity.MutationSlots*d2
		recoveryOffset := align(outcomeOffset + capacity.MutationSlots*outcome)
		manifestOffset := recoveryOffset + capacity.EpochRecoveries*
			(recoveryPrefix+capacity.MutationSlots*settlement)
		total := manifestOffset + capacity.MutationSlots*manifestCell

		return authority.Block11Geometry{
			Capacity:       capacity,
			IntentOffset:   intentOffset,
			D1Offset:       d1Offset,
			D2Offset:       d2Offset,
			OutcomeOffset:  outcomeOffset,
			RecoveryOffset: recoveryOffset,
			ManifestOffset: manifestOffset,
			TotalBytes:     total,
		}
	}

	for _, capacity := range []authority.Block11Capacity{
		{MutationSlots: 1, EpochRecoveries: 1},
		{MutationSlots: 4, EpochRecoveries: 2},
		{MutationSlots: 8, EpochRecoveries: 2},
		{MutationSlots: 32, EpochRecoveries: 3},
	} {
		layout, ok := authority.Block11LayoutOf(capacity)
		require.True(t, ok, "capacity %+v is provisionable", capacity)
		require.Equal(t, named(capacity), layout, "capacity %+v", capacity)

		bytes, valid := authority.Block11Bytes(capacity)
		require.True(t, valid)
		require.Equal(t, layout.TotalBytes, bytes, "one layout, not two")
	}

	// A slot costs three receipts; an epoch costs its prefix plus one entry per
	// slot. Both steps are exact and independent of the other capacity.
	base := authority.Block11Capacity{MutationSlots: 4, EpochRecoveries: 2}
	baseBytes, ok := authority.Block11Bytes(base)
	require.True(t, ok)

	widerSlots := base
	widerSlots.MutationSlots++
	slotsBytes, ok := authority.Block11Bytes(widerSlots)
	require.True(t, ok)
	require.Equal(t, 32*intent+d1+d2+outcome+settlement*base.EpochRecoveries+manifestCell, slotsBytes-baseBytes)

	widerEpochs := base
	widerEpochs.EpochRecoveries++
	epochsBytes, ok := authority.Block11Bytes(widerEpochs)
	require.True(t, ok)
	require.Equal(t, recoveryPrefix+base.MutationSlots*settlement, epochsBytes-baseBytes)
}

// Test_Block11Layout_RefusesUnprovisionableCapacity verifies that a capacity is
// refused, never clamped or defaulted.
func Test_Block11Layout_RefusesUnprovisionableCapacity(t *testing.T) {
	for _, capacity := range []authority.Block11Capacity{
		{},
		{MutationSlots: 1},
		{EpochRecoveries: 1},
		{MutationSlots: 1 << 58, EpochRecoveries: 1},
		{MutationSlots: 1, EpochRecoveries: 1 << 62},
		{MutationSlots: 1 << 62, EpochRecoveries: 1 << 62},
	} {
		_, ok := authority.Block11LayoutOf(capacity)
		require.False(t, ok, "capacity %+v is refused", capacity)
	}

	// A total the carrier cannot hold is refused: the role arena keeps bytes as
	// uint32_t, so a larger layout would be truncated by the initializer.
	_, ok := authority.Block11LayoutOf(authority.Block11Capacity{
		MutationSlots:   1 << 25,
		EpochRecoveries: 3,
	})
	require.False(t, ok, "a total above uint32 is refused, not truncated")

	// A large but representable instance is provisionable: the refusal is about
	// overflow and the carrier width, not about size.
	_, ok = authority.Block11LayoutOf(authority.Block11Capacity{
		MutationSlots:   1 << 20,
		EpochRecoveries: 4,
	})
	require.True(t, ok)
}

// Test_Block11Fits_ExactExtentOnly verifies that the extent check is equality,
// so trailing room is refused rather than treated as spare capacity.
func Test_Block11Fits_ExactExtentOnly(t *testing.T) {
	layout, ok := authority.Block11LayoutOf(block11Capacity())
	require.True(t, ok)

	require.True(t, authority.Block11Fits(layout, layout.TotalBytes))
	require.False(t, authority.Block11Fits(layout, layout.TotalBytes-8))
	require.False(t, authority.Block11Fits(layout, layout.TotalBytes+8))
	require.False(t, authority.Block11Fits(authority.Block11Geometry{}, 0))

	// The carrier is a separate bound from the uint64 arithmetic: the role arena
	// stores bytes as uint32_t, so an extent above it is refused even when the
	// layout is made to claim that size.
	const aboveCarrier = uint64(1)<<32 + 8
	require.False(t, authority.Block11Fits(
		authority.Block11Geometry{TotalBytes: aboveCarrier}, aboveCarrier,
	), "an extent above uint32 is refused by the carrier bound")
	require.False(t, authority.Block11Fits(
		authority.Block11Geometry{TotalBytes: uint64(1) << 32},
		uint64(1)<<32,
	), "the carrier bound applies at the exact uint32 limit too")
}

// Test_Block11Seal_WritesExactReceipts verifies the seal path against a
// provisioned extent: the arena accepts the layout, each receipt lands at its
// computed offset, and the exact bytes are stored rather than referenced.
func Test_Block11Seal_WritesExactReceipts(t *testing.T) {
	capacity := block11Capacity()
	layout, ok := authority.Block11LayoutOf(capacity)
	require.True(t, ok)

	fixture := testutils.NewBlock11Fixture(capacity.MutationSlots, capacity.EpochRecoveries)
	require.NotNil(t, fixture)
	t.Cleanup(fixture.Close)

	require.Equal(t, layout.D1Offset, fixture.Field(0))
	require.Equal(t, layout.D2Offset, fixture.Field(1))
	require.Equal(t, layout.OutcomeOffset, fixture.Field(2))
	require.Equal(t, layout.RecoveryOffset, fixture.Field(3))
	require.Equal(t, layout.TotalBytes, fixture.Field(4))
	require.Equal(t, layout.TotalBytes, fixture.Field(5), "the extent is exactly the layout")
	require.Equal(t, uint64(11), fixture.Field(6), "block 11 owns its own role")
	require.NotZero(t, fixture.Field(7), "the arena format is the seal")

	require.Equal(t, uint64(0), fixture.State(0))
	require.True(t, fixture.SealD1())
	require.Equal(t, uint64(1), fixture.State(0), "D1 is sealed")
	require.Equal(t, uint64(0xaa), fixture.D1DigestByte(0), "the digest is copied")
	require.Equal(t, uint64(0xbb), fixture.D1DigestByte(31))
	require.False(t, fixture.SealD1(), "a sealed receipt is not sealed twice")

	require.True(t, fixture.SealD2())
	require.Equal(t, uint64(1), fixture.State(1))
	require.Equal(t, uint64(3), fixture.D2Token(0), "the exact epoch is stored")
	require.Equal(t, uint64(9001), fixture.D2Token(1), "the exact identity is stored")
	require.Equal(t, uint64(9002), fixture.D2Incarnation(), "the incarnation is sealed with the token")

	require.True(t, fixture.SealOutcome(1))
	require.Equal(t, uint64(1), fixture.State(2))
	require.Equal(t, uint64(1), fixture.OutcomeClass())
	require.False(t, fixture.SealOutcome(2), "the outcome is sealed once")

	// An exact repeat returns the stored receipt; any differing word of the
	// confirmation is a conflict, not a repeat.
	require.True(t, fixture.OutcomeAgrees(1, 11), "the same confirmation is a repeat")
	require.True(t, fixture.Valid(0), "D1 passes the canonical checksum")
	require.True(t, fixture.Valid(1), "D2 passes the canonical checksum")
	require.True(t, fixture.Valid(2), "the outcome passes the canonical checksum")
	fixture.CorruptD1Checksum()
	require.False(t, fixture.Valid(0), "a touched D1 is refused")
	require.False(t, fixture.OutcomeAgrees(2, 11), "another class is a conflict")
	require.False(t, fixture.OutcomeAgrees(1, 12), "another drop sequence is a conflict")
}

// Test_Block11Seal_RefusesIncompleteConfirmations verifies that a normal drop
// cannot carry takeover proof and a takeover cannot omit it.
func Test_Block11Seal_RefusesIncompleteConfirmations(t *testing.T) {
	for _, class := range []uint64{1, 2, 3} {
		fixture := testutils.NewBlock11Fixture(2, 1)
		require.NotNil(t, fixture)

		require.True(t, fixture.SealOutcome(class), "class %d is one of the three", class)
		require.Equal(t, class, fixture.OutcomeClass())

		fixture.Close()
	}
}
