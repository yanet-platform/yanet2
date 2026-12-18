//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"fmt"
	"math"
	"os"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// element104 is a non-power-of-two payload that straddles 4 KiB and 2 MiB
// backing block boundaries.
type element104 [104]byte

// element152 is a second non-power-of-two payload matching flow table entries
// that straddle backing block boundaries.
type element152 [152]byte

// vsliceFixture holds an in-memory shared-memory zone backed by a file so unit
// tests can exercise both zero-init builds and scoped multi-extent mapping.
type vsliceFixture struct {
	file      *os.File
	data      []byte
	storage   *zone.Storage
	instance  *zone.Instance
	allocator *layout.BlockAllocator
	context   *layout.MemoryContext
	entity    *layout.CpEntity
	agent     *layout.Agent
}

// newVsliceFixture creates a file-backed synthetic storage image with a live
// allocator, agent, and entity ready for VSlice tests.
func newVsliceFixture(t *testing.T, totalBytes int64, pageSize uint64, vmaBudget uint64) *vsliceFixture {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "vslice-*")
	require.NoError(t, err)
	require.NoError(t, file.Truncate(totalBytes))

	data, err := unix.Mmap(
		int(file.Fd()),
		0,
		int(totalBytes),
		unix.PROT_READ|unix.PROT_WRITE,
		unix.MAP_SHARED,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, unix.Munmap(data))
		require.NoError(t, file.Close())
	})

	dpSize := (unsafe.Sizeof(layout.DpConfig{}) + 4095) &^ 4095
	cpOffset := dpSize
	cpSize := (unsafe.Sizeof(layout.CpConfig{}) + 4095) &^ 4095
	agentOffset := cpOffset + cpSize
	agentSize := (unsafe.Sizeof(layout.Agent{}) + 4095) &^ 4095
	entityOffset := agentOffset + agentSize
	entitySize := (unsafe.Sizeof(layout.CpEntity{}) + 4095) &^ 4095
	arenaOffset := (entityOffset + entitySize + 4095) &^ 4095
	require.Less(t, arenaOffset, uintptr(totalBytes))

	dp := (*layout.DpConfig)(unsafe.Pointer(&data[0]))
	cp := (*layout.CpConfig)(unsafe.Pointer(&data[cpOffset]))
	agentView := (*layout.Agent)(unsafe.Pointer(&data[agentOffset]))
	entity := (*layout.CpEntity)(unsafe.Pointer(&data[entityOffset]))

	dp.InstanceCount = 1
	dp.StorageSize = uint64(totalBytes)
	dp.CpConfig.Set(cp)
	dp.VmapPageSize = pageSize
	dp.VmapVmaBudget = vmaBudget
	dp.ReadyMagic = layout.DpConfigReadyMagic

	agentView.DpConfig.Set(dp)
	agentView.CpConfig.Set(cp)
	shmalloc.Init(&agentView.BlockAllocator)
	shmalloc.ContextInit(&agentView.MemoryContext, "vslice-agent", &agentView.BlockAllocator)
	shmalloc.PutArena(
		&agentView.BlockAllocator,
		unsafe.Pointer(&data[arenaOffset]),
		uintptr(totalBytes)-arenaOffset,
	)

	entity.Agent.Set(agentView)
	shmalloc.ContextInitFrom(&entity.MemoryContext, &agentView.MemoryContext, "vslice-entity")

	storage, err := zone.FromMemoryWithFile(data, file)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })

	return &vsliceFixture{
		file:      file,
		data:      data,
		storage:   storage,
		instance:  storage.Instances[0],
		allocator: &agentView.BlockAllocator,
		context:   &entity.MemoryContext,
		entity:    entity,
		agent:     agentView,
	}
}

// allocVSlice allocates a VSlice descriptor slot inside the fixture's storage
// so relative pointers inside the descriptor stay within the mapped file.
func allocVSlice[T any](t *testing.T, fixture *vsliceFixture) *shm.VSlice[T] {
	t.Helper()
	slot := shmalloc.AllocNode[shm.VSlice[T]](fixture.context, 0)
	require.NotNil(t, slot)
	*slot = shm.VSlice[T]{}
	return slot
}

