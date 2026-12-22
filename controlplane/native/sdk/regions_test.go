//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// region resolves a worker's slice from its own entry in the local mapping.
func region[T any](field *shm.PerWorkerSlice[T], worker int) []T {
	table := unsafe.Slice(field.Regions.Get(), field.Workers)
	block := unsafe.Add(unsafe.Pointer(&table[worker]), table[worker])
	return unsafe.Slice((*T)(block), field.Len)
}

// Test_BuildRegions_Mappings verifies that workers and fields have disjoint
// blocks of packed elements in both mappings of the same dirty arena.
func Test_BuildRegions_Mappings(t *testing.T) {
	type value [3]uint64
	const workers = 3
	seeds := [2]value{{10, 20, 30}, {}}
	for _, tc := range []struct {
		name  string
		count uint64
		bytes uintptr
	}{
		{"single value", 1, 128},
		{"one line", 5, 128},
		{"two lines", 6, 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, reader := workerArena[value](t)
			ctx := &writer.Entity.MemoryContext
			for idx, seed := range seeds {
				require.NoError(t, sdk.BuildRegions(ctx, &writer.Regions[idx], workers, tc.count, seed))
			}
			require.EqualValues(t, len(seeds)*(workers+1), ctx.BallocCount)
			require.EqualValues(t, uintptr(len(seeds)*workers)*(8+tc.bytes), ctx.BallocSize)

			var occupied [page]bool
			checkBlock := func(first, second unsafe.Pointer, size uintptr) {
				t.Helper()
				start := uintptr(first) - uintptr(unsafe.Pointer(writer)) - page
				require.Equal(t, start, uintptr(second)-uintptr(unsafe.Pointer(reader))-page)
				require.LessOrEqual(t, start, uintptr(page)-size)
				for pos := start; pos < start+size; pos++ {
					if occupied[pos] {
						t.Fatalf("overlap at arena offset %d", pos)
					}
					occupied[pos] = true
				}
			}
			for idx, seed := range seeds {
				first, second := &writer.Regions[idx], &reader.Regions[idx]
				require.EqualValues(t, workers, second.Workers)
				require.Equal(t, tc.count, second.Len)
				checkBlock(unsafe.Pointer(first.Regions.Get()), unsafe.Pointer(second.Regions.Get()), workers*8)
				for worker := range workers {
					local, remote := region(first, worker), region(second, worker)
					checkBlock(unsafe.Pointer(&local[0]), unsafe.Pointer(&remote[0]), tc.bytes)
					require.Zero(t, uintptr(unsafe.Pointer(&remote[0]))%128)
					for _, got := range remote {
						require.Equal(t, seed, got)
					}
					marker := uint64(1 + idx*workers + worker)
					remote[0][0] = marker
					local[len(local)-1][2] = marker + 100
				}
			}
			for idx := range seeds {
				for worker := range workers {
					marker := uint64(1 + idx*workers + worker)
					require.Equal(t, marker, region(&writer.Regions[idx], worker)[0][0])
					require.Equal(t, marker+100, region(&reader.Regions[idx], worker)[tc.count-1][2])
				}
				sdk.FreeRegions(ctx, &writer.Regions[idx])
				sdk.FreeRegions(ctx, &writer.Regions[idx])
				require.Equal(t, &shm.PerWorkerSlice[value]{}, &reader.Regions[idx])
			}
			require.Equal(t, ctx.BallocCount, ctx.BfreeCount)
			require.Equal(t, ctx.BallocSize, ctx.BfreeSize)
			require.EqualValues(t, page, shmalloc.FreeSize(&writer.Allocator))
		})
	}
}

// Test_BuildRegions_BackwardOffset verifies that a block below its table
// preserves both ends of each odd-sized value and returns to the right pool.
func Test_BuildRegions_BackwardOffset(t *testing.T) {
	type value [129]byte
	writer, reader := workerArena[value](t)
	allocator := &writer.Allocator
	restore := nativetest.LeaveOnly(t, allocator, 384, 8)
	defer restore()
	field := &writer.Regions[0]
	seed := value{0: 12, 128: 34}
	require.NoError(t, sdk.BuildRegions(&writer.Entity.MemoryContext, field, 1, 2, seed))

	entry := field.Regions.Get()
	require.Negative(t, *entry)
	local := region(field, 0)
	remote := region(&reader.Regions[0], 0)
	require.Equal(t, []value{seed, seed}, remote)
	remote[1][128] = 56
	require.EqualValues(t, 56, local[1][128])
	sdk.FreeRegions(&writer.Entity.MemoryContext, field)

	block := shmalloc.Alloc(allocator, 384)
	table := shmalloc.Alloc(allocator, 8)
	require.Same(t, &local[0], (*value)(block))
	require.Same(t, entry, (*int64)(table))
	shmalloc.Free(allocator, table, 8)
	shmalloc.Free(allocator, block, 384)
}

