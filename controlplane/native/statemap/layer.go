//go:build linux && (amd64 || arm64)

// Package statemap builds and frees the layers of the dataplane's state
// maps and grows and reclaims their layer chains, without cgo, as
// lib/statemap does.
//
// A layer owns three virtual slices for buckets, keys and values, plus
// one counter block per worker. Overflow buckets follow the index in
// the same slice. A table has one chain of layers, newest first, and
// another of stale layers awaiting release. The layer's functions are
// named by their registry ids, which the dataplane resolves itself.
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
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	headerSize  = unsafe.Sizeof(layout.Fwmap{})
	bucketSize  = unsafe.Sizeof(layout.FwmapBucket{})
	counterSize = unsafe.Sizeof(layout.FwmapCounter{})
	// minIndexSize is the smallest index a layer takes.
	minIndexSize = 16
	// MaxIndexSize is the largest index a layer takes once rounded up to
	// a power of two: half the 32-bit space bounds how far the dataplane's
	// key cursor can overrun it.
	MaxIndexSize = 1 << 30
	// MaxExtraBucketCount preserves the overflow limit of fwmap_new.
	MaxExtraBucketCount = uint32(shmalloc.MaxSize / uint64(bucketSize))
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
	// PageSize is the backing file page size. Standalone layers use zero.
	PageSize         uint64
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
	IndexSize uint32
	ExtraSize uint32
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

	if config.KeySize == 0 || config.ValueSize == 0 {
		return geometry{}, fmt.Errorf("%w: empty key or value", ErrInvalidConfig)
	}
	return geometry{IndexSize: uint32(index), ExtraSize: uint32(extra)}, nil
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
// allocated. A failed allocation frees the header, all stores and the
// overflow buckets, including any partially allocated store.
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
	layer.Vmaps.PageSize = config.PageSize
	layer.ExtraSize = shape.ExtraSize
	// The first overflow bucket stands for none.
	layer.ExtraFreeIdx = 1

	if err := allocateStores(context, layer); err != nil {
		FreeLayer(context, layer)
		return nil, err
	}
	return layer, nil
}

// allocateStores puts overflow buckets immediately after the hash index.
func allocateStores(context *layout.MemoryContext, layer *layout.Fwmap) error {
	if err := sdk.BuildRecordStore(context, &layer.Vmaps, &layer.Buckets, layer.IndexMask+1+layer.ExtraSize, uint32(bucketSize)); err != nil {
		return fmt.Errorf("allocate the bucket index: %w", err)
	}
	if err := sdk.BuildRecordStore(context, &layer.Vmaps, &layer.KeyStore, layer.IndexSize, uint32(layer.KeySize)); err != nil {
		return fmt.Errorf("allocate the key store: %w", err)
	}
	if err := sdk.BuildRecordStore(context, &layer.Vmaps, &layer.ValueStore, layer.IndexSize, uint32(layer.ValueSize)); err != nil {
		return fmt.Errorf("allocate the value store: %w", err)
	}
	return nil
}

// FreeLayer returns an unmounted layer and all its backing extents.
func FreeLayer(context *layout.MemoryContext, layer *layout.Fwmap) {
	if layer == nil {
		return
	}
	for _, store := range []*layout.ShmVmapDesc{&layer.Buckets, &layer.KeyStore, &layer.ValueStore} {
		sdk.FreeVSlice(context, (*shm.VSlice[byte])(unsafe.Pointer(store)))
	}
	shmalloc.ContextFree(context, unsafe.Pointer(layer), headerSize+counterSize*uintptr(layer.WorkerCount))
}

// clearBlock zeroes size bytes from the block.
func clearBlock(block unsafe.Pointer, size uintptr) {
	clear(unsafe.Slice((*byte)(block), size))
}