// countFileVMAs counts virtual memory areas in /proc/self/maps backed by the
// given file's inode.
func countFileVMAs(t testing.TB, file *os.File) int {
	t.Helper()
	var stat unix.Stat_t
	require.NoError(t, unix.Fstat(int(file.Fd()), &stat))
	maps, err := os.ReadFile("/proc/self/maps")
	require.NoError(t, err)
	count := 0
	for line := range strings.SplitSeq(string(maps), "\n") {
		var start, end uintptr
		var offset, inode uint64
		var permissions, device string
		if parsed, _ := fmt.Sscanf(line, "%x-%x %s %x %s %d", &start, &end, &permissions, &offset, &device, &inode); parsed != 6 {
			continue
		}
		if inode == stat.Ino {
			count++
		}
	}
	return count
}

// hasFileVMAOverlapping reports whether any mapping in /proc/self/maps backed
// by the given file overlaps the half-open address range.
func hasFileVMAOverlapping(t testing.TB, file *os.File, start, end uintptr) bool {
	t.Helper()
	var stat unix.Stat_t
	require.NoError(t, unix.Fstat(int(file.Fd()), &stat))
	maps, err := os.ReadFile("/proc/self/maps")
	require.NoError(t, err)
	for line := range strings.SplitSeq(string(maps), "\n") {
		var vmaStart, vmaEnd uintptr
		var offset, inode uint64
		var permissions, device string
		if parsed, _ := fmt.Sscanf(line, "%x-%x %s %x %s %d", &vmaStart, &vmaEnd, &permissions, &offset, &device, &inode); parsed != 6 {
			continue
		}
		if inode == stat.Ino && vmaStart < end && start < vmaEnd {
			return true
		}
	}
	return false
}

// Test_BuildZeroedVSlice_EmptyAndSingleExtent verifies that empty descriptors
// allocate nothing and single-extent descriptors stay unlinked from the owning
// entity and expose linear shared memory with zero mmap calls.
func Test_BuildZeroedVSlice_EmptyAndSingleExtent(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096, 1024)
	freeBefore := shmalloc.FreeSize(fixture.allocator)
	vmasBefore := countFileVMAs(t, fixture.file)

	emptyField := allocVSlice[element104](t, fixture)
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, emptyField, 0))
	require.True(t, emptyField.Extents.IsNil())
	require.Zero(t, emptyField.ExtentCount)
	require.Zero(t, emptyField.TotalBytes)
	require.Zero(t, emptyField.ElemLen)
	require.True(t, fixture.entity.Vmaps.IsNil())
	require.Zero(t, fixture.entity.VmapId)
	require.Zero(t, fixture.entity.VmapExtentCount)

	emptyView, err := sdk.MapVSlice(fixture.instance, emptyField)
	require.NoError(t, err)
	require.Empty(t, emptyView.Slice())
	require.Equal(t, vmasBefore, countFileVMAs(t, fixture.file))
	require.NoError(t, emptyView.Close())

	singleField := allocVSlice[element104](t, fixture)
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, singleField, 10))
	require.EqualValues(t, 1, singleField.ExtentCount)
	require.EqualValues(t, 10*104, singleField.TotalBytes)
	require.EqualValues(t, 10, singleField.ElemLen)
	require.True(t, fixture.entity.Vmaps.IsNil())
	require.Zero(t, fixture.entity.VmapId)
	require.Zero(t, fixture.entity.VmapExtentCount)

	view, err := sdk.MapVSlice(fixture.instance, singleField)
	require.NoError(t, err)
	require.Equal(t, vmasBefore, countFileVMAs(t, fixture.file), "single-extent map must issue zero mmap calls")
	items := view.Slice()
	require.Len(t, items, 10)
	require.Equal(t, unsafe.Pointer(singleField.Extents.Get().Block.Get()), unsafe.Pointer(&items[0]))
	for idx := range items {
		require.Equal(t, element104{}, items[idx])
	}
	items[7][55] = 0xAB
	require.NoError(t, view.Close())
	require.NoError(t, view.Close())

	raw := unsafe.Slice(singleField.Extents.Get().Block.Get(), singleField.TotalBytes)
	require.Equal(t, byte(0xAB), raw[7*104+55])

	require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, singleField))
	require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, singleField))
	require.True(t, singleField.Extents.IsNil())
	shmalloc.FreeNode(fixture.context, singleField, 0)
	shmalloc.FreeNode(fixture.context, emptyField, 0)
	require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
}

