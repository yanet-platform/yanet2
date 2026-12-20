//go:build linux && (amd64 || arm64)

package zone_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// craftedStorage returns a storage image of one instance whose dataplane
// zone carries this build's ready magic and points at a zeroed
// control-plane zone right behind it, and that dataplane zone.
//
// The image maps tail more zeroed bytes after the instance, starting at its
// 8-byte aligned end.
func craftedStorage(tail uintptr) ([]byte, *layout.DpConfig) {
	dpSize := (unsafe.Sizeof(layout.DpConfig{}) + 7) &^ 7
	instanceSize := (dpSize + unsafe.Sizeof(layout.CpConfig{}) + 7) &^ 7
	words := make([]uint64, (instanceSize+tail+7)/8)
	data := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(words)*8)

	dp := (*layout.DpConfig)(unsafe.Pointer(&data[0]))
	dp.InstanceCount = 1
	dp.StorageSize = uint64(instanceSize)
	dp.CpConfig.Set((*layout.CpConfig)(unsafe.Pointer(&data[dpSize])))
	dp.ReadyMagic = layout.DpConfigReadyMagic
	return data, dp
}

// Test_Storage_ReadyMagic verifies that only a dataplane marked ready with
// the magic this build was generated with is attached; any other is
// refused as not ready or as another version, naming both versions.
func Test_Storage_ReadyMagic(t *testing.T) {
	const abiMask = uint64(0xffff) << 16
	want := layout.DpConfigReadyMagic
	otherABI := want&^abiMask | uint64(layout.ModuleABIVersion+1)<<16

	cases := []struct {
		name    string
		magic   uint64
		wantErr error
		message string
	}{
		{"matching dataplane", want, nil, ""},
		{"zeroed storage", 0, zone.ErrNotReady, ""},
		{"foreign high word", want ^ 1<<32, zone.ErrNotReady, ""},
		{
			"other module ABI version", otherABI, zone.ErrVersionMismatch,
			fmt.Sprintf("ABI version %d, this build reads %d", layout.ModuleABIVersion+1, layout.ModuleABIVersion),
		},
		{
			"other layout counter", want ^ 1, zone.ErrVersionMismatch,
			fmt.Sprintf("layout counter %d, this build reads %d", (want^1)&0xffff, want&0xffff),
		},
		{
			"equal-length chunk descriptor", 0xDEAD10CC003B0012, zone.ErrVersionMismatch,
			fmt.Sprintf("ABI version 59, this build reads %d", layout.ModuleABIVersion),
		},
		{
			"magic from before the ABI was carried", 0xDEAD10CC0000000F, zone.ErrVersionMismatch,
			fmt.Sprintf("ABI version 0, this build reads %d", layout.ModuleABIVersion),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, dp := craftedStorage(0)
			dp.ReadyMagic = tc.magic
			storage, err := zone.FromMemory(data)
			if tc.wantErr == nil {
				require.NoError(t, err)
				require.Len(t, storage.Instances, 1)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// Test_Storage_ReadyMagicCarriesABIVersion verifies that the magic this
// build expects carries the module ABI version it was generated with, so
// an ABI bump changes the magic.
func Test_Storage_ReadyMagicCarriesABIVersion(t *testing.T) {
	require.Equal(t, uint64(layout.ModuleABIVersion), layout.DpConfigReadyMagic>>16&0xffff)
}

// Test_Storage_RefusesMalformedInstances verifies that a storage whose
// instances do not fit it, or that declares none, is refused rather than
// read.
func Test_Storage_RefusesMalformedInstances(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(data []byte, dp *layout.DpConfig) []byte
		message string
	}{
		{
			"zero instance count",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.InstanceCount = 0
				return data
			},
			"declares no instances",
		},
		{
			"second instance outside the storage",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.InstanceCount = 2
				return data
			},
			"instance 1 at offset",
		},
		{
			"control-plane zone outside the mapping",
			func(data []byte, _ *layout.DpConfig) []byte {
				return data[:unsafe.Sizeof(layout.DpConfig{})]
			},
			"control-plane zone outside the storage",
		},
		{
			"control-plane zone missing",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.CpConfig.Set(nil)
				return data
			},
			"control-plane zone outside the storage",
		},
		{
			"zero storage size",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.StorageSize = 0
				return data
			},
			"zero storage size",
		},
		{
			"storage too short for the dataplane zone",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.StorageSize = 8
				return data
			},
			"cannot hold its dataplane zone",
		},
		{
			"control-plane zone outside the instance",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.StorageSize = uint64(uintptr(unsafe.Pointer(dp.CpConfig.Get())) - uintptr(unsafe.Pointer(&data[0])))
				return data
			},
			"control-plane zone outside the instance",
		},
		{
			"storage size past the mapping",
			func(data []byte, dp *layout.DpConfig) []byte {
				dp.StorageSize = uint64(len(data)) + 8
				return data
			},
			"runs past the mapping",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, dp := craftedStorage(0)
			_, err := zone.FromMemory(tc.corrupt(data, dp))
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// Test_Storage_ReadsEveryInstance verifies that a storage of three
// instances laid out back to back exposes each one at its own offset, with
// its own control-plane zone.
func Test_Storage_ReadsEveryInstance(t *testing.T) {
	const count = 3
	single, _ := craftedStorage(0)
	instanceSize := len(single)
	data, first := craftedStorage(uintptr((count - 1) * instanceSize))
	first.InstanceCount = count
	// Relative pointers keep each copy's control-plane zone its own.
	for idx := 1; idx < count; idx++ {
		copy(data[idx*instanceSize:], data[:instanceSize])
	}

	storage, err := zone.FromMemory(data)
	require.NoError(t, err)

	require.Len(t, storage.Instances, count)
	for idx, instance := range storage.Instances {
		dp := unsafe.Pointer(&data[idx*instanceSize])
		require.Equal(t, idx, instance.Index)
		require.Equal(t, dp, unsafe.Pointer(instance.Dp), "instance %d dataplane zone", idx)
		cp := uintptr(unsafe.Pointer(instance.Cp))
		require.True(t, cp > uintptr(dp) && cp < uintptr(dp)+uintptr(instanceSize),
			"instance %d control-plane zone outside the instance", idx,
		)
	}
}

// Test_Storage_Attach verifies that a storage file is mapped and read as
// the memory it holds, that a file too short for a dataplane zone is
// refused, and that closing twice is harmless.
func Test_Storage_Attach(t *testing.T) {
	data, _ := craftedStorage(0)
	cases := []struct {
		name    string
		size    int
		message string
	}{
		{"whole storage", len(data), ""},
		{"empty file before sizing", 0, "is empty"},
		{"truncated inside the dataplane zone", int(unsafe.Sizeof(layout.DpConfig{})) - 1, "cannot hold a dataplane zone"},
		{"truncated before the control-plane zone", int(unsafe.Sizeof(layout.DpConfig{})), "control-plane zone outside the storage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "yanet")
			require.NoError(t, os.WriteFile(path, data[:tc.size], 0o600))
			storage, err := zone.Attach(path)
			if tc.message != "" {
				require.ErrorContains(t, err, tc.message)
				if tc.size == 0 {
					require.ErrorIs(t, err, zone.ErrNotReady)
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, storage.Instances, 1)
			require.NoError(t, storage.Close())
			require.NoError(t, storage.Close())
		})
	}
}

// Test_Storage_ProducersKeepPlacement verifies that the storage the
// dataplane test harness lays out keeps the zone placement the reader
// assumes instead of checking: the control-plane zone after the dataplane
// zone and inside the instance, both aligned for their structures.
func Test_Storage_ProducersKeepPlacement(t *testing.T) {
	instance := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}}).Instance()

	dp := uintptr(unsafe.Pointer(instance.Dp))
	cp := uintptr(unsafe.Pointer(instance.Cp))
	end := dp + uintptr(instance.Dp.StorageSize)
	require.Zero(t, dp%unsafe.Alignof(layout.DpConfig{}), "dataplane zone misaligned")
	require.Zero(t, cp%unsafe.Alignof(layout.CpConfig{}), "control-plane zone misaligned")
	require.GreaterOrEqual(t, cp, dp+unsafe.Sizeof(layout.DpConfig{}), "zones overlap")
	require.LessOrEqual(t, cp+unsafe.Sizeof(layout.CpConfig{}), end, "control-plane zone past the instance")
}

