//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// ErrInvalidArgument marks a request no memory state satisfies: a part
// larger than the largest block, a range that ends before it starts, an
// index past its list, a key given twice.
var ErrInvalidArgument = errors.New("invalid argument")

// countValues is the count of values of a counter of one value.
const countValues = 1

// workerFieldError preserves the fixture's error category and the SDK cause.
func workerFieldError(field string, err error) error {
	if errors.Is(err, sdk.ErrInvalidArgument) {
		return fmt.Errorf("worker %s: %w: %w", field, ErrInvalidArgument, err)
	}
	return fmt.Errorf("worker %s: %w", field, err)
}

// newSlice allocates count elements for a slice field, which owns them
// from then on, and returns them to be written; no elements take no
// block.
func newSlice[T any](context *layout.MemoryContext, slice *shm.Slice[T], count uint64) ([]T, error) {
	elements, ok := shmalloc.AllocArray[T](context, count)
	if !ok {
		return nil, shmalloc.ErrNoMemory
	}
	slice.Ptr.Set(unsafe.SliceData(elements))
	slice.Len = count
	return elements, nil
}

// freeSlice frees the elements a slice field holds, which own nothing.
func freeSlice[T any](context *layout.MemoryContext, slice *shm.Slice[T]) {
	shmalloc.FreeArray(context, unsafe.Slice(slice.Ptr.Get(), slice.Len))
}
