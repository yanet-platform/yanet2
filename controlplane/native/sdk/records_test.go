//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// workerRecord is a component's record with both descriptors a record
// keeps: chunks and a slice.
type workerRecord struct {
	Values shm.Chunks[chunkElement]
	Keys   shm.Slice[uint64]
}

// recordShape is what every worker's record holds.
type recordShape struct {
	Values sdk.ChunkGeometry
	Keys   uint64
}

// buildRecords builds a record of the shape for each of two workers.
func buildRecords(ctx *layout.MemoryContext, field *shm.PerWorker[workerRecord], shape recordShape) error {
	return sdk.BuildPerWorker(ctx, field, 2, func(_ uint64, record *workerRecord) error {
		if err := sdk.BuildChunks(ctx, &record.Values, shape.Values); err != nil {
			return err
		}
		return sdk.BuildZeroedSlice(ctx, &record.Keys, shape.Keys)
	})
}

// releaseRecord frees what a worker's record owns.
func releaseRecord(ctx *layout.MemoryContext, record *workerRecord) {
	sdk.FreeSlice(ctx, &record.Keys)
	sdk.FreeChunks(ctx, &record.Values)
}

// Test_BuildPerWorker_Charge verifies that the free size drops by the charge
// of the slots and of every worker's record, and that the workers'
// descriptors name zeroed tables and blocks of their own in a dirty arena.
func Test_BuildPerWorker_Charge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape recordShape
		row   []int
	}{
		{"three chunks and a slice", recordShape{sdk.ChunkGeometry{Len: 8, ChunkLen: 3}, 5}, []int{384, 384, 256}},
		{"empty descriptors", recordShape{sdk.ChunkGeometry{ChunkLen: 3}, 0}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, reader := newArena[byte](t, 4*page)
			ctx := &writer.Context
			chunks, err := sdk.ChargeChunks[chunkElement](tc.shape.Values)
			require.NoError(t, err)
			keys, err := sdk.ChargeSlice[uint64](tc.shape.Keys)
			require.NoError(t, err)
			want, err := sdk.ChargePerWorker[workerRecord](2, chunks+keys)
			require.NoError(t, err)
			free := shmalloc.FreeSize(&writer.Allocator)

			var seen []uint64
			err = sdk.BuildPerWorker(ctx, &writer.Records, 2, func(worker uint64, record *workerRecord) error {
				seen = append(seen, worker)
				require.Equal(t, writer.Records.Slot(worker), record)
				require.True(t, record.Values.Table.IsNil())
				require.True(t, record.Keys.Ptr.IsNil())
				if err := sdk.BuildChunks(ctx, &record.Values, tc.shape.Values); err != nil {
					return err
				}
				return sdk.BuildZeroedSlice(ctx, &record.Keys, tc.shape.Keys)
			})

			require.NoError(t, err)
			require.Equal(t, []uint64{0, 1}, seen)
			require.EqualValues(t, want, free-shmalloc.FreeSize(&writer.Allocator))
			arena := uintptr(unsafe.Pointer(reader)) + page
			var occupied [4 * page]bool
			// claim marks the bytes of a table or a block, the latter zeroed.
			claim := func(data []byte, zeroed bool) {
				t.Helper()
				if len(data) == 0 {
					return
				}
				start := uintptr(unsafe.Pointer(&data[0])) - arena
				require.LessOrEqual(t, start+uintptr(len(data)), uintptr(len(occupied)))
				for pos := start; pos < start+uintptr(len(data)); pos++ {
					require.False(t, occupied[pos], "overlap at arena offset %d", pos)
					occupied[pos] = true
				}
				if zeroed {
					require.Equal(t, make([]byte, len(data)), data)
				}
			}
			for worker := range uint64(2) {
				record := reader.Records.Slot(worker)
				require.Equal(t, tc.shape.Values.Len, record.Values.Len)
				require.Equal(t, tc.shape.Keys, record.Keys.Len)
				if len(tc.row) != 0 {
					claim(unsafe.Slice((*byte)(unsafe.Pointer(record.Values.Table.Get())), 8*len(tc.row)), false)
				}
				for _, data := range chunkSpans(&record.Values, tc.row) {
					claim(data, true)
				}
				claim(unsafe.Slice((*byte)(unsafe.Pointer(record.Keys.Ptr.Get())), 8*record.Keys.Len), true)
			}

			sdk.FreePerWorker(ctx, &writer.Records, releaseRecord)
			require.True(t, reader.Records.Slots.IsNil())
			require.Zero(t, reader.Records.Workers)
			require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
			require.Equal(t, ctx.BallocCount, ctx.BfreeCount)
			require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
		})
	}
}