// Test_BuildZeroedVSlice_SplitPolicy verifies that a request takes one
// unlinked block when splitting cannot save a page or the dataplane maps no
// multi-extent slices, and splits into linked power-of-two extents of whole
// pages otherwise, charging the allocator exactly its blocks and table.
func Test_BuildZeroedVSlice_SplitPolicy(t *testing.T) {
	const page = 4096
	cases := []struct {
		name        string
		pageSize    uint64
		budget      uint64
		rawBytes    uint64
		wantExtents []uint64
		wantCharge  uintptr
	}{
		{"split saves a page", page, 1024, 5*page + page/2, []uint64{4 * page, 2 * page}, 6*page + 32},
		{"split saves nothing", page, 1024, 3*page + page/2, []uint64{3*page + page/2}, 4*page + 16},
		{"request fits a page", page, 1024, page / 2, []uint64{page / 2}, page/2 + 16},
		{"dataplane maps no extents", 1 << 30, 0, 5*page + page/2, []uint64{5*page + page/2}, 8*page + 16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 256<<10, tc.pageSize, tc.budget)
			field := allocVSlice[byte](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)
			freeBefore := shmalloc.FreeSize(fixture.allocator)

			require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, field, tc.rawBytes))
			require.Equal(t, freeBefore-tc.wantCharge, shmalloc.FreeSize(fixture.allocator))
			require.EqualValues(t, len(tc.wantExtents), field.ExtentCount)
			require.Equal(t, tc.rawBytes, field.ElemLen)
			extents := unsafe.Slice(field.Extents.Get(), field.ExtentCount)
			var total uint64
			for idx, want := range tc.wantExtents {
				require.Equal(t, want, extents[idx].Bytes, "extent %d", idx)
				total += want
			}
			require.Equal(t, total, field.TotalBytes)

			if len(tc.wantExtents) > 1 {
				require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(field)), fixture.entity.Vmaps.Get())
				require.EqualValues(t, 1, fixture.entity.VmapId)
				require.EqualValues(t, len(tc.wantExtents), fixture.entity.VmapExtentCount)
			} else {
				require.True(t, fixture.entity.Vmaps.IsNil())
				require.Zero(t, fixture.entity.VmapId)
				require.Zero(t, fixture.entity.VmapExtentCount)
			}

			require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, field))
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_BuildZeroedVSlice_MultiExtentAndMapVSlice verifies that non-power-of-two
// elements straddling extent boundaries register with the owning entity, map
// contiguously, stay visible in linear shared memory, and leave no leaked
// mappings after close.
func Test_BuildZeroedVSlice_MultiExtentAndMapVSlice(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096, 1024)
	vmasBefore := countFileVMAs(t, fixture.file)

	field := allocVSlice[element152](t, fixture)
	defer shmalloc.FreeNode(fixture.context, field, 0)

	// 188 * 152 = 28576 bytes round to seven pages, which split into 16, 8
	// and 4 KiB extents instead of one 32 KiB block.
	const count = 188
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, field, count))
	require.EqualValues(t, 3, field.ExtentCount)
	require.EqualValues(t, 7*4096, field.TotalBytes)
	require.EqualValues(t, count, field.ElemLen)
	require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(field)), fixture.entity.Vmaps.Get())
	require.EqualValues(t, 1, fixture.entity.VmapId)
	require.EqualValues(t, 3, fixture.entity.VmapExtentCount)

	view, err := sdk.MapVSlice(fixture.instance, field)
	require.NoError(t, err)
	items := view.Slice()
	require.Len(t, items, count)

	mappedStart := uintptr(unsafe.Pointer(&items[0]))
	mappedEnd := mappedStart + uintptr(field.TotalBytes)
	require.True(t, hasFileVMAOverlapping(t, fixture.file, mappedStart, mappedEnd))

	for idx := range items {
		require.Equal(t, element152{}, items[idx])
		for pos := range items[idx] {
			items[idx][pos] = byte((idx*17 + pos*7 + 3) & 0xff)
		}
	}

	require.NoError(t, view.Close())
	require.NoError(t, view.Close())
	require.False(t, hasFileVMAOverlapping(t, fixture.file, mappedStart, mappedEnd), "temporary VMA leaked after Close")
	require.Equal(t, vmasBefore, countFileVMAs(t, fixture.file))

	// Reconstruct the linear bytes extent-by-extent and confirm exact identity
	// across every straddling 152-byte element.
	extents := unsafe.Slice(field.Extents.Get(), field.ExtentCount)
	linear := make([]byte, 0, field.TotalBytes)
	for idx := range extents {
		require.Zero(t, extents[idx].Bytes%4096)
		linear = append(linear, unsafe.Slice(extents[idx].Block.Get(), extents[idx].Bytes)...)
	}
	for idx := range count {
		for pos := range 152 {
			want := byte((idx*17 + pos*7 + 3) & 0xff)
			require.Equal(t, want, linear[idx*152+pos], "element %d byte %d", idx, pos)
		}
	}

	require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, field))
}