// Test_BuildRegions_Rollback verifies that refusing the table or any worker
// leaves the completed sibling usable and charged exactly once.
func Test_BuildRegions_Rollback(t *testing.T) {
	writer, reader := workerArena[uint64](t)
	ctx := &writer.Entity.MemoryContext
	sibling, field := &writer.Regions[0], &writer.Regions[1]
	require.NoError(t, sdk.BuildRegions(ctx, sibling, 3, 2, 10))
	for worker := range 3 {
		require.Equal(t, []uint64{10, 10}, region(sibling, worker))
	}
	region(sibling, 2)[1] = 77
	free := shmalloc.FreeSize(&writer.Allocator)
	attempts := nativetest.FailEachAllocation(t, &writer.Allocator, func() error {
		err := sdk.BuildRegions(ctx, field, 3, 17, 20)
		if err != nil {
			require.Equal(t, &shm.PerWorkerSlice[uint64]{}, field)
		}
		sdk.FreeRegions(ctx, field)
		sdk.FreeRegions(ctx, field)
		require.EqualValues(t, 4, ctx.BallocCount-ctx.BfreeCount)
		require.EqualValues(t, 3*(8+128), ctx.BallocSize-ctx.BfreeSize)
		require.Equal(t, []uint64{10, 77}, region(&reader.Regions[0], 2))
		return err
	})
	require.Equal(t, 4, attempts)
	require.Equal(t, free, shmalloc.FreeSize(&writer.Allocator))
	sdk.FreeRegions(ctx, sibling)
	require.EqualValues(t, page, shmalloc.FreeSize(&writer.Allocator))
}

// Test_BuildRegions_Limits verifies that only representable requests reach
// an empty arena, even when the table and blocks together exceed MaxSize.
func Test_BuildRegions_Limits(t *testing.T) {
	const entries = uint64(shmalloc.MaxSize / shm.PtrSize)
	const elements = shmalloc.MaxSize / 24
	for _, tc := range []struct {
		name           string
		workers, count uint64
		want           error
	}{
		{"no workers", 0, math.MaxUint64, nil},
		{"no elements", math.MaxUint64, 0, nil},
		{"exact region", 2, elements, shmalloc.ErrNoMemory},
		{"oversized region", 1, elements + 1, sdk.ErrInvalidArgument},
		{"exact table", entries, 1, shmalloc.ErrNoMemory},
		{"oversized table", entries + 1, 1, sdk.ErrInvalidArgument},
		{"region product wraps", 1, 1 << 61, sdk.ErrInvalidArgument},
		{"table product wraps", 1 << 61, 1, sdk.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type value [3]uint64
			var state owner[value]
			shmalloc.Init(&state.Allocator)
			shmalloc.ContextInit(&state.Entity.MemoryContext, "limits", &state.Allocator)
			field := &state.Regions[0]
			field.Regions.Set(new(int64))
			field.Workers, field.Len = 42, 42
			err := sdk.BuildRegions(&state.Entity.MemoryContext, field, tc.workers, tc.count, value{})
			require.ErrorIs(t, err, tc.want)
			var want shm.PerWorkerSlice[value]
			if tc.want == nil {
				want.Workers = tc.workers
			}
			require.Equal(t, &want, field)
			sdk.FreeRegions(&state.Entity.MemoryContext, field)
			require.Equal(t, &shm.PerWorkerSlice[value]{}, field)
			require.Zero(t, state.Entity.MemoryContext.BallocCount)
			require.Zero(t, state.Entity.MemoryContext.BfreeCount)
		})
	}
	var empty owner[struct{}]
	err := sdk.BuildRegions(&empty.Entity.MemoryContext, &empty.Regions[0], 1, 1, struct{}{})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
}
