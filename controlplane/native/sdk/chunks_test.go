//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"bytes"
	"errors"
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

// Test_LineBytes_WholeLines verifies that values take whole lines, that no
// values or no size take none, and that an overflow saturates.
func Test_LineBytes_WholeLines(t *testing.T) {
	require.Zero(t, sdk.LineBytes[[80]byte](0))
	require.EqualValues(t, 128, sdk.LineBytes[[80]byte](1))
	require.EqualValues(t, 256, sdk.LineBytes[[80]byte](3))
	require.EqualValues(t, 384, sdk.LineBytes[[80]byte](4))
	require.Zero(t, sdk.LineBytes[struct{}](5))
	require.EqualValues(t, uint64(math.MaxUint64), sdk.LineBytes[uint64](math.MaxUint64))
	require.EqualValues(t, uint64(math.MaxUint64), sdk.LineBytes[byte](math.MaxUint64))
}

// chunkElement crosses a size class between a three-element block and a
// two-element tail, and requires rounding for odd counts.
type chunkElement [96]byte

// workerArena gives two mappings of the same dirty storage and its owner,
// with an arena of one page.
func workerArena[T any](t *testing.T) (*owner[T], *owner[T]) {
	t.Helper()
	return newArena[T](t, page)
}

// newArena gives two mappings of the same dirty storage and its owner, with
// an arena of the given size, a power of two from a page.
func newArena[T any](t *testing.T, size uintptr) (*owner[T], *owner[T]) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "workers")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	require.NoError(t, file.Truncate(int64(page+size)))
	writer, arena := mapOwner[T](t, file, size)
	reader, _ := mapOwner[T](t, file, size)
	data := unsafe.Slice((*byte)(arena), size)
	for idx := range data {
		data[idx] = 0xa5
	}
	shmalloc.Init(&writer.Allocator)
	shmalloc.ContextInit(&writer.Context, "workers", &writer.Allocator)
	shmalloc.PutArena(&writer.Allocator, arena, size)
	return writer, reader
}

// chunkSpans returns each block of a descriptor, resolved from its own table
// entry in the mapping of the descriptor, given the bytes of every block.
func chunkSpans[T any](field *shm.Chunks[T], row []int) [][]byte {
	offsets := unsafe.Slice(field.Table.Get(), len(row))
	spans := make([][]byte, len(row))
	for idx, offset := range offsets {
		block := unsafe.Add(unsafe.Pointer(&offsets[idx]), offset)
		spans[idx] = unsafe.Slice((*byte)(block), row[idx])
	}
	return spans
}

