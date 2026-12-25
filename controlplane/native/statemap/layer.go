//go:build linux && (amd64 || arm64)

// Package statemap builds and frees the layers of the dataplane's state
// maps and grows and reclaims their layer chains, without cgo, as
// lib/statemap does.
//
// A layer is a hash index of buckets in chunks, the overflow buckets its
// chains take, and the key and value stores in chunks, under a header
// with one counter block per worker. A table is a chain of layers, the
// newest the one workers write to, and a chain of stale layers awaiting
// their release. The layer's functions are named by their registry ids,
// which the dataplane resolves itself.
package statemap

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	// chunkMaxSize is the largest block a layer's chunk takes.
	chunkMaxSize = uint64(layout.MemoryBlockAllocatorMaxSize)
	headerSize   = unsafe.Sizeof(layout.Fwmap{})
	bucketSize   = unsafe.Sizeof(layout.FwmapBucket{})
	counterSize  = unsafe.Sizeof(layout.FwmapCounter{})
	// chunkIndexMaxSize is the most buckets one chunk holds.
	chunkIndexMaxSize = chunkMaxSize / uint64(bucketSize)
	chunkIndexMask    = uint32(chunkIndexMaxSize - 1)
	// minIndexSize is the smallest index a layer takes.
	minIndexSize = 16
	// MaxIndexSize is the largest index a layer takes once rounded up to
	// a power of two: half the 32-bit space bounds how far the dataplane's
	// key cursor can overrun it.
	MaxIndexSize = 1 << 30
	// MaxExtraBucketCount is the most overflow buckets a layer takes
	// before rounding: as many as one chunk holds.
	MaxExtraBucketCount = uint32(chunkIndexMaxSize)
)

// ErrInvalidConfig marks a layer configuration the build cannot take.
var ErrInvalidConfig = errors.New("invalid state map layer")

// Config is what a layer is built by, as fwmap_config is.
//
// A zero index or overflow bucket count takes the smallest, a zero
// function id the default function and a zero seed one drawn as the
// random function id says: from the system's entropy by default, or, for
// tests only, from the deterministic sequence the dataplane's library
// shares.
type Config struct {
	KeySize          uint16
	ValueSize        uint16
	HashSeed         uint32
	WorkerCount      uint16
	IndexSize        uint32
	ExtraBucketCount uint32

	HashFunction         uint64
	KeyEqualFunction     uint64
	RandFunction         uint64
	CopyKeyFunction      uint64
	UpdateValueFunction  uint64
	PromoteValueFunction uint64
}

// geometry is what a layer's sizes come to once its configuration is
// checked and rounded.
type geometry struct {
	IndexSize      uint32
	ExtraSize      uint32
	KeysPerChunk   uint32
	KeysChunks     uint32
	ValuesPerChunk uint32
	ValuesChunks   uint32
}

// CheckConfig refuses a layer configuration the build cannot take: an
// index above MaxIndexSize once rounded, more overflow buckets than
// MaxExtraBucketCount or no workers.
//
// The build runs it before it allocates anything.
func CheckConfig(config Config) error {
	_, err := layerGeometry(config)
	return err
}

// MatchesLayer checks immutable layout fields before a retained layer is used.
func MatchesLayer(layer *layout.Fwmap, config Config) bool {
	if layer == nil || config.KeySize == 0 || config.ValueSize == 0 {
		return false
	}
	shape, err := layerGeometry(config)
	if err != nil {
		return false
	}
	setDefaults(&config)
	return layer.IndexSize == shape.IndexSize && layer.WorkerCount == config.WorkerCount &&
		layer.KeySize == config.KeySize && layer.ValueSize == config.ValueSize &&
		layer.IndexMask == shape.IndexSize/uint32(layout.FwmapBucketEntries)-1 &&
		layer.BucketsChunkShift == uint16(bits.OnesCount32(chunkIndexMask)) &&
		layer.ExtraSize == shape.ExtraSize && layer.ExtraBuckets.IsNil() == (shape.ExtraSize == 0) &&
		layer.KeysInChunk == min(shape.IndexSize, shape.KeysPerChunk) && layer.KeysChunkCnt == shape.KeysChunks &&
		layer.ValuesInChunk == min(shape.IndexSize, shape.ValuesPerChunk) && layer.ValuesChunkCnt == shape.ValuesChunks &&
		!layer.Buckets.IsNil() && !layer.KeyStore.IsNil() && !layer.ValueStore.IsNil() &&
		uint64(layer.HashFnId) == config.HashFunction && uint64(layer.KeyEqualFnId) == config.KeyEqualFunction &&
		uint64(layer.CopyKeyFnId) == config.CopyKeyFunction && uint64(layer.UpdateValueFnId) == config.UpdateValueFunction &&
		uint64(layer.PromoteValueFnId) == config.PromoteValueFunction
}