// Test_Instance_MapExtents_StitchesOutOfOrderPages verifies that attaching
// keeps the backing file descriptor open, so an instance stitches
// discontiguous page-aligned extents into one view that writes through to
// them, in list order whether or not neighbours share one mapping.
func Test_Instance_MapExtents_StitchesOutOfOrderPages(t *testing.T) {
	const pageSize = 4096
	const totalSize = 8 * pageSize
	cases := []struct {
		name  string
		pages []int
	}{
		{"pages apart", []int{4, 2}},
		{"a run then a page apart", []int{2, 3, 5}},
		{"adjacent pages listed backwards", []int{3, 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "yanet-vmap")
			file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
			require.NoError(t, err)
			require.NoError(t, file.Truncate(totalSize))
			raw, err := unix.Mmap(int(file.Fd()), 0, totalSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, unix.Munmap(raw))
				require.NoError(t, file.Close())
			})

			dp := (*layout.DpConfig)(unsafe.Pointer(&raw[0]))
			cp := (*layout.CpConfig)(unsafe.Pointer(&raw[pageSize]))
			dp.InstanceCount = 1
			dp.StorageSize = totalSize
			dp.CpConfig.Set(cp)
			dp.VmapPageSize = pageSize
			dp.ReadyMagic = layout.DpConfigReadyMagic

			// Mark the first and last byte of every data page with its index.
			for page := 2; page < 7; page++ {
				raw[page*pageSize] = byte(0x10 * page)
				raw[page*pageSize+pageSize-1] = byte(0x10*page + 1)
			}

			storage, err := zone.Attach(path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, storage.Close()) })

			// Point the extents inside the attached instance's own mapping.
			instance := storage.Instances[0]
			memory := unsafe.Slice((*byte)(unsafe.Pointer(instance.Dp)), totalSize)
			extents := unsafe.Slice((*layout.ShmVmapExtent)(unsafe.Pointer(&memory[7*pageSize])), len(tc.pages))
			for idx, page := range tc.pages {
				extents[idx].Block.Set(&memory[page*pageSize])
				extents[idx].Bytes = pageSize
			}
			region, err := instance.MapExtents(extents)
			require.NoError(t, err)
			bytes := region.Bytes()
			require.Len(t, bytes, len(tc.pages)*pageSize)
			for idx, page := range tc.pages {
				require.Equal(t, byte(0x10*page), bytes[idx*pageSize], "extent %d", idx)
				require.Equal(t, byte(0x10*page+1), bytes[idx*pageSize+pageSize-1], "extent %d", idx)
				bytes[idx*pageSize+7] = byte(0xA0 + idx)
				require.Equal(t, byte(0xA0+idx), raw[page*pageSize+7], "extent %d", idx)
			}
			require.NoError(t, region.Close())
		})
	}
}
