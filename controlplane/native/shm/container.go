package shm

// The generic containers of the Rust module SDK, laid out as the SDK lays
// them out. shmgen maps each SDK type to the container of its name once
// the type's DWARF matches the layout; the element type is the SDK type's
// own.

// Box is one value of T in a block of its own, the SDK's ShmBox<T>.
type Box[T any] struct {
	Ptr Ptr[T]
}

// Slice is Len values of T in one block, the SDK's ShmSlice<T>.
type Slice[T any] struct {
	Ptr Ptr[T]
	Len uint64
}

// PerWorker is one slot of T for each of Workers dataplane workers, the
// SDK's PerWorker<T>.
//
// The slots share one block, the first on a 128-byte line and each the
// size of T rounded up to whole 128-byte lines from the one before.
type PerWorker[T any] struct {
	Slots   Ptr[T]
	Workers uint64
}

// PerWorkerSlice is a region of Len values of T for each of Workers
// dataplane workers, each region a block of its own, the SDK's
// PerWorkerSlice<T>.
//
// Regions points at a table of one relative offset per worker, each the
// distance from its own entry to the worker's region, as a Ptr stores it.
// T is the type of a region's values, which the table does not hold.
type PerWorkerSlice[T any] struct {
	Regions Ptr[int64]
	Workers uint64
	Len     uint64
}

// PerWorkerChunks holds Len values of T per worker in separate blocks.
// Each block holds ChunkLen elements except for a possibly shorter last one.
//
// Each worker has one row of offsets, each relative to its own table entry.
type PerWorkerChunks[T any] struct {
	Table    Ptr[int64]
	Workers  uint64
	Len      uint64
	ChunkLen uint64
}

// ChunkCount computes the number of blocks per row from Len and ChunkLen,
// independently of whether the offset table has been allocated yet.
func (m *PerWorkerChunks[T]) ChunkCount() uint64 {
	if m.Len == 0 {
		return 0
	}
	return 1 + (m.Len-1)/m.ChunkLen
}
