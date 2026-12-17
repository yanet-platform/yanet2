//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"errors"
	"math"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_FreeSlice_ExactLength verifies that the original byte count is
// credited once and that another mapping observes an empty descriptor.
func Test_FreeSlice_ExactLength(t *testing.T) {
	writer, reader := workerArena[[3]uint64](t)
	ctx := &writer.Context
	free := shmalloc.FreeSize(&writer.Allocator)
	items, ok := shmalloc.AllocArray[[3]uint64](ctx, 7)
	require.True(t, ok)
	writer.Slice.Ptr.Set(unsafe.SliceData(items))
	writer.Slice.Len = uint64(len(items))
	require.False(t, reader.Slice.Ptr.IsNil())
	sdk.FreeSlice(ctx, &writer.Slice)
	sdk.FreeSlice(ctx, &writer.Slice)
	require.True(t, reader.Slice.Ptr.IsNil())
	require.Zero(t, reader.Slice.Len)
	require.Equal(t, uint64(7*24), ctx.BfreeSize)
	require.Equal(t, uint64(1), ctx.BfreeCount)
	require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
}

// Test_BuildZeroedSlice_DirtyArena verifies that every value starts zeroed
// in a dirty arena, that another mapping finds the block from the
// descriptor, and that the charge is what the build takes.
func Test_BuildZeroedSlice_DirtyArena(t *testing.T) {
	writer, reader := workerArena[[3]uint64](t)
	ctx := &writer.Context
	free := shmalloc.FreeSize(&writer.Allocator)
	charge, err := sdk.ChargeSlice[[3]uint64](7)
	require.NoError(t, err)
	writer.Slice.Len = 3

	require.NoError(t, sdk.BuildZeroedSlice(ctx, &writer.Slice, 7))

	require.EqualValues(t, charge, free-shmalloc.FreeSize(&writer.Allocator))
	require.EqualValues(t, 7, reader.Slice.Len)
	values := unsafe.Slice(reader.Slice.Ptr.Get(), reader.Slice.Len)
	require.Equal(t, make([][3]uint64, 7), values)
	require.Equal(t, uint64(7*24), ctx.BallocSize)
	sdk.FreeSlice(ctx, &writer.Slice)
	require.True(t, reader.Slice.Ptr.IsNil())
	require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
}

// Test_BuildZeroedSlice_Limits verifies that only representable counts
// reach the empty arena, leaving the descriptor empty, and that their charge
// refuses what the build refuses.
func Test_BuildZeroedSlice_Limits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count uint64
		want  error
	}{
		{"no values", 0, nil},
		{"exact block", shmalloc.MaxSize / 8, shmalloc.ErrNoMemory},
		{"one value too many", shmalloc.MaxSize/8 + 1, sdk.ErrInvalidArgument},
		{"product would wrap", math.MaxUint64/8 + 1, sdk.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state owner[uint64]
			shmalloc.Init(&state.Allocator)
			shmalloc.ContextInit(&state.Context, "limits", &state.Allocator)
			state.Slice.Ptr.Set(new(uint64))
			state.Slice.Len = 1

			err := sdk.BuildZeroedSlice(&state.Context, &state.Slice, tc.count)

			require.ErrorIs(t, err, tc.want)
			require.True(t, state.Slice.Ptr.IsNil())
			require.Zero(t, state.Slice.Len)
			sdk.FreeSlice(&state.Context, &state.Slice)
			require.Zero(t, state.Context.BallocCount)
			charge, err := sdk.ChargeSlice[uint64](tc.count)
			if errors.Is(tc.want, sdk.ErrInvalidArgument) {
				require.ErrorIs(t, err, sdk.ErrInvalidArgument)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 8*tc.count, charge)
		})
	}
	var empty owner[struct{}]
	require.ErrorIs(t, sdk.BuildZeroedSlice(&empty.Context, &empty.Slice, 1), sdk.ErrInvalidArgument)
	_, err := sdk.ChargeSlice[struct{}](1)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
}
