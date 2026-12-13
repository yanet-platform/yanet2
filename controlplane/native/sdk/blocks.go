//go:build linux && (amd64 || arm64)

package sdk

import (
	"fmt"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Each worker has one row of blocks. Only the last block may be short.
type blockSizes struct {
	PerWorker uint64
	Full      uintptr
	Last      uintptr
}

func (m blockSizes) Size(idx int) uintptr {
	if m.Last != m.Full && uint64(idx+1)%m.PerWorker == 0 {
		return m.Last
	}
	return m.Full
}

func (m blockSizes) AllocTable(ctx *layout.MemoryContext, workers uint64) ([]int64, error) {
	if workers > uint64(shmalloc.MaxSize/shm.PtrSize)/m.PerWorker {
		return nil, fmt.Errorf("%w: %d workers with %d blocks each exceed one offset table", ErrInvalidArgument, workers, m.PerWorker)
	}
	table, ok := shmalloc.AllocArray[int64](ctx, workers*m.PerWorker)
	if !ok {
		return nil, shmalloc.ErrNoMemory
	}
	return table, nil
}

// AllocNext stores a displacement relative to its own table entry.
// Failure releases the preceding blocks and the entire table.
func (m blockSizes) AllocNext(ctx *layout.MemoryContext, table []int64, idx int) (unsafe.Pointer, uintptr) {
	size := m.Size(idx)
	block := shmalloc.ContextAlloc(ctx, size)
	if block == nil {
		m.Free(ctx, table, idx)
		return nil, 0
	}
	table[idx] = int64(uintptr(block) - uintptr(unsafe.Pointer(&table[idx])))
	return block, size
}

// Free follows only initialized offsets but returns the entire table.
func (m blockSizes) Free(ctx *layout.MemoryContext, table []int64, built int) {
	for idx := built - 1; idx >= 0; idx-- {
		block := unsafe.Add(unsafe.Pointer(&table[idx]), table[idx])
		shmalloc.ContextFree(ctx, block, m.Size(idx))
	}
	shmalloc.FreeArray(ctx, table)
}
