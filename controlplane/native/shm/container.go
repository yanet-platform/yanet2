package shm

import "unsafe"

// Go views of the Rust module SDK's generic containers. The generator
// checks each physical descriptor against its Go layout and takes the
// element type from the descriptor, even when it stores only offsets.

// Registration ties a native type name to one complete Go root. Layout-only
// packages can declare keys without importing the native builder.
type Registration[R any] string

// Box is one value of T in a block of its own, the SDK's ShmBox<T>.
type Box[T any] struct {
	Ptr Ptr[T]
}

// Slice is Len values of T in one block, the SDK's ShmBox<[T]>.
type Slice[T any] struct {
	Ptr Ptr[T]
	Len uint64
}

// Elements returns the elements in place, none for an empty slice. They are
// valid until the block is freed.
func (m *Slice[T]) Elements() []T {
	return unsafe.Slice(m.Ptr.Get(), m.Len)
}

// PerWorker is one slot of T for each of Workers dataplane workers, the
// SDK's PerWorker<T>.
//
// The slots share one block, the first on a 128-byte line and each the
// size of T rounded up to whole 128-byte lines from the one before. A T
// that is a component's record is one whole record per worker, whose
// descriptors name storage of that worker's own.
type PerWorker[T any] struct {
	Slots   Ptr[T]
	Workers uint64
}

// slotLine is the line each slot starts on, which Rust's PerWorker strides by.
const slotLine = 128

// Slot returns the slot of a worker of a built field, the worker below
// Workers. A zero-sized T has no block, and its slots are at the field's
// own address, as Rust opens them.
func (m *PerWorker[T]) Slot(worker uint64) *T {
	if worker >= m.Workers {
		panic("shm: a slot of a worker past the field's workers")
	}
	size := unsafe.Sizeof(*new(T))
	if size == 0 {
		return (*T)(unsafe.Pointer(m))
	}
	stride := (size + slotLine - 1) &^ (slotLine - 1)
	return (*T)(unsafe.Add(unsafe.Pointer(m.Slots.Get()), uintptr(worker)*stride))
}

// PerWorkerSlice is the Go view of Rust's PerWorker<[T]>: one contiguous
// block of Len values for each worker.
//
// Regions points at a table of one relative offset per worker, each the
// distance from its own entry to the worker's region, as a Ptr stores it.
// T is the type of a region's values, which the table does not hold.
type PerWorkerSlice[T any] struct {
	Regions Ptr[int64]
	Workers uint64
	Len     uint64
}