// layerGeometry rounds a configuration's sizes as fwmap_new does, or
// refuses them.
func layerGeometry(config Config) (geometry, error) {
	if config.WorkerCount == 0 {
		return geometry{}, fmt.Errorf("%w: no workers", ErrInvalidConfig)
	}
	index := nextPowerOfTwo(uint64(max(config.IndexSize, minIndexSize)))
	if index > MaxIndexSize {
		return geometry{}, fmt.Errorf(
			"%w: index of %d rounds to %d, above %d", ErrInvalidConfig, config.IndexSize, index, MaxIndexSize,
		)
	}
	extra := uint64(config.ExtraBucketCount)
	if extra > 0 {
		if config.ExtraBucketCount > MaxExtraBucketCount {
			return geometry{}, fmt.Errorf(
				"%w: %d overflow buckets, above %d", ErrInvalidConfig, extra, MaxExtraBucketCount,
			)
		}
		extra = nextPowerOfTwo(extra)
	}

	keysPerChunk := chunkMaxSize / uint64(config.KeySize)
	valuesPerChunk := chunkMaxSize / uint64(config.ValueSize)
	return geometry{
		IndexSize:      uint32(index),
		ExtraSize:      uint32(extra),
		KeysPerChunk:   uint32(keysPerChunk),
		KeysChunks:     uint32((index + keysPerChunk - 1) / keysPerChunk),
		ValuesPerChunk: uint32(valuesPerChunk),
		ValuesChunks:   uint32((index + valuesPerChunk - 1) / valuesPerChunk),
	}, nil
}

// nextPowerOfTwo returns the smallest power of two not below the value,
// one for zero.
func nextPowerOfTwo(value uint64) uint64 {
	if value <= 1 {
		return 1
	}
	return 1 << bits.Len64(value-1)
}

// setDefaults selects the default function of each id the configuration
// leaves zero, as fwmap_config_set_defaults does, the secure random one
// for the seed.
func setDefaults(config *Config) {
	defaults := []struct {
		ID      *uint64
		Default uint64
	}{
		{&config.HashFunction, layout.FwmapHashFnv1a},
		{&config.KeyEqualFunction, layout.FwmapKeyEqualDefault},
		{&config.RandFunction, layout.FwmapRandSecure},
		{&config.CopyKeyFunction, layout.FwmapCopyKeyDefault},
		{&config.UpdateValueFunction, layout.FwmapUpdateValueDefault},
		{&config.PromoteValueFunction, layout.FwmapPromoteValueDefault},
	}
	for _, field := range defaults {
		if *field.ID == layout.FwmapUninitialized {
			*field.ID = field.Default
		}
	}
}

// lcg is the deterministic seed sequence fwmap_rand_lcg draws from:
// it starts at one in every process and advances once a draw.
var lcg = struct {
	sync.Mutex
	State uint64
}{State: 1}

// drawSeed returns the seed a layer without one takes, by the random
// function id.
//
// The secure one reads four bytes of the system's entropy, waiting for it
// to be initialised, as fwmap_rand_secure does: a read a signal interrupts
// is retried, and any other failure or a short read fails the draw.
func drawSeed(randFunction uint64) (uint32, error) {
	switch randFunction {
	case layout.FwmapRandLcg:
		lcg.Lock()
		defer lcg.Unlock()
		lcg.State = lcg.State*1103515245 + 12345
		return uint32(lcg.State), nil
	case layout.FwmapRandSecure:
		var seed [4]byte
		count, err := unix.Getrandom(seed[:], 0)
		for errors.Is(err, unix.EINTR) {
			count, err = unix.Getrandom(seed[:], 0)
		}
		if err != nil {
			return 0, fmt.Errorf("draw a layer seed: %w", err)
		}
		if count != len(seed) {
			return 0, fmt.Errorf("draw a layer seed: read %d of %d bytes", count, len(seed))
		}
		return binary.NativeEndian.Uint32(seed[:]), nil
	default:
		return 0, fmt.Errorf("%w: random function %d", ErrInvalidConfig, randFunction)
	}
}

