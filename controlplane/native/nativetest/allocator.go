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

// LeaveOnly takes every free block of the allocator but one block for
// each of the request sizes, and returns the function giving them back.
//
// A size is what a caller asks the allocator for, red zones of sanitizer
// builds excluded; a later request no kept block serves fails. The kept
// blocks are taken first, so each one sits in the pool its size selects;
// the pools are then emptied from the largest down, so no larger block is
// left to split.
func LeaveOnly(t testing.TB, allocator *layout.BlockAllocator, sizes ...uintptr) func() {
	t.Helper()
	var kept []unsafe.Pointer
	for _, size := range sizes {
		block := shmalloc.Alloc(allocator, size)
		require.NotNil(t, block)
		kept = append(kept, block)
	}
	type taken struct {
		Block unsafe.Pointer
		Size  uintptr
	}
	var blocks []taken
	for pool := shmalloc.PoolCount - 1; pool >= 0; pool-- {
		size := BlockRequest(uintptr(1) << (shmalloc.MinBits + pool))
		if size == 0 {
			continue
		}
		for block := shmalloc.Alloc(allocator, size); block != nil; block = shmalloc.Alloc(allocator, size) {
			blocks = append(blocks, taken{Block: block, Size: size})
		}
	}
	for idx, block := range kept {
		shmalloc.Free(allocator, block, sizes[idx])
	}
	return func() {
		for _, block := range blocks {
			shmalloc.Free(allocator, block.Block, block.Size)
		}
	}
}

// BlockRequest returns the largest request a block of that size serves,
// or zero for a block the red zones of sanitizer builds fill.
//
// The request is the size less those red zones.
func BlockRequest(size uintptr) uintptr {
	if size <= 2*shmalloc.RedZone {
		return 0
	}
	return size - 2*shmalloc.RedZone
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
			request := BlockRequest(uintptr(1) << (shmalloc.MinBits + pool))
			if request == 0 {
				continue
			}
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
