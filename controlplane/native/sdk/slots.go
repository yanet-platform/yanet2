//go:build linux && (amd64 || arm64)

// Package sdk builds shared-memory configurations and fields for Rust modules.
//
// A builder takes a fresh field in its final location. The builders of
// per-worker records and of their descriptors each have a charge, the bytes
// the build takes from the allocator's free lists, and a free that releases
// a complete or partial build.
package sdk

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"reflect"
	"strings"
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

// LineBytes returns the bytes count values of T take in whole 128-byte
// lines: a worker's slot for one value, and the block of a chunk or a
// region of count values. It saturates at math.MaxUint64.
func LineBytes[T any](count uint64) uint64 {
	high, size := bits.Mul64(count, uint64(unsafe.Sizeof(*new(T))))
	if high != 0 || size > math.MaxUint64-(workerLine-1) {
		return math.MaxUint64
	}
	return (size + workerLine - 1) &^ (workerLine - 1)
}

// BuildSlots initializes a fresh field in its final location, giving each
// of the instance's workers a private copy of seed.
//
// T must match the Rust Copy + ShmLayout + Send payload. The caller supplies
// a valid value without pointers, relative links or owned storage, and a
// seed holding a non-null shm.Ptr, which would point elsewhere from every
// slot, is refused before anything is allocated. Build a record that owns
// storage with BuildPerWorker.
// For a zero-sized payload with workers, Rust uses the field address as the
// slot address. The caller must ensure it meets the Rust payload's alignment,
// which may exceed the Go view's alignment.
//
// A failed build leaves the field empty. Exhaustion returns shmalloc.ErrNoMemory.
func BuildSlots[T any](ctx *layout.MemoryContext, field *shm.PerWorker[T], workers uint64, seed T) error {
	return buildSlots(ctx, field, workers, &seed)
}

// BuildZeroedSlots clears the entire slot block, including padding within
// and between slots. The all-zero bit pattern must be a valid initial value.
//
// The placement, payload and failure rules are the same as for BuildSlots.
func BuildZeroedSlots[T any](ctx *layout.MemoryContext, field *shm.PerWorker[T], workers uint64) error {
	return buildSlots(ctx, field, workers, nil)
}

func buildSlots[T any](ctx *layout.MemoryContext, field *shm.PerWorker[T], workers uint64, seed *T) error {
	*field = shm.PerWorker[T]{}
	if seed != nil && linked(reflect.ValueOf(seed).Elem()) {
		return fmt.Errorf("%w: a seed of %d worker slots holds a relative pointer", ErrInvalidArgument, workers)
	}
	total, err := slotBytes[T](workers)
	if err != nil {
		return err
	}
	if total == 0 {
		field.Workers = workers
		return nil
	}
	block := shmalloc.ContextAlloc(ctx, uintptr(total))
	if block == nil {
		return shmalloc.ErrNoMemory
	}
	if seed == nil {
		clear(unsafe.Slice((*byte)(block), total))
	} else {
		stride := uintptr(LineBytes[T](1))
		for worker := range workers {
			*(*T)(unsafe.Add(block, uintptr(worker)*stride)) = *seed
		}
	}
	field.Slots.Set((*T)(block))
	field.Workers = workers
	return nil
}

// slotBytes returns the size of the slot block of workers slots of T, zero
// when they take no block.
func slotBytes[T any](workers uint64) (uint64, error) {
	if workers == 0 || unsafe.Sizeof(*new(T)) == 0 {
		return 0, nil
	}
	stride := LineBytes[T](1)
	if workers > shmalloc.MaxSize/stride {
		return 0, fmt.Errorf("%w: %d worker slots with %d-byte stride exceed the %d-byte block limit",
			ErrInvalidArgument, workers, stride, shmalloc.MaxSize,
		)
	}
	return workers * stride, nil
}

// FreeSlots returns the block to its original context and resets the field.
// The owner must first ensure no worker can still access it.
func FreeSlots[T any](ctx *layout.MemoryContext, field *shm.PerWorker[T]) {
	size, _ := slotBytes[T](field.Workers)
	shmalloc.ContextFree(ctx, unsafe.Pointer(field.Slots.Get()), uintptr(size))
	*field = shm.PerWorker[T]{}
}

// ptrType is an instance of shm.Ptr, whose package and name the others share.
var ptrType = reflect.TypeFor[shm.Ptr[byte]]()

// relative reports whether a type is an instance of shm.Ptr.
func relative(typ reflect.Type) bool {
	return typ.Kind() == reflect.Struct && typ.PkgPath() == ptrType.PkgPath() && strings.HasPrefix(typ.Name(), "Ptr[")
}

// mayLink reports whether a value of a type can hold a shm.Ptr.
func mayLink(typ reflect.Type) bool {
	switch typ.Kind() {
	case reflect.Struct:
		if relative(typ) {
			return true
		}
		for field := range typ.Fields() {
			if mayLink(field.Type) {
				return true
			}
		}
	case reflect.Array:
		return typ.Len() > 0 && mayLink(typ.Elem())
	}
	return false
}

// linked reports whether a value holds a non-null shm.Ptr, which a copy at
// another address would aim elsewhere. A null one is all zero.
func linked(value reflect.Value) bool {
	typ := value.Type()
	if !mayLink(typ) || value.IsZero() {
		return false
	}
	if relative(typ) {
		return true
	}
	switch typ.Kind() {
	case reflect.Struct:
		for _, field := range value.Fields() {
			if linked(field) {
				return true
			}
		}
	case reflect.Array:
		for idx := range value.Len() {
			if linked(value.Index(idx)) {
				return true
			}
		}
	}
	return false
}
