//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture

import (
	"fmt"
	"math/bits"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// scatterType is the dataplane module a scatter configuration configures.
const scatterType = "scatter"

// NewScatterConfig builds a scatter configuration named name in the
// agent's memory: a big array of at least count zeroed values per worker,
// the stride, and the counters counted and missed.
//
// A name its field cannot hold is refused before anything is allocated,
// and a count whose chunk table is past the largest block before the
// values are. A failure frees what the build took; an exhausted agent
// fails with the allocator's out-of-memory error.
func NewScatterConfig(owner *agent.Agent, name string, count, stride uint64) (*layout.CpModule, error) {
	build := func(config *moduleBlock[ScatterConfig]) error {
		return buildScatter(config, owner.Instance.Dp.WorkerCount, count, stride)
	}
	return newModule(owner, scatterType, name, build, destroyScatter)
}

// FreeScatterConfig frees a scatter configuration no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed.
func FreeScatterConfig(module *layout.CpModule) error {
	return freeModule(module, destroyScatter)
}

// ScatterChunkLen returns the values in each chunk of a scatter
// configuration's big array past one chunk: as many as fill the largest
// power-of-two block.
func ScatterChunkLen() uint64 {
	return bigChunkLimit[uint64]()
}

// ScatterValue returns the value at the index of the worker's big array
// of a scatter configuration, read through the chunk table as the build
// laid it out, or false past the array or the workers.
//
// The configuration must be one no worker runs at the time of the read.
func ScatterValue(module *layout.CpModule, worker, idx uint64) (uint64, bool) {
	value := bigArrayValue(&(*moduleBlock[ScatterConfig])(unsafe.Pointer(module)).Body.Values, worker, idx)
	if value == nil {
		return 0, false
	}
	return *value, true
}

// buildScatter builds the body in its order: the values, the stride, then
// the counters.
func buildScatter(config *moduleBlock[ScatterConfig], workers, count, stride uint64) error {
	module := &config.Header
	body := &config.Body
	if err := newBigArrays(&module.Entity.MemoryContext, &body.Values, workers, count); err != nil {
		return fmt.Errorf("values: %w", err)
	}
	body.Stride = stride
	var err error
	if body.Counted.ID, err = cpconfig.RegisterCounter(&module.CounterRegistry, "counted", countValues); err != nil {
		return fmt.Errorf("counter counted: %w", err)
	}
	if body.Missed.ID, err = cpconfig.RegisterCounter(&module.CounterRegistry, "missed", countValues); err != nil {
		return fmt.Errorf("counter missed: %w", err)
	}
	return nil
}

// destroyScatter frees the values, then the header and the block.
func destroyScatter(config *moduleBlock[ScatterConfig]) {
	freeBigArrays(&config.Header.Entity.MemoryContext, &config.Body.Values)
	finiModule(config)
}

// bigChunkLimit returns the most values of T a chunk of a per-worker big
// array holds, laid out as a region: as many as fill the largest
// power-of-two block not above MaxSize, red zones included, so that a
// chunk takes no larger block; none for a value past it.
//
// Under a sanitizer an agent's arenas start a red zone past their own
// blocks, so the largest block they hold is half the allocator's largest.
func bigChunkLimit[T any]() uint64 {
	block := uint64(1) << (bits.Len64(uint64(shmalloc.MaxSize)) - 1)
	return (block - 2*shmalloc.RedZone - lineSlack) &^ (slotLine - 1) / uint64(unsafe.Sizeof(*new(T)))
}

// newBigArrays writes a per-worker big array field of at least count
// zeroed values per worker, as the SDK lays one out: a table of each
// worker's chunks in turn, each as its block's offset from the table's
// entry, and the chunks, each a block of its own whose values start on
// its first line.
//
// Values that fit one chunk take a chunk of their own length; more take
// equal chunks of the most a chunk holds, the last filled up. A field of
// no values, or of no workers, holds no table, and a value or a table
// past the largest block is refused. A failure leaves what it allocated in
// the field for its free.
func newBigArrays[T any](context *layout.MemoryContext, field *PerWorkerBigArray[T], workers, count uint64) error {
	limit := bigChunkLimit[T]()
	if limit == 0 {
		return fmt.Errorf("a value past the largest block: %w", ErrInvalidArgument)
	}
	chunkLen := min(count, limit)
	*field = PerWorkerBigArray[T]{Workers: workers, ChunkLen: chunkLen}
	if count == 0 || workers == 0 {
		return nil
	}
	chunks := count/chunkLen + min(count%chunkLen, 1)
	if chunks > uint64(shmalloc.MaxSize)/uint64(unsafe.Sizeof(int64(0)))/workers {
		return fmt.Errorf("a table of %d chunks per worker, past the largest block: %w", chunks, ErrInvalidArgument)
	}
	table, ok := shmalloc.AllocArray[int64](context, workers*chunks)
	if !ok {
		return shmalloc.ErrNoMemory
	}
	clear(table)
	field.Chunks.Set(&table[0])
	field.ChunkCount = chunks
	for idx := range table {
		block := shmalloc.ContextAlloc(context, regionBlock[T](chunkLen))
		if block == nil {
			return shmalloc.ErrNoMemory
		}
		table[idx] = int64(uintptr(block) - uintptr(unsafe.Pointer(&table[idx])))
		clear(unsafe.Slice((*T)(firstLine(block)), chunkLen))
	}
	return nil
}

// bigArrayValue returns the value at the index of the worker's array of a
// per-worker big array field, or nil past the array or the workers.
func bigArrayValue[T any](field *PerWorkerBigArray[T], worker, idx uint64) *T {
	table := field.Chunks.Get()
	if table == nil || worker >= field.Workers || idx >= field.ChunkCount*field.ChunkLen {
		return nil
	}
	entries := unsafe.Slice(table, field.Workers*field.ChunkCount)
	entry := &entries[worker*field.ChunkCount+idx/field.ChunkLen]
	block := unsafe.Add(unsafe.Pointer(entry), *entry)
	return &unsafe.Slice((*T)(firstLine(block)), field.ChunkLen)[idx%field.ChunkLen]
}

// freeBigArrays frees each chunk, the last first, then the table.
func freeBigArrays[T any](context *layout.MemoryContext, field *PerWorkerBigArray[T]) {
	table := field.Chunks.Get()
	if table == nil {
		return
	}
	entries := unsafe.Slice(table, field.Workers*field.ChunkCount)
	for idx := len(entries) - 1; idx >= 0; idx-- {
		if entries[idx] == 0 {
			continue
		}
		block := unsafe.Add(unsafe.Pointer(&entries[idx]), entries[idx])
		shmalloc.ContextFree(context, block, regionBlock[T](field.ChunkLen))
	}
	shmalloc.FreeArray(context, entries)
}
