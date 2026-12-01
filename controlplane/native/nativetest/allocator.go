//go:build linux && (amd64 || arm64)

package nativetest

import (
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// LeaveOnly sets aside every free block of the allocator but one block
// for each of the request sizes, and returns the function bringing them
// back.
//
// A size is what a caller asks the allocator for; a later request no kept
// block serves fails. The kept blocks are taken first, so each one sits in
// the pool its size selects; the free lists are then detached whole, so
// no larger block is left to split and the cost does not grow with the
// free blocks. Detached blocks stay free and, under AddressSanitizer,
// unaddressable. The returned function puts the blocks free at that
// moment in front of the detached lists, each list in its order.
func LeaveOnly(t testing.TB, allocator *layout.BlockAllocator, sizes ...uintptr) func() {
	t.Helper()
	var kept []unsafe.Pointer
	for _, size := range sizes {
		block := shmalloc.Alloc(allocator, size)
		require.NotNil(t, block)
		kept = append(kept, block)
	}
	detached := detach(allocator)
	for idx, block := range slices.Backward(kept) {
		shmalloc.Free(allocator, block, sizes[idx])
	}
	return func() {
		attach(allocator, detached)
	}
}

// freeLists is what an allocator's free lists hold: the first block of
// each pool, its count of free blocks and the mask of non-empty pools.
type freeLists struct {
	Heads [shmalloc.PoolCount]*byte
	Free  [shmalloc.PoolCount]uint64
	Mask  uint32
}

// detach empties the free lists of an allocator and returns them.
func detach(allocator *layout.BlockAllocator) freeLists {
	shmalloc.Lock(allocator)
	defer shmalloc.Unlock(allocator)
	var lists freeLists
	for pool := range allocator.Pools {
		entry := &allocator.Pools[pool]
		lists.Heads[pool] = entry.FreeList.Get()
		lists.Free[pool] = entry.Free
		entry.FreeList.Set(nil)
		entry.Free = 0
	}
	lists.Mask = allocator.NotEmptyMask
	allocator.NotEmptyMask = 0
	return lists
}

// attach gives an allocator back the free lists detach took, behind the
// blocks its lists hold now.
//
// The blocks now free are taken from the largest pool down, so none is
// split, and freed back in reverse once the detached lists are in place.
func attach(allocator *layout.BlockAllocator, lists freeLists) {
	type taken struct {
		Block unsafe.Pointer
		Size  uintptr
	}
	shmalloc.Lock(allocator)
	defer shmalloc.Unlock(allocator)
	var blocks []taken
	for pool := shmalloc.PoolCount - 1; pool >= 0; pool-- {
		size := uintptr(1) << (shmalloc.MinBits + pool)
		for block := shmalloc.AllocLocked(allocator, size); block != nil; block = shmalloc.AllocLocked(allocator, size) {
			blocks = append(blocks, taken{Block: block, Size: size})
		}
	}
	for pool := range allocator.Pools {
		allocator.Pools[pool].FreeList.Set(lists.Heads[pool])
		allocator.Pools[pool].Free = lists.Free[pool]
	}
	allocator.NotEmptyMask = lists.Mask
	for _, block := range slices.Backward(blocks) {
		shmalloc.FreeLocked(allocator, block.Block, block.Size)
	}
}

// FailEachAllocation runs a build with the allocator out of memory at each
// of its allocations in turn, then once with memory for all of them, and
// returns the count of allocations it failed.
//
// The build returns its error, or frees what it built and returns nil.
// Each failed run must fail as exhausted and each run must give the
// allocator back every byte. The allocator keeps blocks for a prefix of
// the build's requests, one more each time: the smallest block that lets
// the build allocate further is the one its failing request takes.
func FailEachAllocation(t testing.TB, allocator *layout.BlockAllocator, build func() error) int {
	t.Helper()
	// attempt runs the build with blocks kept for the requests and returns
	// the count of allocations it made and whether it succeeded.
	attempt := func(kept []uintptr) (uint64, bool) {
		restore := LeaveOnly(t, allocator, kept...)
		defer restore()
		free := shmalloc.FreeSize(allocator)
		before := allocations(allocator)

		err := build()

		made := allocations(allocator) - before
		require.Equal(t, free, shmalloc.FreeSize(allocator), "the allocator's free bytes after %d allocations", made)
		if err != nil {
			require.ErrorIs(t, err, shmalloc.ErrNoMemory, "after %d allocations", made)
		}
		return made, err == nil
	}

	var kept []uintptr
	for {
		made, built := attempt(kept)
		if built {
			t.Logf("failed each of %d allocations in turn", len(kept))
			return len(kept)
		}
		grown := false
		for pool := range shmalloc.PoolCount {
			request := uintptr(1) << (shmalloc.MinBits + pool)
			if further, _ := attempt(append(slices.Clone(kept), request)); further > made {
				kept = append(kept, request)
				grown = true
				break
			}
		}
		require.True(t, grown, "no block lets the build past its allocation %d", made+1)
	}
}

// allocations returns the count of allocations the allocator served.
func allocations(allocator *layout.BlockAllocator) uint64 {
	var total uint64
	for idx := range allocator.Pools {
		total += allocator.Pools[idx].Allocate
	}
	return total
}
