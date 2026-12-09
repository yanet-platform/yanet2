//go:build linux && (amd64 || arm64) && asan

package nativetest

/*
#include <sanitizer/asan_interface.h>
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// freeBlock is a block on a free list.
type freeBlock struct {
	address unsafe.Pointer
	size    uintptr
}

// errBrokenFreeList marks a free list that leaves the control-plane zone
// or holds another count of blocks than its pool records.
var errBrokenFreeList = errors.New("a free list of the control-plane zone is broken")

// Unaddressable reports whether this process's AddressSanitizer holds the
// byte at the address unaddressable.
func Unaddressable(address unsafe.Pointer) bool {
	return C.__asan_address_is_poisoned(address) != 0
}

// Unpoison marks memory addressable to AddressSanitizer again.
func Unpoison(memory []byte) {
	C.__asan_unpoison_memory_region(unsafe.Pointer(unsafe.SliceData(memory)), C.size_t(len(memory)))
}

// markFreeBlocks marks the free blocks of the control-plane zone's
// allocator unaddressable in this process's shadow, so the blocks this
// process takes from them keep their tails past the request
// unaddressable.
//
// It runs on mapping or when selecting the sole allocator's fresh alias.
// Existing live allocations keep their own marks. A broken free list fails it.
func markFreeBlocks(cp *layout.CpConfig, memory []byte) error {
	start := uintptr(unsafe.Pointer(cp))
	end := uintptr(unsafe.Pointer(&memory[0])) + uintptr(len(memory))
	var blocks []freeBlock
	allocator := &cp.BlockAllocator
	shmalloc.Lock(allocator)
	for pool := range allocator.Pools {
		size := uintptr(1) << (shmalloc.MinBits + pool)
		block := unsafe.Pointer(allocator.Pools[pool].FreeList.Get())
		count := uint64(0)
		// The recorded count bounds the walk of a broken list.
		for ; block != nil && count < allocator.Pools[pool].Free; count++ {
			position := uintptr(block)
			if position < start || position > end || end-position < size || position%shm.PtrSize != 0 {
				break
			}
			blocks = append(blocks, freeBlock{address: block, size: size})
			// The allocator leaves its free link poisoned after split or free.
			poisoned := Unaddressable(block)
			if poisoned {
				C.__asan_unpoison_memory_region(block, C.size_t(shm.PtrSize))
			}
			next := (*shm.Ptr[byte])(block).Get()
			if poisoned {
				C.__asan_poison_memory_region(block, C.size_t(shm.PtrSize))
			}
			block = unsafe.Pointer(next)
		}
		if block != nil || count != allocator.Pools[pool].Free {
			shmalloc.Unlock(allocator)
			return errBrokenFreeList
		}
	}
	shmalloc.Unlock(allocator)
	for _, block := range blocks {
		C.__asan_poison_memory_region(block.address, C.size_t(block.size))
	}
	return nil
}
