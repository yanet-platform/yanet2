//go:build linux && (amd64 || arm64) && asan

package nativetest

/*
// The scan runs before most requests to the helper and walks the shadow of
// the whole zone; the asan suite's CGO_CFLAGS replace the optimisation cgo
// adds by default, so it is asked for here.
#cgo CFLAGS: -O2
#include <stddef.h>
#include <stdint.h>

#include <sanitizer/asan_interface.h>

// Writes the runs of [begin, begin + size) this process's sanitizer holds
// unaddressable, as offset from begin and size pairs, at most capacity of
// them, and returns how many there are.
__attribute__((no_sanitize("address"))) static size_t
nativetest_unaddressable_runs(
	uintptr_t begin, size_t size, uint64_t *runs, size_t capacity
) {
	size_t scale;
	size_t offset;
	__asan_get_shadow_mapping(&scale, &offset);
	const int8_t *shadow = (const int8_t *)((begin >> scale) + offset);
	size_t granules = (size + ((size_t)1 << scale) - 1) >> scale;
	size_t count = 0;
	int open = 0;
	size_t start = 0;
	for (size_t idx = 0; idx < granules;) {
		// Eight granules all addressable, or all not, keep the state.
		if (((uintptr_t)(shadow + idx) & 7) == 0) {
			if (!open) {
				while (idx + 8 <= granules &&
				       *(const uint64_t *)(shadow + idx) == 0) {
					idx += 8;
				}
			} else {
				while (idx + 8 <= granules &&
				       (*(const uint64_t *)(shadow + idx) &
					0x8080808080808080ull) ==
					       0x8080808080808080ull) {
					idx += 8;
				}
			}
			if (idx == granules) {
				break;
			}
		}
		int8_t value = shadow[idx];
		size_t at = idx << scale;
		// A positive value is the count of addressable leading bytes.
		if (value >= 0 && open) {
			if (count < capacity) {
				runs[2 * count] = start;
				runs[2 * count + 1] = at - start;
			}
			++count;
			open = 0;
		}
		if (value > 0 || (value < 0 && !open)) {
			open = 1;
			start = at + (value > 0 ? (size_t)value : 0);
		}
		++idx;
	}
	if (open) {
		if (count < capacity) {
			runs[2 * count] = start;
			runs[2 * count + 1] = size - start;
		}
		++count;
	}
	return count;
}
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// sanitized tells that this process's AddressSanitizer holds marks of the
// storage the helper is sent before each delivery and round.
const sanitized = true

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

// HelperUnaddressable samples the helper's current shadow at a control-plane
// offset without sending fresh marks or accessing the byte.
func (m *Dataplane) HelperUnaddressable(offset uint64) (bool, error) {
	var poisoned bool
	err := m.call("inspect sanitizer mark", helperproto.InspectMark.Bind(helperproto.Scalar(offset), helperproto.Receive(&poisoned)))
	return poisoned, err
}

// Unpoison marks memory addressable to AddressSanitizer again.
func Unpoison(memory []byte) {
	C.__asan_unpoison_memory_region(unsafe.Pointer(unsafe.SliceData(memory)), C.size_t(len(memory)))
}

func guardSeeds(mapping *helperproto.FrameMapping) {
	C.__asan_poison_memory_region(unsafe.Pointer(unsafe.SliceData(mapping.PacketSlots)), C.size_t(len(mapping.PacketSlots)))
	for _, frame := range mapping.Frames {
		Unpoison(frame)
	}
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

// unaddressableRuns returns the runs of the storage from the offset on
// that this process's shadow holds unaddressable, as storage offsets.
//
// Room for the expected count of runs spares a scan that only counts
// them; a few more absorb the marks a publication adds.
func unaddressableRuns(memory []byte, from uint64, expected int) []helperproto.Range {
	runs := make([]helperproto.Range, expected+expected/8+64)
	for {
		count := scanRuns(memory, from, runs)
		// The shadow may change between scans; a larger buffer is retried.
		if count <= len(runs) {
			return runs[:count]
		}
		runs = make([]helperproto.Range, count)
	}
}

func scanRuns(memory []byte, from uint64, runs []helperproto.Range) int {
	zone := memory[from:]
	count := int(C.nativetest_unaddressable_runs(
		C.uintptr_t(uintptr(unsafe.Pointer(&zone[0]))), C.size_t(len(zone)),
		(*C.uint64_t)(unsafe.Pointer(unsafe.SliceData(runs))), C.size_t(len(runs)),
	))
	for idx := range min(count, len(runs)) {
		runs[idx].Offset += from
	}
	return count
}
