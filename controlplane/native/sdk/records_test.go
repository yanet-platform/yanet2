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

// recordElement crosses a size class for an odd count.
type recordElement [96]byte

// workerRecord is a component's record of two runs of values, the
// descriptor a record keeps for each borrowed slice.
type workerRecord struct {
	Values shm.VSlice[recordElement]
	Keys   shm.VSlice[uint64]
}

// recordShape is how many values each run of every worker's record holds.
type recordShape struct {
	Values uint64
	Keys   uint64
}

// buildRecord builds a record of the shape from the build context of an owner
// whose dataplane maps no slices, so each run takes one block.
func buildRecord(build sdk.BuildContext, record *workerRecord, shape recordShape) error {
	if err := build.BuildZeroedVSlice(&record.Values, shape.Values); err != nil {
		return err
	}
	return build.BuildZeroedVSlice(&record.Keys, shape.Keys)
}

// releaseRecord frees what a worker's record owns.
func releaseRecord(ctx *layout.MemoryContext, record *workerRecord) {
	sdk.FreeVSlice(ctx, &record.Keys)
	sdk.FreeVSlice(ctx, &record.Values)
}

// vsliceBytes returns the extent table of a descriptor and each of its
// blocks, as bytes, none for an empty one.
func vsliceBytes[T any](field *shm.VSlice[T]) ([]byte, [][]byte) {
	extents := field.ExtentTable()
	if len(extents) == 0 {
		return nil, nil
	}
	table := unsafe.Slice((*byte)(unsafe.Pointer(&extents[0])), uintptr(len(extents))*unsafe.Sizeof(extents[0]))
	blocks := make([][]byte, len(extents))
	for idx := range extents {
		blocks[idx] = unsafe.Slice(extents[idx].Block.Get(), extents[idx].Bytes)
	}
	return table, blocks
}

// Test_BuildPerWorker_Charge verifies that the free size drops by the charge
// of the slots and of every worker's record, and that the workers'
// descriptors name zeroed blocks and tables of their own in a dirty arena.
func Test_BuildPerWorker_Charge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape recordShape
	}{
		{"two runs", recordShape{Values: 7, Keys: 5}},
		{"empty descriptors", recordShape{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, reader := newArena[byte](t, 4*page)
			ctx := &writer.Entity.MemoryContext
			values, err := sdk.ChargeVSlice[recordElement](tc.shape.Values, 0)
			require.NoError(t, err)
			keys, err := sdk.ChargeVSlice[uint64](tc.shape.Keys, 0)
			require.NoError(t, err)
			want, err := sdk.ChargePerWorker[workerRecord](2, values+keys)
			require.NoError(t, err)
			free := shmalloc.FreeSize(&writer.Allocator)

			var seen []uint64
			err = sdk.BuildPerWorker(ctx, &writer.Records, 2, func(worker uint64, record *workerRecord) error {
				seen = append(seen, worker)
				require.Equal(t, writer.Records.Slot(worker), record)
				require.True(t, record.Values.Extents.IsNil())
				require.True(t, record.Keys.Extents.IsNil())
				return buildRecord(sdk.ForEntity(&writer.Entity), record, tc.shape)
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
				require.Equal(t, tc.shape.Values, record.Values.ElemLen)
				require.Equal(t, tc.shape.Keys, record.Keys.ElemLen)
				valuesTable, valuesBlocks := vsliceBytes(&record.Values)
				keysTable, keysBlocks := vsliceBytes(&record.Keys)
				claim(valuesTable, false)
				claim(keysTable, false)
				for _, data := range append(valuesBlocks, keysBlocks...) {
					claim(data, true)
				}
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
// its nine allocations fails as exhausted and that FreePerWorker then gives
// the allocator back every byte the partial build took.
func Test_BuildPerWorker_Exhaustion(t *testing.T) {
	writer, _ := newArena[byte](t, 4*page)
	ctx := &writer.Entity.MemoryContext
	shape := recordShape{Values: 7, Keys: 5}
	attempts := nativetest.FailEachAllocation(t, &writer.Allocator, func() error {
		err := sdk.BuildPerWorker(ctx, &writer.Records, 2, func(_ uint64, record *workerRecord) error {
			return buildRecord(sdk.ForEntity(&writer.Entity), record, shape)
		})
		sdk.FreePerWorker(ctx, &writer.Records, releaseRecord)
		require.True(t, writer.Records.Slots.IsNil())
		require.Zero(t, writer.Records.Workers)
		return err
	})
	require.Equal(t, 9, attempts)
	require.EqualValues(t, 4*page, shmalloc.FreeSize(&writer.Allocator))
	require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
}

// Test_BuildPerWorker_Empty verifies that no workers give an empty field
// without any allocation, that its charge is zero, and that freeing it does
// nothing.
func Test_BuildPerWorker_Empty(t *testing.T) {
	var state owner[byte]
	shmalloc.Init(&state.Allocator)
	shmalloc.ContextInit(&state.Entity.MemoryContext, "empty", &state.Allocator)
	ctx := &state.Entity.MemoryContext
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
