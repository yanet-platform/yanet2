package shm_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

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
		{"chunks size", unsafe.Sizeof(shm.Chunks[[3]byte]{}), 24},
		{"chunks table", unsafe.Offsetof(shm.Chunks[[3]byte]{}.Table), 0},
		{"chunks length", unsafe.Offsetof(shm.Chunks[[3]byte]{}.Len), 8},
		{"chunks width", unsafe.Offsetof(shm.Chunks[[3]byte]{}.ChunkLen), 16},
		{"vmap extent size", unsafe.Sizeof(shm.VMapExtent{}), 16},
		{"vmap extent block", unsafe.Offsetof(shm.VMapExtent{}.Block), 0},
		{"vmap extent bytes", unsafe.Offsetof(shm.VMapExtent{}.Bytes), 8},
		{"vslice size", unsafe.Sizeof(shm.VSlice[[3]byte]{}), 40},
		{"vslice next", unsafe.Offsetof(shm.VSlice[[3]byte]{}.Next), 0},
		{"vslice extents", unsafe.Offsetof(shm.VSlice[[3]byte]{}.Extents), 8},
		{"vslice extent count", unsafe.Offsetof(shm.VSlice[[3]byte]{}.ExtentCount), 16},
		{"vslice total bytes", unsafe.Offsetof(shm.VSlice[[3]byte]{}.TotalBytes), 24},
		{"vslice elem len", unsafe.Offsetof(shm.VSlice[[3]byte]{}.ElemLen), 32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.got)
		})
	}
}

// Test_Chunks_ChunkCount verifies that the count covers a short last block
// and that no values take no block, whatever the width.
func Test_Chunks_ChunkCount(t *testing.T) {
	for _, tc := range []struct {
		length, width, want uint64
	}{
		{0, 0, 0},
		{0, 3, 0},
		{2, 3, 1},
		{6, 3, 2},
		{8, 3, 3},
	} {
		field := shm.Chunks[byte]{Len: tc.length, ChunkLen: tc.width}
		require.Equal(t, tc.want, field.ChunkCount(), "%d values by %d", tc.length, tc.width)
	}
}
