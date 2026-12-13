//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"bytes"
	"math"
	"os"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_ChunkLen_ByteBudget verifies that line rounding and the allocator
// ceiling apply before choosing an optional power-of-two width.
func Test_ChunkLen_ByteBudget(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		limit, dense, binary uint64
	}{
		{"less than one line", 127, 0, 0},
		{"one complete line", 128, 1, 1},
		{"partial line cannot hold a third value", 255, 1, 1},
		{"three values in two lines", 256, 3, 2},
		{"three lines even if the allocator charges four", 384, 4, 4},
		{"two mebibytes", 2 << 20, 26214, 16384},
		{"above the allocator ceiling", math.MaxUint64, 838860, 524288},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.dense, sdk.MaxChunkLen[[80]byte](tc.limit))
			require.Equal(t, tc.binary, sdk.Pow2ChunkLen[[80]byte](tc.limit))
		})
	}
	require.Zero(t, sdk.MaxChunkLen[struct{}](shmalloc.MaxSize))
	require.Zero(t, sdk.Pow2ChunkLen[[129]byte](128))
}

// chunkElement crosses a size class between a three-element block and a
// two-element tail, and requires rounding for odd counts.
type chunkElement [96]byte

// chunkArena gives two mappings of the same dirty storage and its owner.
func chunkArena(t *testing.T) (*owner[chunkElement], *owner[chunkElement]) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "chunks")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	require.NoError(t, file.Truncate(2*page))
	writer, arena := mapOwner[chunkElement](t, file)
	reader, _ := mapOwner[chunkElement](t, file)
	data := unsafe.Slice((*byte)(arena), page)
	for idx := range data {
		data[idx] = 0xa5
	}
	shmalloc.Init(&writer.Allocator)
	shmalloc.ContextInit(&writer.Context, "chunks", &writer.Allocator)
	shmalloc.PutArena(&writer.Allocator, arena, page)
	return writer, reader
}

// Test_BuildZeroedChunks_ExactRows verifies that each entry resolves from
// its own address in both mappings, including each worker's final block.
func Test_BuildZeroedChunks_ExactRows(t *testing.T) {
	for _, tc := range []struct {
		name          string
		length, width uint64
		row           []int
	}{
		{"only a short block", 3, 8, []int{384}},
		{"exact division", 8, 4, []int{384, 384}},
		{"binary width with remainder", 11, 4, []int{384, 384, 384}},
		{"nonbinary width with smaller tail", 8, 3, []int{384, 384, 256}},
		{"one trailing value", 9, 4, []int{384, 384, 128}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, reader := chunkArena(t)
			ctx := &writer.Context
			const workers = 2
			free := shmalloc.FreeSize(&writer.Allocator)
			geometry := sdk.ChunkGeometry{Len: tc.length, ChunkLen: tc.width}
			require.NoError(t, sdk.BuildZeroedChunks(ctx, &writer.Chunks, workers, geometry))

			field := &reader.Chunks
			require.EqualValues(t, workers, field.Workers)
			require.Equal(t, tc.length, field.Len)
			require.Equal(t, tc.width, field.ChunkLen)
			require.EqualValues(t, len(tc.row), field.ChunkCount())
			count := workers * len(tc.row)
			offsets := unsafe.Slice(field.Table.Get(), count)
			other := unsafe.Slice(writer.Chunks.Table.Get(), count)
			requested := 8 * count
			for idx, offset := range offsets {
				size := tc.row[idx%len(tc.row)]
				requested += size
				block := unsafe.Add(unsafe.Pointer(&offsets[idx]), offset)
				require.Zero(t, uintptr(block)%128)
				data := unsafe.Slice((*byte)(block), size)
				require.Equal(t, make([]byte, size), data)
				for pos := range data {
					data[pos] = byte(idx + 1)
				}
			}
			for idx, offset := range other {
				block := unsafe.Add(unsafe.Pointer(&other[idx]), offset)
				size := tc.row[idx%len(tc.row)]
				require.Equal(t, bytes.Repeat([]byte{byte(idx + 1)}, size), unsafe.Slice((*byte)(block), size))
			}
			require.EqualValues(t, requested, ctx.BallocSize)
			require.EqualValues(t, count+1, ctx.BallocCount)
			sdk.FreeChunks(ctx, &writer.Chunks)
			sdk.FreeChunks(ctx, &writer.Chunks)
			require.Zero(t, field.ChunkCount())
			require.True(t, field.Table.IsNil())
			require.Equal(t, ctx.BallocCount, ctx.BfreeCount)
			require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
			require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
		})
	}
}