// Test_FreeVSlice_UnlinksFromEntityAndAllowsRebuild verifies that freeing a
// multi-extent slice before publication removes it from the owning entity's
// descriptor list and extent count without truncating siblings or causing
// cycles on rebuild, and that every change to the list gives the entity a
// fresh mapping identifier.
func Test_FreeVSlice_UnlinksFromEntityAndAllowsRebuild(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096, 1024)
	freeBefore := shmalloc.FreeSize(fixture.allocator)

	first := allocVSlice[element104](t, fixture)
	second := allocVSlice[element104](t, fixture)

	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, first, 100))
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, second, 200))
	require.EqualValues(t, 2, first.ExtentCount)
	require.EqualValues(t, 2, second.ExtentCount)
	require.Equal(t, first.ExtentCount+second.ExtentCount, fixture.entity.VmapExtentCount)
	require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(second)), fixture.entity.Vmaps.Get())
	require.EqualValues(t, 2, fixture.entity.VmapId)

	// Free the non-head descriptor and confirm the head sibling stays linked.
	require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, first))
	require.EqualValues(t, 3, fixture.entity.VmapId)
	require.True(t, first.Extents.IsNil())
	require.Equal(t, second.ExtentCount, fixture.entity.VmapExtentCount)
	require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(second)), fixture.entity.Vmaps.Get())
	require.True(t, (*layout.ShmVmapDesc)(unsafe.Pointer(second)).Next.IsNil())

	// Rebuilding the freed descriptor links it cleanly ahead of its sibling.
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, first, 100))
	require.Equal(t, first.ExtentCount+second.ExtentCount, fixture.entity.VmapExtentCount)
	head := fixture.entity.Vmaps.Get()
	require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(first)), head)
	require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(second)), head.Next.Get())
	require.True(t, head.Next.Get().Next.IsNil())
	require.EqualValues(t, 4, fixture.entity.VmapId)

	// Freeing both descriptors clears all entity virtual mapping bookkeeping.
	require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, first))
	require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, second))
	require.True(t, fixture.entity.Vmaps.IsNil())
	require.Zero(t, fixture.entity.VmapId)
	require.Zero(t, fixture.entity.VmapExtentCount)

	shmalloc.FreeNode(fixture.context, second, 0)
	shmalloc.FreeNode(fixture.context, first, 0)
	require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
}

// Test_BuildZeroedVSlice_Rollback verifies that out-of-memory failures at any
// allocation step leave the descriptor empty, leave the entity untouched, and
// restore free shared memory exactly.
func Test_BuildZeroedVSlice_Rollback(t *testing.T) {
	cases := []struct {
		name      string
		elemLen   uint64
		wantSteps int
	}{
		{"single extent", 10, 2},
		{"multi extent", 100, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 256<<10, 4096, 1024)
			field := allocVSlice[element104](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)

			attempts := nativetest.FailEachAllocation(t, fixture.allocator, func() error {
				err := sdk.BuildZeroedVSlice(fixture.context, fixture.entity, field, tc.elemLen)
				if err == nil {
					require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, field))
					return nil
				}
				require.True(t, field.Extents.IsNil())
				require.Zero(t, field.ExtentCount)
				require.Zero(t, field.TotalBytes)
				require.Zero(t, field.ElemLen)
				require.True(t, fixture.entity.Vmaps.IsNil())
				require.Zero(t, fixture.entity.VmapId)
				require.Zero(t, fixture.entity.VmapExtentCount)
				return err
			})
			require.Equal(t, tc.wantSteps, attempts)
		})
	}
}

