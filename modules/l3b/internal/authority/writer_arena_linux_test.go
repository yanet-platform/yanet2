package authority_test

import (
	authority "github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// writerArena returns an initialized block-12 arena with the requested
// capacities.
func writerArena(t *testing.T, permits, slots uint64) *authority.WriterArena {
	t.Helper()
	bytes, err := testutils.WriterArenaBytes(permits, slots)
	require.NoError(t, err)
	arena, err := authority.NewWriterArena(bytes)
	require.NoError(t, err)
	t.Cleanup(arena.Close)
	require.NoError(t, arena.Init(17, 12, writerArenaFormat))
	require.NoError(t, arena.WriterDomainInit(3, 11, permits, slots))
	require.True(t, arena.Admit())

	return arena
}

// TestWriterArena_LayoutSize verifies that the computed sealed size is exact.
func TestWriterArena_LayoutSize(t *testing.T) {
	bytes, err := testutils.WriterArenaBytes(4, 2)
	require.NoError(t, err)
	_, err = testutils.WriterArenaBytes(1, math.MaxUint64)
	require.ErrorIs(t, err, testutils.ErrWriterArenaSize)

	tooSmall, err := authority.NewWriterArena(bytes - 1)
	require.NoError(t, err)
	t.Cleanup(tooSmall.Close)
	require.NoError(t, tooSmall.Init(17, 12, writerArenaFormat))
	require.ErrorIs(
		t,
		tooSmall.WriterDomainInit(3, 11, 4, 2),
		authority.ErrWriterArena,
	)

	exact, err := authority.NewWriterArena(bytes)
	require.NoError(t, err)
	t.Cleanup(exact.Close)
	require.NoError(t, exact.Init(17, 12, writerArenaFormat))
	require.NoError(t, exact.WriterDomainInit(3, 11, 4, 2))
	require.Equal(t, bytes, exact.AppendOffset())
}

const writerArenaFormat = 0x5752444d00000001

// TestWriterArena_Append verifies the append order: aligned offsets, no reuse
// and a refusal instead of an overlap when the arena is full.
func TestWriterArena_Append(t *testing.T) {
	arena, err := authority.NewWriterArena(256)
	require.NoError(t, err)
	t.Cleanup(arena.Close)
	require.NoError(t, arena.Init(17, 12, writerArenaFormat))

	first, err := arena.Append(32)
	require.NoError(t, err)
	require.Zero(t, first%8)

	second, err := arena.Append(24)
	require.NoError(t, err)
	require.Greater(t, second, first)
	require.Zero(t, second%8)

	// A record that does not fit is refused, and the cursor does not move.
	cursor := second
	_, err = arena.Append(arena.Bytes())
	require.ErrorIs(t, err, authority.ErrWriterArena)
	third, err := arena.Append(8)
	require.NoError(t, err)
	require.Greater(t, third, cursor)

	// Unaligned and empty records are refused outright.
	_, err = arena.Append(0)
	require.ErrorIs(t, err, authority.ErrWriterArena)
	_, err = arena.Append(12)
	require.ErrorIs(t, err, authority.ErrWriterArena)
}

// TestWriterArena_Domain verifies the provisioned capacities, the refusal to
// shrink them, and that a domain is only readable after it is sealed.
func TestWriterArena_Domain(t *testing.T) {
	arena := writerArena(t, 4, 2)
	require.Equal(t, uint64(4), arena.PermitCapacity())
	require.Equal(t, uint64(2), arena.MutationSlots())

	// No domain before initialization.
	blank, err := authority.NewWriterArena(4096)
	require.NoError(t, err)
	t.Cleanup(blank.Close)
	require.Zero(t, blank.PermitCapacity())
	require.ErrorIs(t, blank.WriterDomainInit(3, 11, 4, 2), authority.ErrWriterArena)

	// A second initialization of a live arena is refused, not a silent reset.
	require.ErrorIs(t, arena.WriterDomainInit(4, 12, 4, 2), authority.ErrWriterArena)

	// Capacities are provisioned, never clamped.
	testCases := []struct {
		name    string
		permits uint64
		slots   uint64
	}{
		{"zero permits", 0, 1},
		{"above the permit limit", 16385, 1},
		{"zero slots", 1, 0},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			arena, err := authority.NewWriterArena(4 << 21)
			require.NoError(t, err)
			t.Cleanup(arena.Close)
			require.NoError(t, arena.Init(17, 12, writerArenaFormat))
			require.ErrorIs(t,
				arena.WriterDomainInit(3, 11, tc.permits, tc.slots),
				authority.ErrWriterArena,
			)
		})
	}

	// The cap itself is accepted.
	atLimit, err := authority.NewWriterArena(4 << 21)
	require.NoError(t, err)
	t.Cleanup(atLimit.Close)
	require.NoError(t, atLimit.Init(17, 12, writerArenaFormat))
	require.NoError(t, atLimit.WriterDomainInit(3, 11, 16384, 1))
	require.Equal(t, uint64(16384), atLimit.PermitCapacity())
}

// TestWriterArena_Retire verifies that the retirement frontier only moves
// forward, lands on the append cursor and never reopens retired space.
func TestWriterArena_Retire(t *testing.T) {
	arena, err := authority.NewWriterArena(256)
	require.NoError(t, err)
	t.Cleanup(arena.Close)
	require.NoError(t, arena.Init(17, 12, writerArenaFormat))

	first, err := arena.Append(32)
	require.NoError(t, err)
	second, err := arena.Append(32)
	require.NoError(t, err)
	require.Greater(t, second, first)

	require.ErrorIs(t, arena.Retire(second), authority.ErrWriterArena,
		"a retirement must not cut a record in half")
	require.NoError(t, arena.Retire(arena.AppendOffset()))
	require.ErrorIs(t, arena.Retire(first), authority.ErrWriterArena,
		"the frontier must not move backwards")
	require.ErrorIs(t, arena.Retire(arena.AppendOffset()+8), authority.ErrWriterArena,
		"the frontier must not pass the append cursor")
	require.NoError(t, arena.Retire(arena.AppendOffset()),
		"a repeated retirement is a no-op")
}