// Test_BuildZeroedChunks_Rollback verifies that all seven refusal points
// leave the field empty and preserve an already constructed sibling.
func Test_BuildZeroedChunks_Rollback(t *testing.T) {
	writer, _ := chunkArena(t)
	ctx := &writer.Context
	seed := chunkElement{0: 42}
	require.NoError(t, sdk.BuildSlots(ctx, &writer.Field, 1, seed))
	attempts := nativetest.FailEachAllocation(t, &writer.Allocator, func() error {
		err := sdk.BuildZeroedChunks(ctx, &writer.Chunks, 2, sdk.ChunkGeometry{Len: 8, ChunkLen: 3})
		if err == nil {
			sdk.FreeChunks(ctx, &writer.Chunks)
		}
		require.True(t, writer.Chunks.Table.IsNil())
		require.Zero(t, writer.Chunks.Workers)
		require.Zero(t, writer.Chunks.Len)
		require.Zero(t, writer.Chunks.ChunkLen)
		require.Equal(t, seed, *writer.Field.Slots.Get())
		require.EqualValues(t, 1, ctx.BallocCount-ctx.BfreeCount)
		require.EqualValues(t, 128, ctx.BallocSize-ctx.BfreeSize)
		return err
	})
	require.Equal(t, 7, attempts)
	sdk.FreeSlots(ctx, &writer.Field)
	require.EqualValues(t, page, shmalloc.FreeSize(&writer.Allocator))
}

// Test_BuildZeroedChunks_Limits verifies that only representable requests
// reach the empty arena, even if the single tail would fit by itself.
func Test_BuildZeroedChunks_Limits(t *testing.T) {
	const entries = uint64(shmalloc.MaxSize / shm.PtrSize)
	for _, tc := range []struct {
		name                   string
		workers, length, width uint64
		want                   error
	}{
		{"no workers", 0, 1, 0, nil},
		{"no elements", 3, 0, 0, nil},
		{"zero width", 1, 1, 0, sdk.ErrInvalidArgument},
		{"exact full block", 1, 1, shmalloc.MaxSize, shmalloc.ErrNoMemory},
		{"oversized full block", 1, 1, shmalloc.MaxSize + 1, sdk.ErrInvalidArgument},
		{"exact table", 2, entries - 1, 2, shmalloc.ErrNoMemory},
		{"one extra entry", 1, entries*2 + 1, 2, sdk.ErrInvalidArgument},
		{"ceiling addition would wrap", 1, math.MaxUint64, 3, sdk.ErrInvalidArgument},
		{"worker product would wrap", 1 << 63, 2, 1, sdk.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state owner[byte]
			shmalloc.Init(&state.Allocator)
			shmalloc.ContextInit(&state.Context, "limits", &state.Allocator)
			state.Chunks.Table.Set(new(int64))
			geometry := sdk.ChunkGeometry{Len: tc.length, ChunkLen: tc.width}
			err := sdk.BuildZeroedChunks(&state.Context, &state.Chunks, tc.workers, geometry)
			require.ErrorIs(t, err, tc.want)
			if err == nil {
				require.Equal(t, tc.workers, state.Chunks.Workers)
			}
			require.True(t, state.Chunks.Table.IsNil())
			require.Zero(t, state.Chunks.Len)
			require.Zero(t, state.Chunks.ChunkLen)
			sdk.FreeChunks(&state.Context, &state.Chunks)
			require.Zero(t, state.Context.BallocCount)
		})
	}
	var empty owner[struct{}]
	err := sdk.BuildZeroedChunks(&empty.Context, &empty.Chunks, 1, sdk.ChunkGeometry{Len: 1, ChunkLen: 1})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
}