// Test_BuildPerWorker_Exhaustion verifies that a build failing at each of
// its eleven allocations fails as exhausted and that FreePerWorker then
// gives the allocator back every byte the partial build took.
func Test_BuildPerWorker_Exhaustion(t *testing.T) {
	writer, _ := newArena[byte](t, 4*page)
	ctx := &writer.Context
	shape := recordShape{sdk.ChunkGeometry{Len: 8, ChunkLen: 3}, 5}
	attempts := nativetest.FailEachAllocation(t, &writer.Allocator, func() error {
		err := buildRecords(ctx, &writer.Records, shape)
		sdk.FreePerWorker(ctx, &writer.Records, releaseRecord)
		require.True(t, writer.Records.Slots.IsNil())
		require.Zero(t, writer.Records.Workers)
		return err
	})
	require.Equal(t, 11, attempts)
	require.EqualValues(t, 4*page, shmalloc.FreeSize(&writer.Allocator))
	require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
}

// Test_BuildPerWorker_Empty verifies that no workers, no values and no
// slice give valid empty descriptors without any allocation, that their
// charges are zero, and that freeing them does nothing.
func Test_BuildPerWorker_Empty(t *testing.T) {
	var state owner[byte]
	shmalloc.Init(&state.Allocator)
	shmalloc.ContextInit(&state.Context, "empty", &state.Allocator)
	ctx := &state.Context
	state.Records.Workers = 3

	err := sdk.BuildPerWorker(ctx, &state.Records, 0, func(uint64, *workerRecord) error {
		t.Fatal("a record built for no worker")
		return nil
	})

	require.NoError(t, err)
	require.True(t, state.Records.Slots.IsNil())
	require.Zero(t, state.Records.Workers)
	sdk.FreePerWorker(ctx, &state.Records, func(*layout.MemoryContext, *workerRecord) {
		t.Fatal("a record released for no worker")
	})
	charge, err := sdk.ChargePerWorker[workerRecord](0, 1<<20)
	require.NoError(t, err)
	require.Zero(t, charge)

	require.NoError(t, sdk.BuildChunks(ctx, &state.Chunks, sdk.ChunkGeometry{ChunkLen: 3}))
	require.True(t, state.Chunks.Table.IsNil())
	require.Zero(t, state.Chunks.ChunkCount())
	sdk.FreeChunks(ctx, &state.Chunks)
	charge, err = sdk.ChargeChunks[byte](sdk.ChunkGeometry{ChunkLen: 3})
	require.NoError(t, err)
	require.Zero(t, charge)

	require.NoError(t, sdk.BuildZeroedSlice(ctx, &state.Slice, 0))
	require.True(t, state.Slice.Ptr.IsNil())
	sdk.FreeSlice(ctx, &state.Slice)
	charge, err = sdk.ChargeSlice[byte](0)
	require.NoError(t, err)
	require.Zero(t, charge)
	require.Zero(t, ctx.BallocCount)
	require.Zero(t, ctx.BfreeCount)
}

// Test_ChargePerWorker_Limits verifies that a slot block BuildZeroedSlots
// refuses and a sum past 64 bits are refused.
func Test_ChargePerWorker_Limits(t *testing.T) {
	_, err := sdk.ChargePerWorker[workerRecord](shmalloc.MaxSize/128+1, 0)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	_, err = sdk.ChargePerWorker[workerRecord](2, 1<<63)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	_, err = sdk.ChargePerWorker[workerRecord](1, 1<<64-1)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	charge, err := sdk.ChargePerWorker[workerRecord](shmalloc.MaxSize/128, 1)
	require.NoError(t, err)
	require.EqualValues(t, shmalloc.MaxSize+shmalloc.MaxSize/128, charge)
}
