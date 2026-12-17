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

// ChunkGeometry specifies the exact number of values of a Chunks descriptor
// and the nominal number of a full chunk. Only the last chunk may be short.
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

// BuildChunks gives a fresh descriptor in its final location a table of its
// own and zeroed blocks of the geometry's values: ChunkLen values in each
// block but a shorter last one, every block in whole 128-byte lines.
//
// The element must match the Rust Copy + ShmLayout payload, with positive
// size, valid zero state, and alignment supported by a worker line. It must
// contain no pointers, relative links or owned storage. A nonempty geometry
// needs a full chunk that fits one block, even for a shorter run, and a
// table that fits one block. No values give an empty descriptor.
//
// The build is all or nothing: a failure frees what it took and leaves the
// descriptor empty. Exhaustion returns shmalloc.ErrNoMemory. Keep the
// descriptor and its table frozen until FreeChunks.
func BuildChunks[T any](ctx *layout.MemoryContext, field *shm.Chunks[T], geometry ChunkGeometry) error {
	*field = shm.Chunks[T]{}
	blocks, err := chunkBlocks[T](geometry)
	if err != nil || geometry.Len == 0 {
		return err
	}
	table, err := blocks.AllocTable(ctx, 1)
	if err != nil {
		return err
	}
	for idx := range table {
		block, size := blocks.AllocNext(ctx, table, idx)
		if block == nil {
			return shmalloc.ErrNoMemory
		}
		clear(unsafe.Slice((*byte)(block), size))
	}
	field.Table.Set(&table[0])
	field.Len = geometry.Len
	field.ChunkLen = geometry.ChunkLen
	return nil
}

// ChargeChunks returns the bytes BuildChunks takes from the allocator's free
// lists for a geometry: the block of its table and that of each chunk. It
// refuses the geometries BuildChunks refuses.
func ChargeChunks[T any](geometry ChunkGeometry) (uint64, error) {
	blocks, err := chunkBlocks[T](geometry)
	if err != nil || geometry.Len == 0 {
		return 0, err
	}
	// The table and each block fit one block of the largest pool, so the
	// sum of at most MaxSize/8 such blocks stays far below 2^64.
	table := uint64(shmalloc.Charge(uintptr(blocks.Row) * shm.PtrSize))
	full := uint64(shmalloc.Charge(blocks.Full))
	return table + (blocks.Row-1)*full + uint64(shmalloc.Charge(blocks.Last)), nil
}

// FreeChunks returns a descriptor's blocks and table to their original
// context and resets it. An empty descriptor owns nothing. The owner must
// first ensure no worker can still access it.
func FreeChunks[T any](ctx *layout.MemoryContext, field *shm.Chunks[T]) {
	if start := field.Table.Get(); start != nil {
		blocks := chunkRow[T](field.Len, field.ChunkLen)
		blocks.Free(ctx, unsafe.Slice(start, blocks.Row), int(blocks.Row))
	}
	*field = shm.Chunks[T]{}
}

// chunkBlocks returns the row of blocks of a geometry, refusing one the
// storage cannot represent.
func chunkBlocks[T any](geometry ChunkGeometry) (blockSizes, error) {
	if geometry.Len == 0 {
		return blockSizes{}, nil
	}
	if geometry.ChunkLen == 0 || geometry.ChunkLen > MaxChunkLen[T](shmalloc.MaxSize) {
		return blockSizes{}, fmt.Errorf("%w: invalid chunk of %d elements of %d bytes",
			ErrInvalidArgument, geometry.ChunkLen, unsafe.Sizeof(*new(T)),
		)
	}
	blocks := chunkRow[T](geometry.Len, geometry.ChunkLen)
	if blocks.Row > shmalloc.MaxSize/uint64(shm.PtrSize) {
		return blockSizes{}, fmt.Errorf("%w: %d chunks exceed one offset table", ErrInvalidArgument, blocks.Row)
	}
	return blocks, nil
}

// chunkRow returns the row of blocks of a descriptor's geometry.
func chunkRow[T any](length, chunkLen uint64) blockSizes {
	field := shm.Chunks[T]{Len: length, ChunkLen: chunkLen}
	count := field.ChunkCount()
	return blockSizes{
		Row:  count,
		Full: uintptr(LineBytes[T](chunkLen)),
		Last: uintptr(LineBytes[T](length - (count-1)*chunkLen)),
	}
}