// NewLayer builds a layer in the memory context, as fwmap_new does.
//
// The configuration is checked and the seed drawn before anything is
// allocated. The header, with a counter block per worker, comes first,
// then the bucket chunk array and each bucket chunk, the overflow
// buckets, the key chunk array and each key chunk, the value chunk array
// and each value chunk; every block but the chunk arrays is zeroed. A
// failed allocation frees what the build took and fails with the
// allocator's out-of-memory error.
func NewLayer(context *layout.MemoryContext, config Config) (*layout.Fwmap, error) {
	setDefaults(&config)
	shape, err := layerGeometry(config)
	if err != nil {
		return nil, err
	}
	seed := config.HashSeed
	if seed == 0 {
		if seed, err = drawSeed(config.RandFunction); err != nil {
			return nil, err
		}
	}

	size := headerSize + counterSize*uintptr(config.WorkerCount)
	layer := (*layout.Fwmap)(shmalloc.ContextAlloc(context, size))
	if layer == nil {
		return nil, fmt.Errorf("allocate a layer header: %w", shmalloc.ErrNoMemory)
	}
	clearBlock(unsafe.Pointer(layer), size)

	layer.KeySize = config.KeySize
	layer.ValueSize = config.ValueSize
	layer.HashSeed = seed
	layer.WorkerCount = config.WorkerCount
	layer.HashFnId = uint8(config.HashFunction)
	layer.KeyEqualFnId = uint8(config.KeyEqualFunction)
	layer.CopyKeyFnId = uint8(config.CopyKeyFunction)
	layer.UpdateValueFnId = uint8(config.UpdateValueFunction)
	layer.PromoteValueFnId = uint8(config.PromoteValueFunction)
	layer.IndexSize = shape.IndexSize
	layer.IndexMask = shape.IndexSize/uint32(layout.FwmapBucketEntries) - 1
	layer.BucketsChunkShift = uint16(bits.OnesCount32(chunkIndexMask))
	layer.ExtraSize = shape.ExtraSize
	// The first overflow bucket stands for none.
	layer.ExtraFreeIdx = 1
	layer.KeysInChunk = min(shape.IndexSize, shape.KeysPerChunk)
	layer.KeysChunkCnt = shape.KeysChunks
	layer.ValuesInChunk = min(shape.IndexSize, shape.ValuesPerChunk)
	layer.ValuesChunkCnt = shape.ValuesChunks

	if err := allocateStores(context, layer); err != nil {
		FreeLayer(context, layer)
		return nil, err
	}
	return layer, nil
}

// allocateStores allocates a layer's buckets and stores in fwmap_new's
// order, leaving the stop point of a failure for the free to find.
func allocateStores(context *layout.MemoryContext, layer *layout.Fwmap) error {
	chunks, ok := shmalloc.AllocArray[shm.Ptr[layout.FwmapBucket]](context, uint64(bucketChunkCount(layer)))
	if !ok {
		return fmt.Errorf("allocate the bucket chunk array: %w", shmalloc.ErrNoMemory)
	}
	layer.Buckets.Set(&chunks[0])
	chunkSize := bucketChunkSize(layer)
	for idx := range chunks {
		chunk := (*layout.FwmapBucket)(shmalloc.ContextAlloc(context, chunkSize))
		chunks[idx].Set(chunk)
		if chunk == nil {
			return fmt.Errorf("allocate bucket chunk %d: %w", idx, shmalloc.ErrNoMemory)
		}
		clearBlock(unsafe.Pointer(chunk), chunkSize)
	}

	if layer.ExtraSize > 0 {
		size := bucketSize * uintptr(layer.ExtraSize)
		extra := (*layout.FwmapBucket)(shmalloc.ContextAlloc(context, size))
		if extra == nil {
			return fmt.Errorf("allocate the overflow buckets: %w", shmalloc.ErrNoMemory)
		}
		clearBlock(unsafe.Pointer(extra), size)
		layer.ExtraBuckets.Set(extra)
	}

	if err := allocateChunks(context, &layer.KeyStore, layer.KeysChunkCnt, layer.IndexSize, layer.KeysInChunk, layer.KeySize); err != nil {
		return fmt.Errorf("allocate the key store: %w", err)
	}
	if err := allocateChunks(context, &layer.ValueStore, layer.ValuesChunkCnt, layer.IndexSize, layer.ValuesInChunk, layer.ValueSize); err != nil {
		return fmt.Errorf("allocate the value store: %w", err)
	}
	return nil
}

