//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// BuildRegions gives each worker of the instance one contiguous slice of
// the requested length, with every element initialized to the same value.
//
// Supply a fresh field at its final address and a valid Rust Copy +
// ShmLayout + Send payload without pointers, relative links or owned storage.
// ShmLayout limits payload alignment to 64 bytes. Each nonempty slice starts on
// a 128-byte boundary and requires nonzero-sized elements. Zero workers or
// zero elements retain the worker count without allocating. A failed build
// leaves the field empty. Keep the field and its table fixed until retirement.
func BuildRegions[T any](ctx *layout.MemoryContext, field *shm.PerWorkerSlice[T], workers, count uint64, seed T) error {
	*field = shm.PerWorkerSlice[T]{}
	if workers == 0 || count == 0 {
		field.Workers = workers
		return nil
	}
	if count > maxRegionLen[T]() {
		return fmt.Errorf("%w: invalid region of %d elements of %d bytes", ErrInvalidArgument, count, unsafe.Sizeof(seed))
	}
	blocks := regionBlocks[T](count)
	table, err := blocks.AllocTable(ctx, workers)
	if err != nil {
		return err
	}
	for worker := range table {
		block, _ := blocks.AllocNext(ctx, table, worker)
		if block == nil {
			return shmalloc.ErrNoMemory
		}
		values := unsafe.Slice((*T)(block), count)
		for idx := range values {
			values[idx] = seed
		}
	}
	field.Regions.Set(&table[0])
	field.Workers = workers
	field.Len = count
	return nil
}

// FreeRegions returns the regions and their table to the original context
// and resets the field. The owner must first exclude all readers.
func FreeRegions[T any](ctx *layout.MemoryContext, field *shm.PerWorkerSlice[T]) {
	if start := field.Regions.Get(); start != nil {
		table := unsafe.Slice(start, field.Workers)
		regionBlocks[T](field.Len).Free(ctx, table, len(table))
	}
	*field = shm.PerWorkerSlice[T]{}
}

// maxRegionLen returns the most elements whose region, rounded to worker
// lines, fits one block, or zero when the element has no size.
func maxRegionLen[T any]() uint64 {
	size := uint64(unsafe.Sizeof(*new(T)))
	if size == 0 {
		return 0
	}
	return (shmalloc.MaxSize &^ (workerLine - 1)) / size
}

func regionBlocks[T any](count uint64) blockSizes {
	size := uintptr(LineBytes[T](count))
	return blockSizes{Row: 1, Full: size, Last: size}
}
