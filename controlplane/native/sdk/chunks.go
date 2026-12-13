//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"math/bits"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// ChunkGeometry specifies the exact capacity per worker and the nominal
// capacity of a full chunk, both in elements. Only the last chunk may be short.
type ChunkGeometry struct {
	Len      uint64
	ChunkLen uint64
}

// MaxChunkLen returns the most elements whose request, rounded to worker
// lines, fits the byte limit and shmalloc.MaxSize. The allocator may charge
// a larger size class. It returns zero if none fit or the element has no size.
func MaxChunkLen[T any](byteLimit uint64) uint64 {
	size := uint64(unsafe.Sizeof(*new(T)))
	if size == 0 {
		return 0
	}
	usable := min(byteLimit, shmalloc.MaxSize) &^ (workerLine - 1)
	return usable / size
}

// Pow2ChunkLen returns the largest power of two that fits the same budget
// as MaxChunkLen, or zero when no element fits.
func Pow2ChunkLen[T any](byteLimit uint64) uint64 {
	limit := MaxChunkLen[T](byteLimit)
	if limit == 0 {
		return 0
	}
	return 1 << (bits.Len64(limit) - 1)
}

// BuildZeroedChunks initializes a fresh field in its final location.
// A failed build leaves it empty and releases all acquired storage.
//
// The element must match the Rust Copy + ShmLayout + Send payload, with
// positive size, valid zero state, and alignment supported by a worker line.
// It must contain no pointers, relative links or owned storage. A nonempty
// request needs a full chunk that fits one block, even for a shorter run.
// Keep the field and its table frozen until retirement.
func BuildZeroedChunks[T any](ctx *layout.MemoryContext, field *shm.PerWorkerChunks[T], workers uint64, geometry ChunkGeometry) error {
	*field = shm.PerWorkerChunks[T]{}
	if workers == 0 || geometry.Len == 0 {
		field.Workers = workers
		return nil
	}
	if geometry.ChunkLen == 0 || geometry.ChunkLen > MaxChunkLen[T](shmalloc.MaxSize) {
		return fmt.Errorf("%w: invalid chunk of %d elements of %d bytes", ErrInvalidArgument, geometry.ChunkLen, unsafe.Sizeof(*new(T)))
	}
	shape := shm.PerWorkerChunks[T]{Len: geometry.Len, ChunkLen: geometry.ChunkLen}
	blocks := chunkBlocks(&shape)
	if workers > uint64(shmalloc.MaxSize/shm.PtrSize)/blocks.PerWorker {
		return fmt.Errorf("%w: %d workers with %d chunks exceed one offset table", ErrInvalidArgument, workers, blocks.PerWorker)
	}
	table, ok := shmalloc.AllocArray[int64](ctx, workers*blocks.PerWorker)
	if !ok {
		return shmalloc.ErrNoMemory
	}
	for idx := range table {
		size := blocks.Size(idx)
		block := shmalloc.ContextAlloc(ctx, size)
		if block == nil {
			blocks.Free(ctx, table, idx)
			return shmalloc.ErrNoMemory
		}
		clear(unsafe.Slice((*byte)(block), size))
		table[idx] = int64(uintptr(block) - uintptr(unsafe.Pointer(&table[idx])))
	}
	field.Table.Set(&table[0])
	field.Workers = workers
	field.Len = geometry.Len
	field.ChunkLen = geometry.ChunkLen
	return nil
}

// FreeChunks returns all blocks to the original context and resets the
// field. The owner must first ensure no worker can still access it.
func FreeChunks[T any](ctx *layout.MemoryContext, field *shm.PerWorkerChunks[T]) {
	if start := field.Table.Get(); start != nil {
		blocks := chunkBlocks(field)
		table := unsafe.Slice(start, field.Workers*blocks.PerWorker)
		blocks.Free(ctx, table, len(table))
	}
	*field = shm.PerWorkerChunks[T]{}
}

type chunkSizes struct {
	PerWorker uint64
	Full      uintptr
	Last      uintptr
}

func chunkBlocks[T any](field *shm.PerWorkerChunks[T]) chunkSizes {
	count := field.ChunkCount()
	return chunkSizes{
		PerWorker: count,
		Full:      workerBytes[T](field.ChunkLen),
		Last:      workerBytes[T](field.Len - (count-1)*field.ChunkLen),
	}
}

func (m chunkSizes) Size(idx int) uintptr {
	if m.Last != m.Full && uint64(idx+1)%m.PerWorker == 0 {
		return m.Last
	}
	return m.Full
}

// Free follows only initialized offsets but returns the entire table.
func (m chunkSizes) Free(ctx *layout.MemoryContext, table []int64, built int) {
	for idx := built - 1; idx >= 0; idx-- {
		block := unsafe.Add(unsafe.Pointer(&table[idx]), table[idx])
		shmalloc.ContextFree(ctx, block, m.Size(idx))
	}
	shmalloc.FreeArray(ctx, table)
}
