package shm_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// sliceBlock is a flat slice's descriptor beside the values it may hold.
type sliceBlock struct {
	slice  shm.Slice[uint32]
	values [3]uint32
}

// Test_Slice_Elements verifies that a slice gives exactly the values its
// descriptor counts, in place, and none when it is empty.
func Test_Slice_Elements(t *testing.T) {
	t.Run("values in place", func(t *testing.T) {
		block := sliceBlock{values: [3]uint32{7, 8, 9}}
		block.slice.Ptr.Set(&block.values[0])
		block.slice.Len = 2

		elements := block.slice.Elements()

		require.Equal(t, []uint32{7, 8}, elements)
		require.Same(t, &block.values[0], &elements[0])
	})
	t.Run("empty descriptor", func(t *testing.T) {
		var block sliceBlock

		require.Empty(t, block.slice.Elements())
	})
}

// Test_Containers_SDKLayout verifies that each container has the size and
// field offsets of the SDK type shmgen maps to it, whatever its element.
func Test_Containers_SDKLayout(t *testing.T) {
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"box size", unsafe.Sizeof(shm.Box[[3]byte]{}), 8},
		{"slice size", unsafe.Sizeof(shm.Slice[[3]byte]{}), 16},
		{"slice length", unsafe.Offsetof(shm.Slice[[3]byte]{}.Len), 8},
		{"per-worker size", unsafe.Sizeof(shm.PerWorker[[3]byte]{}), 16},
		{"per-worker workers", unsafe.Offsetof(shm.PerWorker[[3]byte]{}.Workers), 8},
		{"per-worker slice size", unsafe.Sizeof(shm.PerWorkerSlice[[3]byte]{}), 24},
		{"per-worker slice workers", unsafe.Offsetof(shm.PerWorkerSlice[[3]byte]{}.Workers), 8},
		{"per-worker slice length", unsafe.Offsetof(shm.PerWorkerSlice[[3]byte]{}.Len), 16},
		{"vmap extent size", unsafe.Sizeof(shm.VMapExtent{}), 16},
		{"vmap extent block", unsafe.Offsetof(shm.VMapExtent{}.Block), 0},
		{"vmap extent bytes", unsafe.Offsetof(shm.VMapExtent{}.Bytes), 8},
		{"vmap extent count", unsafe.Offsetof(shm.VMapExtent{}.ExtentCount), 12},
		{"vslice size", unsafe.Sizeof(shm.VSlice[[3]byte]{}), 40},
		{"vslice next", unsafe.Offsetof(shm.VSlice[[3]byte]{}.Next), 0},
		{"vslice back", unsafe.Offsetof(shm.VSlice[[3]byte]{}.Back), 8},
		{"vslice extents", unsafe.Offsetof(shm.VSlice[[3]byte]{}.Extents), 16},
		{"vslice elem len", unsafe.Offsetof(shm.VSlice[[3]byte]{}.ElemLen), 24},
		{"vslice abs view", unsafe.Offsetof(shm.VSlice[[3]byte]{}.AbsView), 32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.got)
		})
	}
}
