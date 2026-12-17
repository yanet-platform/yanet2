package shm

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

// PerWorker is one slot of T for each of Workers dataplane workers, the
// SDK's PerWorker<T>.
//
// The slots share one block, the first on a 128-byte line and each the
// size of T rounded up to whole 128-byte lines from the one before.
type PerWorker[T any] struct {
	Slots   Ptr[T]
	Workers uint64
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

// Chunks is Len values of T in blocks of their own, the SDK's Chunks<T>
// descriptor that a component's record keeps for its ChunksMut field. Each
// block holds ChunkLen values except for a possibly shorter last one.
//
// Table points at one relative offset per block, each the distance from its
// own entry to the block, as a Ptr stores it. A null table holds no values.
// A non-null table needs a positive ChunkLen and one entry for each of the
// ceil(Len/ChunkLen) blocks.
// T is the type of the values, which the table does not hold.
type Chunks[T any] struct {
	Table    Ptr[int64]
	Len      uint64
	ChunkLen uint64
}

// PerWorkerChunks is the Go view of the per-worker chunk table of earlier
// Rust SDKs, whose PerWorker<Chunks<T>> kept every worker's chunks in one
// table. The current SDK's PerWorker<Chunks<T>> is a PerWorker of Chunks.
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
