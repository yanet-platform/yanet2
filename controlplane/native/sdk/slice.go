//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// BuildZeroedSlice gives a fresh descriptor in its final location count
// zeroed values of T in one block of its own, the Slice<T> a record keeps
// for a borrowed slice.
//
// The element must match the Rust Copy + ShmLayout payload, with positive
// size and valid zero state, and contain no pointers, relative links or
// owned storage. The values must fit one block. No values give an empty
// descriptor.
//
// The build is all or nothing: a failure leaves the descriptor empty.
// Exhaustion returns shmalloc.ErrNoMemory. Keep the descriptor frozen until
// FreeSlice.
func BuildZeroedSlice[T any](ctx *layout.MemoryContext, field *shm.Slice[T], count uint64) error {
	*field = shm.Slice[T]{}
	size, err := sliceBytes[T](count)
	if err != nil || size == 0 {
		return err
	}
	values, ok := shmalloc.AllocArray[T](ctx, count)
	if !ok {
		return shmalloc.ErrNoMemory
	}
	first := unsafe.SliceData(values)
	clear(unsafe.Slice((*byte)(unsafe.Pointer(first)), size))
	field.Ptr.Set(first)
	field.Len = count
	return nil
}

// ChargeSlice returns the bytes BuildZeroedSlice takes from the allocator's
// free lists for count values. It refuses the counts BuildZeroedSlice
// refuses.
func ChargeSlice[T any](count uint64) (uint64, error) {
	size, err := sliceBytes[T](count)
	return uint64(shmalloc.Charge(uintptr(size))), err
}

// sliceBytes returns the size of the block of count values, zero for none.
func sliceBytes[T any](count uint64) (uint64, error) {
	if count == 0 {
		return 0, nil
	}
	size := uint64(unsafe.Sizeof(*new(T)))
	if size == 0 || count > shmalloc.MaxSize/size {
		return 0, fmt.Errorf("%w: a slice of %d elements of %d bytes", ErrInvalidArgument, count, size)
	}
	return count * size, nil
}

// FreeSlice returns a flat array to its original context and clears the
// descriptor. The length must be the allocated count, not a used prefix.
//
// The caller must own the block exclusively. No element is inspected or
// released, and an empty descriptor owns no block.
func FreeSlice[T any](ctx *layout.MemoryContext, field *shm.Slice[T]) {
	shmalloc.FreeArray(ctx, unsafe.Slice(field.Ptr.Get(), field.Len))
	*field = shm.Slice[T]{}
}
