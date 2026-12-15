//go:build linux && (amd64 || arm64)

package sdk

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// FreeSlice returns a flat array to its original context and clears the
// descriptor. The length must be the allocated count, not a used prefix.
//
// The caller must own the block exclusively. No element is inspected or
// released, and an empty descriptor owns no block.
func FreeSlice[T any](ctx *layout.MemoryContext, field *shm.Slice[T]) {
	shmalloc.FreeArray(ctx, unsafe.Slice(field.Ptr.Get(), field.Len))
	*field = shm.Slice[T]{}
}