// allocateChunks allocates a store's chunk array and its zeroed chunks of
// up to perChunk items, as fwmap_allocate_chunks does; a failed chunk
// leaves a nil entry where the free stops.
func allocateChunks(
	context *layout.MemoryContext,
	store *shm.Ptr[shm.Ptr[byte]],
	count, items, perChunk uint32,
	itemSize uint16,
) error {
	chunks, ok := shmalloc.AllocArray[shm.Ptr[byte]](context, uint64(count))
	if !ok {
		return fmt.Errorf("allocate the chunk array: %w", shmalloc.ErrNoMemory)
	}
	store.Set(&chunks[0])
	for idx := range chunks {
		size := uintptr(min(items, perChunk)) * uintptr(itemSize)
		chunk := (*byte)(shmalloc.ContextAlloc(context, size))
		chunks[idx].Set(chunk)
		if chunk == nil {
			return fmt.Errorf("allocate chunk %d: %w", idx, shmalloc.ErrNoMemory)
		}
		clearBlock(unsafe.Pointer(chunk), size)
		items -= min(items, perChunk)
	}
	return nil
}

// FreeLayer returns a layer and everything it holds to the memory
// context, as fwmap_free does; a nil layer is ignored.
//
// A layer whose build failed part way is freed up to the stop point the
// build left: a chunk array is walked to its first nil entry.
func FreeLayer(context *layout.MemoryContext, layer *layout.Fwmap) {
	if layer == nil {
		return
	}
	if first := layer.Buckets.Get(); first != nil {
		chunks := unsafe.Slice(first, bucketChunkCount(layer))
		chunkSize := bucketChunkSize(layer)
		for idx := range chunks {
			if chunks[idx].IsNil() {
				break
			}
			shmalloc.ContextFree(context, unsafe.Pointer(chunks[idx].Get()), chunkSize)
		}
		shmalloc.FreeArray(context, chunks)
	}
	if !layer.ExtraBuckets.IsNil() {
		shmalloc.ContextFree(context, unsafe.Pointer(layer.ExtraBuckets.Get()), bucketSize*uintptr(layer.ExtraSize))
	}
	freeChunks(context, &layer.KeyStore, layer.KeysChunkCnt, layer.IndexSize, layer.KeysInChunk, layer.KeySize)
	freeChunks(context, &layer.ValueStore, layer.ValuesChunkCnt, layer.IndexSize, layer.ValuesInChunk, layer.ValueSize)
	shmalloc.ContextFree(context, unsafe.Pointer(layer), headerSize+counterSize*uintptr(layer.WorkerCount))
}

// freeChunks returns a store's chunks, up to the first nil entry, and its
// chunk array.
func freeChunks(
	context *layout.MemoryContext,
	store *shm.Ptr[shm.Ptr[byte]],
	count, items, perChunk uint32,
	itemSize uint16,
) {
	first := store.Get()
	if first == nil {
		return
	}
	chunks := unsafe.Slice(first, count)
	for idx := range chunks {
		if chunks[idx].IsNil() {
			break
		}
		shmalloc.ContextFree(context, unsafe.Pointer(chunks[idx].Get()), uintptr(min(items, perChunk))*uintptr(itemSize))
		items -= min(items, perChunk)
	}
	shmalloc.FreeArray(context, chunks)
}

// bucketChunkCount returns how many chunks a layer's index takes.
func bucketChunkCount(layer *layout.Fwmap) uint32 {
	return layer.IndexMask>>layer.BucketsChunkShift + 1
}

// bucketChunkSize returns the bytes of one of a layer's bucket chunks.
func bucketChunkSize(layer *layout.Fwmap) uintptr {
	return bucketSize * uintptr(layer.IndexMask&chunkIndexMask+1)
}

// clearBlock zeroes size bytes from the block.
func clearBlock(block unsafe.Pointer, size uintptr) {
	clear(unsafe.Slice((*byte)(block), size))
}

// Key returns the key slot of an index in a layer, as fwmap_get_key does,
// or nil for an index past it.
func Key(layer *layout.Fwmap, idx uint32) unsafe.Pointer {
	return item(&layer.KeyStore, layer.IndexSize, layer.KeysInChunk, layer.KeySize, idx)
}

// Value returns the value slot of an index in a layer, as fwmap_get_value
// does, or nil for an index past it.
func Value(layer *layout.Fwmap, idx uint32) unsafe.Pointer {
	return item(&layer.ValueStore, layer.IndexSize, layer.ValuesInChunk, layer.ValueSize, idx)
}

// item returns the slot of an index in a store of chunks of perChunk
// items.
func item(store *shm.Ptr[shm.Ptr[byte]], size, perChunk uint32, itemSize uint16, idx uint32) unsafe.Pointer {
	if idx >= size {
		return nil
	}
	chunk := unsafe.Slice(store.Get(), idx/perChunk+1)[idx/perChunk].Get()
	return unsafe.Add(unsafe.Pointer(chunk), uintptr(idx%perChunk)*uintptr(itemSize))
}
