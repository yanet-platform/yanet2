//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// paddedElement has padding that a typed zero need not clear.
type paddedElement struct {
	Tag   uint8
	Value uint64
}

// Test_BuildZeroedSlice_DirtyArena verifies that every byte of the block
// starts zeroed in a dirty arena, that another mapping reads what is written
// to the returned elements, and that a free returns the whole block.
func Test_BuildZeroedSlice_DirtyArena(t *testing.T) {
	writer, reader := workerArena[paddedElement](t)
	ctx := &writer.Entity.MemoryContext
	free := shmalloc.FreeSize(&writer.Allocator)
	writer.Slice.Len = 3

	elements, err := sdk.ForEntity(&writer.Entity).BuildZeroedSlice(&writer.Slice, 7)

	require.NoError(t, err)
	require.Len(t, elements, 7)
	require.EqualValues(t, 7, reader.Slice.Len)
	block := unsafe.Slice((*byte)(unsafe.Pointer(reader.Slice.Ptr.Get())), 7*16)
	require.Equal(t, make([]byte, 7*16), block)
	elements[6].Value = 42
	require.EqualValues(t, 42, unsafe.Slice(reader.Slice.Ptr.Get(), 7)[6].Value)
	require.Equal(t, uint64(7*16), ctx.BallocSize)
	sdk.FreeSlice(ctx, &writer.Slice)
	require.Equal(t, uint64(7*16), ctx.BfreeSize)
	require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
}

// Test_BuildZeroedSlice_Limits verifies which counts reach an arena without
// free blocks, and that a build without elements leaves the descriptor empty.
func Test_BuildZeroedSlice_Limits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count uint64
		want  []error
	}{
		{name: "no elements", count: 0},
		{name: "exactly one block", count: shmalloc.MaxSize / 8, want: []error{shmalloc.ErrNoMemory}},
		{
			name:  "one element past a block",
			count: shmalloc.MaxSize/8 + 1,
			want:  []error{sdk.ErrInvalidArgument, cpconfig.ErrInvalidInput},
		},
		{
			name:  "byte length wraps",
			count: math.MaxUint64/8 + 1,
			want:  []error{sdk.ErrInvalidArgument, cpconfig.ErrInvalidInput},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state owner[uint64]
			shmalloc.Init(&state.Allocator)
			shmalloc.ContextInit(&state.Entity.MemoryContext, "limits", &state.Allocator)
			state.Slice.Ptr.Set(new(uint64))
			state.Slice.Len = 1

			elements, err := sdk.ForEntity(&state.Entity).BuildZeroedSlice(&state.Slice, tc.count)

			if len(tc.want) == 0 {
				require.NoError(t, err)
			}
			for _, want := range tc.want {
				require.ErrorIs(t, err, want)
			}
			require.Empty(t, elements)
			require.True(t, state.Slice.Ptr.IsNil())
			require.Zero(t, state.Slice.Len)
			require.Zero(t, state.Entity.MemoryContext.BallocCount)
		})
	}
}

// Test_BuildZeroedSlice_InvalidArgument verifies that elements without a size
// are refused, that a zero build context is even for no elements, and that
// either leaves the descriptor empty.
func Test_BuildZeroedSlice_InvalidArgument(t *testing.T) {
	var state owner[struct{}]
	for _, tc := range []struct {
		name  string
		build sdk.BuildContext
		count uint64
	}{
		{"elements without a size", sdk.ForEntity(&state.Entity), 1},
		{"zero build context", sdk.BuildContext{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state.Slice.Len = 7

			_, err := tc.build.BuildZeroedSlice(&state.Slice, tc.count)

			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			require.Zero(t, state.Slice.Len)
		})
	}
}

// Test_FreeSlice_ExactLength verifies that the original byte count is
// credited once and that another mapping observes an empty descriptor.
func Test_FreeSlice_ExactLength(t *testing.T) {
	writer, reader := workerArena[[3]uint64](t)
	ctx := &writer.Entity.MemoryContext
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
