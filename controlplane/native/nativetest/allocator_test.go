//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"slices"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	// arenaOffset starts the arena past the allocator and off every
	// alignment above 8 bytes, so the arena gives blocks to every small pool.
	arenaOffset = 4<<10 + 8
	regionSize  = 1 << 20
)

// newArenaAllocator returns an allocator at the start of an anonymous
// mapping that holds the rest of it, with several blocks in each pool up
// to 2 KiB.
func newArenaAllocator(t *testing.T) *layout.BlockAllocator {
	t.Helper()
	require.Less(t, unsafe.Sizeof(layout.BlockAllocator{}), uintptr(arenaOffset), "the allocator overlaps the arena")
	mapping, err := syscall.Mmap(-1, 0, regionSize,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANONYMOUS,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		nativetest.Unpoison(mapping)
		require.NoError(t, syscall.Munmap(mapping))
	})
	allocator := (*layout.BlockAllocator)(unsafe.Pointer(&mapping[0]))
	shmalloc.Init(allocator)
	shmalloc.PutArena(allocator, unsafe.Pointer(&mapping[arenaOffset]), regionSize-arenaOffset)
	// Blocks split for small requests stay split once freed.
	type taken struct {
		block unsafe.Pointer
		size  uintptr
	}
	var blocks []taken
	for size := uintptr(8); size <= 2<<10; size *= 2 {
		for range 4 {
			blocks = append(blocks, taken{block: shmalloc.Alloc(allocator, size), size: size})
		}
	}
	for _, block := range blocks {
		shmalloc.Free(allocator, block.block, block.size)
	}
	return allocator
}

// freeState is what an allocator's free lists hold: each pool's blocks in
// list order and its counts of free blocks and splits, and the mask of
// non-empty pools.
type freeState struct {
	blocks [shmalloc.PoolCount][]unsafe.Pointer
	free   [shmalloc.PoolCount]uint64
	borrow [shmalloc.PoolCount]uint64
	mask   uint32
}

// freeStateOf returns what an allocator's free lists hold and leaves them
// as they were.
//
// The blocks are taken from the largest pool down, so none is split, and
// freed back in reverse, so each list regains its order.
func freeStateOf(t *testing.T, allocator *layout.BlockAllocator) freeState {
	t.Helper()
	state := freeState{mask: allocator.NotEmptyMask}
	for pool := range allocator.Pools {
		state.free[pool] = allocator.Pools[pool].Free
		state.borrow[pool] = allocator.Pools[pool].Borrow
	}
	type taken struct {
		block unsafe.Pointer
		size  uintptr
	}
	var blocks []taken
	for pool := shmalloc.PoolCount - 1; pool >= 0; pool-- {
		size := uintptr(1) << (shmalloc.MinBits + pool)
		for block := shmalloc.Alloc(allocator, size); block != nil; block = shmalloc.Alloc(allocator, size) {
			state.blocks[pool] = append(state.blocks[pool], block)
			blocks = append(blocks, taken{block: block, size: size})
		}
	}
	for _, block := range slices.Backward(blocks) {
		shmalloc.Free(allocator, block.block, block.size)
	}
	return state
}

// Test_LeaveOnly_KeepsOnlyRequestedBlocks verifies that, until restored,
// the allocator holds only one block for each requested size, each serving
// a request of its size, and refuses every request once they are taken.
func Test_LeaveOnly_KeepsOnlyRequestedBlocks(t *testing.T) {
	cases := []struct {
		name  string
		sizes []uintptr
		// free is the bytes the kept blocks hold.
		free uintptr
	}{
		{name: "nothing kept"},
		{name: "blocks of several pools", sizes: []uintptr{8, 100, 4096}, free: 8 + 128 + 4096},
		{name: "two blocks of one pool", sizes: []uintptr{64, 64}, free: 2 * 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allocator := newArenaAllocator(t)
			restore := nativetest.LeaveOnly(t, allocator, tc.sizes...)
			defer restore()

			require.Equal(t, tc.free, shmalloc.FreeSize(allocator), "the free bytes")
			for _, size := range tc.sizes {
				require.NotNil(t, shmalloc.Alloc(allocator, size), "a request of %d bytes", size)
			}
			require.Nil(t, shmalloc.Alloc(allocator, 8), "a request past the kept blocks")
		})
	}
}

// Test_LeaveOnly_RestoreBringsBackFreeLists verifies that restoring gives
// the allocator back the free lists it had before, block for block, when
// what was taken from the kept blocks and from the allocator before is
// freed in reverse and split no block.
func Test_LeaveOnly_RestoreBringsBackFreeLists(t *testing.T) {
	cases := []struct {
		name  string
		sizes []uintptr
		// use takes the kept blocks and frees them in reverse.
		use bool
		// held are the sizes allocated before and freed while detached.
		held []uintptr
	}{
		{name: "nothing kept"},
		{name: "kept blocks left unused", sizes: []uintptr{8, 100, 64, 64}},
		{name: "kept blocks taken and freed", sizes: []uintptr{8, 100, 64, 64}, use: true},
		{name: "blocks taken before freed while detached", held: []uintptr{16, 4096, 16}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allocator := newArenaAllocator(t)
			before := freeStateOf(t, allocator)
			var held []unsafe.Pointer
			for _, size := range tc.held {
				held = append(held, shmalloc.Alloc(allocator, size))
			}

			restore := nativetest.LeaveOnly(t, allocator, tc.sizes...)
			if tc.use {
				var blocks []unsafe.Pointer
				for _, size := range tc.sizes {
					blocks = append(blocks, shmalloc.Alloc(allocator, size))
				}
				for idx, block := range slices.Backward(blocks) {
					shmalloc.Free(allocator, block, tc.sizes[idx])
				}
			}
			for idx, block := range slices.Backward(held) {
				shmalloc.Free(allocator, block, tc.held[idx])
			}
			restore()

			require.Equal(t, before, freeStateOf(t, allocator))
		})
	}
}
