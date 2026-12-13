//go:build linux && (amd64 || arm64)

// Package sdk builds shared-memory fields for the Rust module SDK.
package sdk

import (
	"errors"
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// ErrInvalidArgument marks a request the storage layout cannot represent,
// regardless of how much free memory the owner has.
var ErrInvalidArgument = errors.New("invalid SDK argument")

// Worker blocks occupy whole lines so adjacent workers never share one.
const workerLine = 128

func workerBytes[T any](count uint64) uintptr {
	return (uintptr(count)*unsafe.Sizeof(*new(T)) + workerLine - 1) &^ (workerLine - 1)
}

// BuildSlots initializes a fresh field in its final location, giving each
// of the instance's workers a private copy of seed.
//
// T must match the Rust Copy + ShmLayout + Send payload. The caller supplies
// a valid value without pointers, relative links or owned storage.
// For a zero-sized payload with workers, Rust uses the field address as the
// slot address. The caller must ensure it meets the Rust payload's alignment,
// which may exceed the Go view's alignment.
//
// A failed build leaves the field empty. Exhaustion returns shmalloc.ErrNoMemory.
func BuildSlots[T any](ctx *layout.MemoryContext, field *shm.PerWorker[T], workers uint64, seed T) error {
	*field = shm.PerWorker[T]{}
	if workers == 0 || unsafe.Sizeof(seed) == 0 {
		field.Workers = workers
		return nil
	}
	stride := workerBytes[T](1)
	if stride < unsafe.Sizeof(seed) || workers > uint64(shmalloc.MaxSize/stride) {
		return fmt.Errorf("%w: %d worker slots of %d bytes exceed one block", ErrInvalidArgument, workers, unsafe.Sizeof(seed))
	}
	block := shmalloc.ContextAlloc(ctx, uintptr(workers)*stride)
	if block == nil {
		return shmalloc.ErrNoMemory
	}
	for worker := range workers {
		*(*T)(unsafe.Add(block, uintptr(worker)*stride)) = seed
	}
	field.Slots.Set((*T)(block))
	field.Workers = workers
	return nil
}

// FreeSlots releases the block to the context used by BuildSlots and resets
// the field. The owner must first ensure no worker can still access it.
func FreeSlots[T any](ctx *layout.MemoryContext, field *shm.PerWorker[T]) {
	size := uintptr(field.Workers) * workerBytes[T](1)
	shmalloc.ContextFree(ctx, unsafe.Pointer(field.Slots.Get()), size)
	*field = shm.PerWorker[T]{}
}
