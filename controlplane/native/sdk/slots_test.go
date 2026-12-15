//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"math"
	"os"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// The first page holds the owner. The second is one aligned allocator block.
const page = 4096

type owner[T any] struct {
	Allocator layout.BlockAllocator
	Context   layout.MemoryContext
	Field     shm.PerWorker[T]
	Chunks    shm.PerWorkerChunks[T]
	Regions   [2]shm.PerWorkerSlice[T]
	Slice     shm.Slice[T]
}

// mapOwner returns the owner and the start of its arena in a fresh mapping.
func mapOwner[T any](t *testing.T, file *os.File) (*owner[T], unsafe.Pointer) {
	t.Helper()
	require.LessOrEqual(t, unsafe.Sizeof(owner[T]{}), uintptr(page))
	mapping, err := helperproto.MapStorage(file, 2*page, page)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mapping.Close()) })
	return (*owner[T])(unsafe.Pointer(&mapping.Bytes[0])), unsafe.Pointer(&mapping.Bytes[page])
}

// checkSlots reads the dirty block at independently specified Rust offsets
// through another mapping, then writes a distinct marker to every slot.
func checkSlots[T any](t *testing.T, workers uint64, stride uintptr, seed T) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "slots")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	require.NoError(t, file.Truncate(2*page))
	writer, arena := mapOwner[T](t, file)
	reader, other := mapOwner[T](t, file)
	allocator, ctx := &writer.Allocator, &writer.Context
	shmalloc.Init(allocator)
	shmalloc.ContextInit(ctx, "slots", allocator)
	shmalloc.PutArena(allocator, arena, page)
	size := uintptr(workers) * stride
	block := shmalloc.Alloc(allocator, size)
	require.NotNil(t, block)
	data := unsafe.Slice((*byte)(block), size)
	for idx := range data {
		data[idx] = 0xa5
	}
	shmalloc.Free(allocator, block, size)
	free := shmalloc.FreeSize(allocator)

	err = sdk.BuildSlots(ctx, &writer.Field, workers, seed)

	require.NoError(t, err)
	require.Equal(t, uint64(1), ctx.BallocCount)
	require.Equal(t, uint64(size), ctx.BallocSize)
	require.Equal(t, workers, reader.Field.Workers)
	require.Equal(t, block, unsafe.Pointer(writer.Field.Slots.Get()))
	require.Zero(t, uintptr(block)%128)
	start := unsafe.Pointer(reader.Field.Slots.Get())
	require.Equal(t, unsafe.Add(other, uintptr(block)-uintptr(arena)), start)
	for worker := range workers {
		slot := unsafe.Add(start, uintptr(worker)*stride)
		require.Equal(t, seed, *(*T)(slot), "worker %d", worker)
		*(*byte)(slot) = byte(worker + 1)
	}
	for worker := range workers {
		require.Equal(t, byte(worker+1), data[uintptr(worker)*stride])
	}

	sdk.FreeSlots(ctx, &writer.Field)

	require.True(t, reader.Field.Slots.IsNil())
	require.Zero(t, reader.Field.Workers)
	require.Equal(t, free, shmalloc.FreeSize(allocator))
	require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
	require.Equal(t, ctx.BallocCount, ctx.BfreeCount)
	reused := shmalloc.Alloc(allocator, size)
	require.Equal(t, block, reused)
	shmalloc.Free(allocator, reused, size)
}

// Test_BuildSlots_RecycledBlock verifies that each worker gets the full seed
// at its own line boundary, including the last worker of a partial block.
func Test_BuildSlots_RecycledBlock(t *testing.T) {
	t.Run("one small slot", func(t *testing.T) { checkSlots(t, 1, 128, uint64(71)) })
	t.Run("one line per worker", func(t *testing.T) { checkSlots(t, 3, 128, [128]byte{0: 7, 127: 9}) })
	t.Run("zero across two lines", func(t *testing.T) { checkSlots(t, 3, 256, [129]byte{}) })
	t.Run("three lines per worker", func(t *testing.T) { checkSlots(t, 3, 384, [257]byte{0: 7, 256: 9}) })
}

// Test_BuildZeroedSlots_RecycledBlock verifies that no bytes survive reuse,
// including padding in the payload and after the last worker's value.
func Test_BuildZeroedSlots_RecycledBlock(t *testing.T) {
	type padded struct {
		Tag   uint8
		Value uint64
	}
	t.Run("partial line", func(t *testing.T) { checkZeroedSlots[padded](t, 128) })
	t.Run("partial second line", func(t *testing.T) { checkZeroedSlots[[129]byte](t, 256) })
}

