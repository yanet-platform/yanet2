//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// BuildZeroedSlice gives a fresh descriptor in its final location count
// zeroed elements in one block, and returns them to be written.
//
// An element must match the Rust ShmBox<[T]> payload and have a valid zero
// state. Unlike an element of a virtual slice, it may hold relative pointers
// to other blocks, set in place, and own storage, which the caller frees
// before the slice.
//
// No elements give an empty descriptor, and so does a failed build. A zero
// build context, elements without a size and a count past one block are
// refused with ErrInvalidArgument. Such a count, which a configuration can
// reach, is invalid configuration input as well. Exhaustion returns
// shmalloc.ErrNoMemory. The slice is freed with the memory context it was
// built from.
func (m BuildContext) BuildZeroedSlice[T any](field *shm.Slice[T], count uint64) ([]T, error) {
	*field = shm.Slice[T]{}
	if m.memory == nil {
		return nil, errZeroBuildContext()
	}
	if count == 0 {
		return nil, nil
	}
	size := uint64(unsafe.Sizeof(*new(T)))
	if size == 0 {
		return nil, fmt.Errorf("%w: a slice of %d elements without a size", ErrInvalidArgument, count)
	}
	if count > shmalloc.MaxSize/size {
		return nil, fmt.Errorf(
			"%w: %w: a slice of %d elements of %d bytes exceeds one block",
			cpconfig.ErrInvalidInput, ErrInvalidArgument, count, size,
		)
	}
	elements, ok := shmalloc.AllocArray[T](m.memory, count)
	if !ok {
		return nil, shmalloc.ErrNoMemory
	}
	first := unsafe.SliceData(elements)
	clear(unsafe.Slice((*byte)(unsafe.Pointer(first)), count*size))
	field.Ptr.Set(first)
	field.Len = count
	return elements, nil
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
