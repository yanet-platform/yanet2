//go:build linux && (amd64 || arm64)

package registry

import (
	"math/bits"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// KeyReader returns the stored key without its terminating zero.
type KeyReader func(value uint32) []byte

func strValues(index *layout.StrIndex) []uint32 {
	return Slice(index.Values.Get(), uint64(index.Capacity))
}

// strSlot returns the first slot a key probes.
func strSlot[Key string | []byte](index *layout.StrIndex, key Key) uint32 {
	return uint32(FNV1a(key, 0)) % index.Capacity
}

// StrInit prepares an empty string index, as str_index_init does.
func StrInit(index *layout.StrIndex, context *layout.MemoryContext) {
	index.MemoryContext.Set(context)
	index.Values.Set(nil)
	index.Capacity = 0
	index.Size = 0
}

// StrFini frees a string index's slots, leaving its counts, as
// str_index_fini does.
func StrFini(index *layout.StrIndex) {
	values := strValues(index)
	if values == nil {
		return
	}
	shmalloc.FreeArray(index.MemoryContext.Get(), values)
	index.Values.Set(nil)
}

// StrLookup returns the value stored under a key, or Invalid.
func StrLookup(index *layout.StrIndex, key string, keySize int, read KeyReader) uint32 {
	if index.Capacity == 0 {
		return Invalid
	}
	values := strValues(index)
	want := FieldKey(key, keySize)
	slot := strSlot(index, want)
	for values[slot] != Invalid && string(read(values[slot])) != want {
		slot = (slot + 1) % index.Capacity
	}
	return values[slot]
}

// StrPlace stores a new key in an index with room reserved for it.
func StrPlace(index *layout.StrIndex, key string, keySize int, value uint32) {
	strPlace(index, FieldKey(key, keySize), value)
}

// strPlace hashes an already sized key directly, including the borrowed
// bytes of an existing name when the index grows.
func strPlace[Key string | []byte](index *layout.StrIndex, key Key, value uint32) {
	values := strValues(index)
	slot := strSlot(index, key)
	for values[slot] != Invalid {
		slot = (slot + 1) % index.Capacity
	}
	values[slot] = value
	index.Size++
}

// StrReserve makes room for a total number of entries, leaving the index
// untouched on failure.
//
// Round up to the capacity reached by successive doublings from two
// entries, keeping at most a quarter of the slots occupied.
func StrReserve(index *layout.StrIndex, count uint64, read KeyReader) bool {
	if count <= uint64(index.Capacity)/sparseFactor {
		return true
	}
	if count > maxIndexCapacity {
		return false
	}
	capacity := uint64(sparseFactor) << bits.Len64(max(count, 2)-1)
	if capacity > Invalid {
		return false
	}
	context := index.MemoryContext.Get()
	fresh, ok := shmalloc.AllocArray[uint32](context, capacity)
	if !ok {
		return false
	}
	for idx := range fresh {
		fresh[idx] = Invalid
	}
	old := strValues(index)
	index.Values.Set(&fresh[0])
	index.Capacity = uint32(capacity)
	index.Size = 0
	for _, value := range old {
		if value != Invalid {
			strPlace(index, read(value), value)
		}
	}
	shmalloc.FreeArray(context, old)
	return true
}