// checkZeroedSlots inspects the full allocation through a second mapping.
func checkZeroedSlots[T any](t *testing.T, stride int) {
	t.Helper()
	const workers = 3
	writer, reader := workerArena[T](t)
	ctx := &writer.Context
	free := shmalloc.FreeSize(&writer.Allocator)
	size := workers * stride
	block := shmalloc.Alloc(&writer.Allocator, uintptr(size))
	require.NotNil(t, block)
	shmalloc.Free(&writer.Allocator, block, uintptr(size))

	require.NoError(t, sdk.BuildZeroedSlots(ctx, &writer.Field, workers))

	require.Equal(t, block, unsafe.Pointer(writer.Field.Slots.Get()))
	require.Equal(t, uint64(workers), reader.Field.Workers)
	require.Equal(t, uint64(size), ctx.BallocSize)
	start := unsafe.Pointer(reader.Field.Slots.Get())
	require.NotNil(t, start)
	require.Zero(t, uintptr(start)%128)
	require.Equal(t, make([]byte, size), unsafe.Slice((*byte)(start), size))

	sdk.FreeSlots(ctx, &writer.Field)
	require.True(t, reader.Field.Slots.IsNil())
	require.Zero(t, reader.Field.Workers)
	require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
	require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
}

// Test_BuildSlots_NoStorage verifies that an empty payload still records
// its workers, but neither empty case needs an allocator.
func Test_BuildSlots_NoStorage(t *testing.T) {
	var ctx layout.MemoryContext
	empty := shm.PerWorker[uint64]{Workers: 7}
	empty.Slots.Set(new(uint64))
	var zero shm.PerWorker[struct{}]
	zero.Slots.Set(new(struct{}))

	require.NoError(t, sdk.BuildSlots(&ctx, &empty, 0, 7))
	require.NoError(t, sdk.BuildSlots(&ctx, &zero, 3, struct{}{}))

	require.True(t, empty.Slots.IsNil())
	require.Zero(t, empty.Workers)
	require.True(t, zero.Slots.IsNil())
	require.Equal(t, uint64(3), zero.Workers)
	sdk.FreeSlots(&ctx, &empty)
	sdk.FreeSlots(&ctx, &zero)
	require.Zero(t, zero.Workers)

	empty.Workers = 7
	empty.Slots.Set(new(uint64))
	zero.Slots.Set(new(struct{}))
	require.NoError(t, sdk.BuildZeroedSlots(&ctx, &empty, 0))
	require.NoError(t, sdk.BuildZeroedSlots(&ctx, &zero, 3))
	require.True(t, empty.Slots.IsNil())
	require.Zero(t, empty.Workers)
	require.True(t, zero.Slots.IsNil())
	require.Equal(t, uint64(3), zero.Workers)
	sdk.FreeSlots(&ctx, &empty)
	sdk.FreeSlots(&ctx, &zero)
	require.Zero(t, ctx.BallocCount)
	require.Zero(t, ctx.BfreeCount)
}

// Test_BuildSlots_Limits verifies that only representable requests can fail
// as exhausted, including the largest request after rounding each slot.
func Test_BuildSlots_Limits(t *testing.T) {
	t.Run("exact block", func(t *testing.T) { checkLimits[uint64](t, 128) })
	t.Run("partial last line", func(t *testing.T) { checkLimits[[257]byte](t, 384) })
}

// checkLimits uses an empty arena to distinguish a valid size from overflow.
func checkLimits[T any](t *testing.T, stride uint64) {
	t.Helper()
	limit := shmalloc.MaxSize / stride
	cases := []struct {
		name    string
		workers uint64
		want    error
	}{
		{"single slot on empty arena", 1, shmalloc.ErrNoMemory},
		{"last fitting worker", limit, shmalloc.ErrNoMemory},
		{"one worker too many", limit + 1, sdk.ErrInvalidArgument},
		{"product wraps", math.MaxUint64/stride + 1, sdk.ErrInvalidArgument},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var state owner[T]
			state.Field.Workers = 7
			var seed T
			state.Field.Slots.Set(&seed)
			ctx := &state.Context
			shmalloc.Init(&state.Allocator)
			shmalloc.ContextInit(ctx, "slots", &state.Allocator)

			err := sdk.BuildSlots(ctx, &state.Field, tc.workers, seed)

			require.ErrorIs(t, err, tc.want)
			require.True(t, state.Field.Slots.IsNil())
			require.Zero(t, state.Field.Workers)
			sdk.FreeSlots(ctx, &state.Field)

			state.Field.Workers = 7
			state.Field.Slots.Set(&seed)
			err = sdk.BuildZeroedSlots(ctx, &state.Field, tc.workers)
			require.ErrorIs(t, err, tc.want)
			require.True(t, state.Field.Slots.IsNil())
			require.Zero(t, state.Field.Workers)
			sdk.FreeSlots(ctx, &state.Field)
			require.Zero(t, ctx.BallocCount)
			require.Zero(t, ctx.BfreeCount)
		})
	}
}