// Test_BuildChunks_ExactRow verifies that each entry resolves from its own
// address in both mappings, including the final block, that every block is
// zeroed in a dirty arena, and that the charge is what the build takes.
func Test_BuildChunks_ExactRow(t *testing.T) {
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
			writer, reader := workerArena[chunkElement](t)
			ctx := &writer.Context
			free := shmalloc.FreeSize(&writer.Allocator)
			geometry := sdk.ChunkGeometry{Len: tc.length, ChunkLen: tc.width}
			charge, err := sdk.ChargeChunks[chunkElement](geometry)
			require.NoError(t, err)
			require.NoError(t, sdk.BuildChunks(ctx, &writer.Chunks, geometry))

			require.EqualValues(t, charge, free-shmalloc.FreeSize(&writer.Allocator))
			field := &reader.Chunks
			require.Equal(t, tc.length, field.Len)
			require.Equal(t, tc.width, field.ChunkLen)
			require.EqualValues(t, len(tc.row), field.ChunkCount())
			requested := 8 * len(tc.row)
			for idx, data := range chunkSpans(field, tc.row) {
				requested += len(data)
				require.Zero(t, uintptr(unsafe.Pointer(&data[0]))%128)
				require.Equal(t, make([]byte, len(data)), data)
				for pos := range data {
					data[pos] = byte(idx + 1)
				}
			}
			for idx, data := range chunkSpans(&writer.Chunks, tc.row) {
				require.Equal(t, bytes.Repeat([]byte{byte(idx + 1)}, len(data)), data)
			}
			require.EqualValues(t, requested, ctx.BallocSize)
			require.EqualValues(t, len(tc.row)+1, ctx.BallocCount)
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

// Test_BuildChunks_Rollback verifies that all four refusal points leave the
// descriptor empty and preserve an already constructed sibling.
func Test_BuildChunks_Rollback(t *testing.T) {
	writer, _ := workerArena[chunkElement](t)
	ctx := &writer.Context
	seed := chunkElement{0: 42}
	require.NoError(t, sdk.BuildSlots(ctx, &writer.Field, 1, seed))
	attempts := nativetest.FailEachAllocation(t, &writer.Allocator, func() error {
		err := sdk.BuildChunks(ctx, &writer.Chunks, sdk.ChunkGeometry{Len: 8, ChunkLen: 3})
		if err == nil {
			sdk.FreeChunks(ctx, &writer.Chunks)
		}
		require.True(t, writer.Chunks.Table.IsNil())
		require.Zero(t, writer.Chunks.Len)
		require.Zero(t, writer.Chunks.ChunkLen)
		require.Equal(t, seed, *writer.Field.Slots.Get())
		require.EqualValues(t, 1, ctx.BallocCount-ctx.BfreeCount)
		require.EqualValues(t, 128, ctx.BallocSize-ctx.BfreeSize)
		return err
	})
	require.Equal(t, 4, attempts)
	sdk.FreeSlots(ctx, &writer.Field)
	require.EqualValues(t, page, shmalloc.FreeSize(&writer.Allocator))
}

// Test_BuildChunks_Limits verifies that only representable geometries reach
// the empty arena, even if the single tail would fit by itself, and that
// their charge refuses what the build refuses.
func Test_BuildChunks_Limits(t *testing.T) {
	const entries = uint64(shmalloc.MaxSize / shm.PtrSize)
	for _, tc := range []struct {
		name          string
		length, width uint64
		want          error
	}{
		{"no elements", 0, 0, nil},
		{"no elements of a width", 0, 3, nil},
		{"zero width", 1, 0, sdk.ErrInvalidArgument},
		{"exact full block", 1, shmalloc.MaxSize, shmalloc.ErrNoMemory},
		{"oversized full block", 1, shmalloc.MaxSize + 1, sdk.ErrInvalidArgument},
		{"exact table", entries * 2, 2, shmalloc.ErrNoMemory},
		{"one extra entry", entries*2 + 1, 2, sdk.ErrInvalidArgument},
		{"ceiling addition would wrap", math.MaxUint64, 3, sdk.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state owner[byte]
			shmalloc.Init(&state.Allocator)
			shmalloc.ContextInit(&state.Context, "limits", &state.Allocator)
			state.Chunks.Table.Set(new(int64))
			state.Chunks.Len = 7
			geometry := sdk.ChunkGeometry{Len: tc.length, ChunkLen: tc.width}
			err := sdk.BuildChunks(&state.Context, &state.Chunks, geometry)
			require.ErrorIs(t, err, tc.want)
			require.True(t, state.Chunks.Table.IsNil())
			require.Zero(t, state.Chunks.Len)
			require.Zero(t, state.Chunks.ChunkLen)
			sdk.FreeChunks(&state.Context, &state.Chunks)
			require.Zero(t, state.Context.BallocCount)

			charge, err := sdk.ChargeChunks[byte](geometry)
			if errors.Is(tc.want, sdk.ErrInvalidArgument) {
				require.ErrorIs(t, err, sdk.ErrInvalidArgument)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.length != 0, charge != 0)
		})
	}
	var empty owner[struct{}]
	err := sdk.BuildChunks(&empty.Context, &empty.Chunks, sdk.ChunkGeometry{Len: 1, ChunkLen: 1})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	_, err = sdk.ChargeChunks[struct{}](sdk.ChunkGeometry{Len: 1, ChunkLen: 1})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
}