// Test_BuildZeroedVSlice_FragmentedPool verifies that a request no single
// block serves splits into page-aligned extents from the smaller blocks left,
// and that one the free pages cannot cover fails without leaking.
func Test_BuildZeroedVSlice_FragmentedPool(t *testing.T) {
	const page = 4096
	cases := []struct {
		name        string
		rawBytes    uint64
		kept        []uintptr
		wantExtents []uint64
	}{
		{"split request takes single pages", 3 * page, []uintptr{page, page, page, 64}, []uint64{page, page, page}},
		{"single request splits without its block", 3*page + page/2, []uintptr{2 * page, page, page, 64}, []uint64{2 * page, page, page}},
		{"pages run out", 3 * page, []uintptr{page, page, 64}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 128<<10, page, 1024)
			field := allocVSlice[byte](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)

			restore := nativetest.LeaveOnly(t, fixture.allocator, tc.kept...)
			defer restore()
			freeBefore := shmalloc.FreeSize(fixture.allocator)

			err := sdk.BuildZeroedVSlice(fixture.context, fixture.entity, field, tc.rawBytes)
			if tc.wantExtents == nil {
				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				require.True(t, field.Extents.IsNil())
				require.True(t, fixture.entity.Vmaps.IsNil())
				require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
				return
			}
			require.NoError(t, err)
			extents := unsafe.Slice(field.Extents.Get(), field.ExtentCount)
			require.Len(t, extents, len(tc.wantExtents))
			for idx, want := range tc.wantExtents {
				require.Equal(t, want, extents[idx].Bytes, "extent %d", idx)
			}
			require.EqualValues(t, len(tc.wantExtents), fixture.entity.VmapExtentCount)
			require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, field))
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_VSlice_ValidationErrors verifies that unrepresentable or unmappable
// builds and frees by a wrong owner fail with ErrInvalidArgument without
// panicking or changing shared memory.
func Test_VSlice_ValidationErrors(t *testing.T) {
	type call func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error
	pastOneBlock := func(entity func(fixture *vsliceFixture) *layout.CpEntity) call {
		return func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			return sdk.BuildZeroedVSlice(fixture.context, entity(fixture), field, shmalloc.MaxSize+1)
		}
	}
	freeBy := func(owner *layout.CpEntity) call {
		return func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, field, 3*4096))
			err := sdk.FreeVSlice(fixture.context, owner, field)
			require.Equal(t, (*layout.ShmVmapDesc)(unsafe.Pointer(field)), fixture.entity.Vmaps.Get())
			require.EqualValues(t, 2, fixture.entity.VmapExtentCount)
			require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, field))
			return err
		}
	}
	cases := []struct {
		name     string
		pageSize uint64
		budget   uint64
		call     call
	}{
		{"zero-sized element", 4096, 1024, func(t *testing.T, fixture *vsliceFixture, _ *shm.VSlice[byte]) error {
			var field shm.VSlice[struct{}]
			return sdk.BuildZeroedVSlice(fixture.context, fixture.entity, &field, 1)
		}},
		{"byte length overflow", 4096, 1024, func(t *testing.T, fixture *vsliceFixture, _ *shm.VSlice[byte]) error {
			var field shm.VSlice[element104]
			return sdk.BuildZeroedVSlice(fixture.context, fixture.entity, &field, math.MaxUint64)
		}},
		{"missing memory context", 4096, 1024, func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			return sdk.BuildZeroedVSlice(nil, fixture.entity, field, 1)
		}},
		{"missing descriptor", 4096, 1024, func(t *testing.T, fixture *vsliceFixture, _ *shm.VSlice[byte]) error {
			return sdk.BuildZeroedVSlice[byte](fixture.context, fixture.entity, nil, 1)
		}},
		// It must fail before it reserves bookkeeping on the Go heap.
		{"past one extent table", 4096, 1024, func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			return sdk.BuildZeroedVSlice(fixture.context, fixture.entity, field, 1<<63)
		}},
		{"past one block on 1 GiB pages", 1 << 30, 0, pastOneBlock(func(fixture *vsliceFixture) *layout.CpEntity {
			return fixture.entity
		})},
		{"past one block without dataplane config", 4096, 1024, pastOneBlock(func(fixture *vsliceFixture) *layout.CpEntity {
			fixture.agent.DpConfig.Set(nil)
			return fixture.entity
		})},
		{"past one block without entity", 4096, 1024, pastOneBlock(func(*vsliceFixture) *layout.CpEntity {
			return nil
		})},
		{"free without owner", 4096, 1024, freeBy(nil)},
		{"free by another entity", 4096, 1024, freeBy(&layout.CpEntity{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 128<<10, tc.pageSize, tc.budget)
			field := allocVSlice[byte](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)
			freeBefore := shmalloc.FreeSize(fixture.allocator)

			require.ErrorIs(t, tc.call(t, fixture, field), sdk.ErrInvalidArgument)
			require.True(t, field.Extents.IsNil())
			require.True(t, fixture.entity.Vmaps.IsNil())
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_MapVSlice_ErrorsWithoutVMALeak verifies that malformed descriptors and
// missing instances refuse with ErrInvalidArgument, that a failed mapping
// returns its system call error, and that neither leaks virtual memory areas.
func Test_MapVSlice_ErrorsWithoutVMALeak(t *testing.T) {
	fixture := newVsliceFixture(t, 128<<10, 4096, 1024)
	multi := allocVSlice[element104](t, fixture)
	defer shmalloc.FreeNode(fixture.context, multi, 0)
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, multi, 100))
	defer func() { require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, multi)) }()
	single := allocVSlice[element104](t, fixture)
	defer shmalloc.FreeNode(fixture.context, single, 0)
	require.NoError(t, sdk.BuildZeroedVSlice(fixture.context, fixture.entity, single, 10))
	defer func() { require.NoError(t, sdk.FreeVSlice(fixture.context, fixture.entity, single)) }()

	memOnly, err := zone.FromMemory(fixture.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, memOnly.Close()) }()

	cases := []struct {
		name     string
		instance *zone.Instance
		field    *shm.VSlice[element104]
		corrupt  func() func()
		wantErr  error
	}{
		{name: "nil descriptor", instance: fixture.instance},
		{name: "empty extent table", instance: fixture.instance, field: single, corrupt: func() func() {
			saved := single.ExtentCount
			single.ExtentCount = 0
			return func() { single.ExtentCount = saved }
		}},
		{name: "short single extent", instance: fixture.instance, field: single, corrupt: func() func() {
			extent := single.Extents.Get()
			saved := extent.Bytes
			extent.Bytes = 9 * 104
			return func() { extent.Bytes = saved }
		}},
		{name: "multi extent without instance", field: multi},
		{name: "storage without backing file", instance: memOnly.Instances[0], field: multi, wantErr: syscall.EBADF},
		{name: "unaligned extent", instance: fixture.instance, field: multi, wantErr: syscall.EINVAL, corrupt: func() func() {
			extents := unsafe.Slice(multi.Extents.Get(), multi.ExtentCount)
			saved := extents[1].Bytes
			extents[1].Bytes = 123
			return func() { extents[1].Bytes = saved }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vmasBefore := countFileVMAs(t, fixture.file)
			if tc.corrupt != nil {
				defer tc.corrupt()()
			}
			view, err := sdk.MapVSlice(tc.instance, tc.field)
			require.Nil(t, view)
			wantErr := tc.wantErr
			if wantErr == nil {
				wantErr = sdk.ErrInvalidArgument
			}
			require.ErrorIs(t, err, wantErr)
			require.Equal(t, vmasBefore, countFileVMAs(t, fixture.file))
		})
	}
}
