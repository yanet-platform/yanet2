//go:build linux && (amd64 || arm64)

package sdk_test

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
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
	build     sdk.BuildContext
}

// newVsliceFixture creates a file-backed synthetic storage image with a live
// allocator over a dirty arena, agent, and entity ready for VSlice tests.
func newVsliceFixture(t *testing.T, totalBytes int64, pageSize uint64) *vsliceFixture {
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
	dp.ReadyMagic = layout.DpConfigReadyMagic

	agentView.DpConfig.Set(dp)
	agentView.CpConfig.Set(cp)
	shmalloc.Init(&agentView.BlockAllocator)
	shmalloc.ContextInit(&agentView.MemoryContext, "vslice-agent", &agentView.BlockAllocator)
	arena := data[arenaOffset:]
	for idx := range arena {
		arena[idx] = 0xa5
	}
	shmalloc.PutArena(&agentView.BlockAllocator, unsafe.Pointer(&arena[0]), uintptr(len(arena)))

	entity.Agent.Set(agentView)
	shmalloc.ContextInitFrom(&entity.MemoryContext, &agentView.MemoryContext, "vslice-entity")
	entity.Vmaps.PageSize = dp.VmapPageSize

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
		build:     sdk.ForEntity(entity),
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

// linkedSlices returns the addresses of the descriptors on the fixture's
// list, the latest built first, after checking that each one's back link
// names the word that points at it.
func linkedSlices(t *testing.T, fixture *vsliceFixture) []unsafe.Pointer {
	t.Helper()
	linked := []unsafe.Pointer{}
	link := &fixture.entity.Vmaps.First
	for descriptor := link.Get(); descriptor != nil; descriptor = link.Get() {
		address := unsafe.Pointer(descriptor)
		require.NotContains(t, linked, address, "the list is cyclic")
		require.Same(t, link, descriptor.Back.Get(), "descriptor %d", len(linked))
		linked = append(linked, address)
		link = &descriptor.Next
	}
	return linked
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
// allocate nothing and link to nothing, and that single-extent descriptors
// link onto the item's list and expose linear shared memory with zero mmap
// calls.
func Test_BuildZeroedVSlice_EmptyAndSingleExtent(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096)
	freeBefore := shmalloc.FreeSize(fixture.allocator)
	vmasBefore := countFileVMAs(t, fixture.file)

	emptyField := allocVSlice[element104](t, fixture)
	require.NoError(t, fixture.build.BuildZeroedVSlice(emptyField, 0))
	require.True(t, emptyField.Extents.IsNil())
	require.Empty(t, emptyField.ExtentTable())
	require.Zero(t, emptyField.ElemLen)
	require.Empty(t, linkedSlices(t, fixture))

	emptyView, err := sdk.MapVSlice(fixture.instance, emptyField)
	require.NoError(t, err)
	require.Empty(t, emptyView.Slice())
	require.Equal(t, vmasBefore, countFileVMAs(t, fixture.file))
	require.NoError(t, emptyView.Close())

	singleField := allocVSlice[element104](t, fixture)
	require.NoError(t, fixture.build.BuildZeroedVSlice(singleField, 10))
	require.Len(t, singleField.ExtentTable(), 1)
	require.Equal(t, []unsafe.Pointer{unsafe.Pointer(singleField)}, linkedSlices(t, fixture))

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

	raw := unsafe.Slice(singleField.Extents.Get().Block.Get(), singleField.Extents.Get().Bytes)
	require.Equal(t, byte(0xAB), raw[7*104+55])

	sdk.FreeVSlice(fixture.context, singleField)
	sdk.FreeVSlice(fixture.context, singleField)
	require.True(t, singleField.Extents.IsNil())
	require.Empty(t, linkedSlices(t, fixture))
	shmalloc.FreeNode(fixture.context, singleField, 0)
	shmalloc.FreeNode(fixture.context, emptyField, 0)
	require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
}

// requireExtents checks that a descriptor lists extents of the wanted sizes,
// in any order of sizes, by ascending address, and that only the first one
// counts them.
func requireExtents(t *testing.T, field *shm.VSlice[byte], want []uint64) {
	t.Helper()
	extents := field.ExtentTable()
	require.Len(t, extents, len(want))
	sizes := make([]uint64, len(extents))
	for idx := range extents {
		sizes[idx] = uint64(extents[idx].Bytes)
		if idx > 0 {
			require.Zero(t, extents[idx].ExtentCount, "the count of extent %d", idx)
			previous := uintptr(unsafe.Pointer(extents[idx-1].Block.Get()))
			require.Less(t, previous, uintptr(unsafe.Pointer(extents[idx].Block.Get())), "extent %d", idx)
		}
	}
	require.ElementsMatch(t, want, sizes)
}

// Test_BuildZeroedVSlice_SplitPolicy verifies that a request takes one block
// when splitting cannot save a page or the dataplane maps no multi-extent
// slices, and splits into power-of-two extents of whole pages otherwise,
// linked onto the item's list either way and charging the allocator exactly
// its blocks and table, as ChargeVSlice predicts.
func Test_BuildZeroedVSlice_SplitPolicy(t *testing.T) {
	const page = 4096
	cases := []struct {
		name        string
		pageSize    uint64
		rawBytes    uint64
		wantExtents []uint64
		wantCharge  uintptr
	}{
		{"split saves a page", page, 5*page + page/2, []uint64{4 * page, 2 * page}, 6*page + 32},
		{"split saves nothing", page, 3*page + page/2, []uint64{3*page + page/2}, 4*page + 16},
		{"request fits a page", page, page / 2, []uint64{page / 2}, page/2 + 16},
		{"dataplane maps no slices", 0, 5*page + page/2, []uint64{5*page + page/2}, 8*page + 16},
		{"dataplane maps no extents", 1 << 30, 5*page + page/2, []uint64{5*page + page/2}, 8*page + 16},
		{"two whole blocks", page, 128 << 20, []uint64{64 << 20, 64 << 20}, 128<<20 + 32},
		{"a whole block and a tail", page, 100 << 20, []uint64{64 << 20, 32 << 20, 4 << 20}, 100<<20 + 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Room for the extents past an arena start of any alignment.
			fixture := newVsliceFixture(t, 256<<10+int64(tc.wantCharge)+2*shmalloc.MaxAlign, tc.pageSize)
			field := allocVSlice[byte](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)
			freeBefore := shmalloc.FreeSize(fixture.allocator)
			charge, err := sdk.ChargeVSlice[byte](tc.rawBytes, tc.pageSize)
			require.NoError(t, err)

			require.NoError(t, fixture.build.BuildZeroedVSlice(field, tc.rawBytes))
			require.Equal(t, freeBefore-tc.wantCharge, shmalloc.FreeSize(fixture.allocator))
			require.EqualValues(t, tc.wantCharge, charge)
			require.Equal(t, tc.rawBytes, field.ElemLen)
			requireExtents(t, field, tc.wantExtents)
			require.Equal(t, []unsafe.Pointer{unsafe.Pointer(field)}, linkedSlices(t, fixture))

			sdk.FreeVSlice(fixture.context, field)
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_BuildZeroedVSlice_MultiExtentAndMapVSlice verifies that non-power-of-two
// elements straddling extent boundaries map contiguously as a []T, stay
// visible in linear shared memory, and leave no mapping after close.
func Test_BuildZeroedVSlice_MultiExtentAndMapVSlice(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096)
	vmasBefore := countFileVMAs(t, fixture.file)

	field := allocVSlice[element152](t, fixture)
	defer shmalloc.FreeNode(fixture.context, field, 0)

	// 188 * 152 = 28576 bytes round to seven pages, which split into 16, 8
	// and 4 KiB extents instead of one 32 KiB block.
	const count = 188
	require.NoError(t, fixture.build.BuildZeroedVSlice(field, count))
	require.Len(t, field.ExtentTable(), 3)

	view, err := sdk.MapVSlice(fixture.instance, field)
	require.NoError(t, err)
	items := view.Slice()
	require.Len(t, items, count)

	extents := field.ExtentTable()
	var mappedBytes uint64
	for idx := range extents {
		mappedBytes += uint64(extents[idx].Bytes)
	}
	mappedStart := uintptr(unsafe.Pointer(&items[0]))
	mappedEnd := mappedStart + uintptr(mappedBytes)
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
	linear := make([]byte, 0, mappedBytes)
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

	sdk.FreeVSlice(fixture.context, field)
}

// Test_FreeVSlice_AnyOrder verifies that three slices of one item, one of them
// in a single block and built through a child of the item's context, free in
// any order: each free takes only its slice off the list, a repeated one does
// nothing, and the last leaves every byte returned.
func Test_FreeVSlice_AnyOrder(t *testing.T) {
	for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			fixture := newVsliceFixture(t, 256<<10, 4096)
			child := shmalloc.AllocNode[layout.MemoryContext](fixture.context, 0)
			require.NotNil(t, child)
			builds := [3]sdk.BuildContext{fixture.build, fixture.build.InitChild(child, "table"), fixture.build}
			contexts := [3]*layout.MemoryContext{fixture.context, child, fixture.context}
			lengths := [3]uint64{100, 10, 100}
			extents := [3]int{2, 1, 2}
			var fields [3]*shm.VSlice[element104]
			var want []unsafe.Pointer
			for idx := range fields {
				fields[idx] = allocVSlice[element104](t, fixture)
			}
			freeBefore := shmalloc.FreeSize(fixture.allocator)
			for idx, field := range fields {
				require.NoError(t, builds[idx].BuildZeroedVSlice(field, lengths[idx]))
				require.Len(t, field.ExtentTable(), extents[idx])
				want = slices.Insert(want, 0, unsafe.Pointer(field))
				require.Equal(t, want, linkedSlices(t, fixture))
			}

			for _, idx := range order {
				want = slices.DeleteFunc(want, func(linked unsafe.Pointer) bool { return linked == unsafe.Pointer(fields[idx]) })
				for range 2 {
					sdk.FreeVSlice(contexts[idx], fields[idx])
					require.Equal(t, &shm.VSlice[element104]{}, fields[idx])
					require.Equal(t, want, linkedSlices(t, fixture))
				}
			}
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
			require.Equal(t, child.BallocSize, child.BfreeSize, "the child context's bytes")
		})
	}
}

// Test_BuildZeroedVSlice_RefusesZeroBuildContext verifies that a zero build
// context, which belongs to no configuration item, is refused for a build of
// any length, the descriptor left empty.
func Test_BuildZeroedVSlice_RefusesZeroBuildContext(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096)
	field := allocVSlice[byte](t, fixture)
	freeBefore := shmalloc.FreeSize(fixture.allocator)
	for _, elemLen := range []uint64{0, 1, 3 * 4096} {
		t.Run(fmt.Sprint(elemLen), func(t *testing.T) {
			*field = shm.VSlice[byte]{ElemLen: 7}

			err := sdk.BuildContext{}.BuildZeroedVSlice(field, elemLen)

			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			require.Equal(t, &shm.VSlice[byte]{}, field)
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_VSliceExtents_CoversElements verifies that the extents of a slice hold
// its elements in order, the last one cut at the slice's length.
func Test_VSliceExtents_CoversElements(t *testing.T) {
	cases := []struct {
		name        string
		elemLen     uint64
		wantExtents int
	}{
		{"empty", 0, 0},
		{"one block", 10, 1},
		// 5.5 pages split into extents of four and two pages.
		{"several extents", 2816, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 256<<10, 4096)
			field := allocVSlice[uint64](t, fixture)
			require.NoError(t, fixture.build.BuildZeroedVSlice(field, tc.elemLen))
			defer sdk.FreeVSlice(fixture.context, field)

			extents, next := 0, uint64(0)
			for elements := range sdk.VSliceExtents(field) {
				extents++
				for idx := range elements {
					elements[idx] = next
					next++
				}
			}

			require.Equal(t, tc.wantExtents, extents)
			require.Equal(t, tc.elemLen, next)
			view, err := sdk.MapVSlice(fixture.instance, field)
			require.NoError(t, err)
			defer func() { require.NoError(t, view.Close()) }()
			for idx, value := range view.Slice() {
				require.EqualValues(t, idx, value)
			}
		})
	}
}

// Test_BuildZeroedVSlice_Rollback verifies that out-of-memory failures at any
// allocation step leave the descriptor empty and the list with the slice it
// held before, and restore free shared memory exactly.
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
			fixture := newVsliceFixture(t, 256<<10, 4096)
			linked := allocVSlice[element104](t, fixture)
			require.NoError(t, fixture.build.BuildZeroedVSlice(linked, 100))
			field := allocVSlice[element104](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)

			attempts := nativetest.FailEachAllocation(t, fixture.allocator, func() error {
				err := fixture.build.BuildZeroedVSlice(field, tc.elemLen)
				if err == nil {
					sdk.FreeVSlice(fixture.context, field)
					return nil
				}
				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				require.Equal(t, &shm.VSlice[element104]{}, field)
				require.Equal(t, []unsafe.Pointer{unsafe.Pointer(linked)}, linkedSlices(t, fixture))
				return err
			})
			require.Equal(t, tc.wantSteps, attempts)
		})
	}
}

// Test_BuildZeroedVSlice_FragmentedPool verifies that a request no single
// block serves splits into page-aligned extents from the smaller blocks left.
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 128<<10, page)
			field := allocVSlice[byte](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)

			restore := nativetest.LeaveOnly(t, fixture.allocator, tc.kept...)
			defer restore()
			freeBefore := shmalloc.FreeSize(fixture.allocator)

			require.NoError(t, fixture.build.BuildZeroedVSlice(field, tc.rawBytes))
			requireExtents(t, field, tc.wantExtents)
			require.Equal(t, []unsafe.Pointer{unsafe.Pointer(field)}, linkedSlices(t, fixture))
			sdk.FreeVSlice(fixture.context, field)
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_VSlice_ValidationErrors verifies that unrepresentable builds and their
// charges fail with ErrInvalidArgument without changing shared memory, and that
// a slice past one block where it cannot split is invalid input too.
func Test_VSlice_ValidationErrors(t *testing.T) {
	cases := []struct {
		name     string
		pageSize uint64
		call     func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error
	}{
		{"zero-sized element", 4096, func(t *testing.T, fixture *vsliceFixture, _ *shm.VSlice[byte]) error {
			var field shm.VSlice[struct{}]
			_, err := sdk.ChargeVSlice[struct{}](1, 4096)
			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			return fixture.build.BuildZeroedVSlice(&field, 1)
		}},
		{"byte length overflow", 4096, func(t *testing.T, fixture *vsliceFixture, _ *shm.VSlice[byte]) error {
			var field shm.VSlice[element104]
			_, err := sdk.ChargeVSlice[element104](math.MaxUint64, 4096)
			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			return fixture.build.BuildZeroedVSlice(&field, math.MaxUint64)
		}},
		// It must fail before it reserves bookkeeping on the Go heap.
		{"past one extent table", 4096, func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			_, err := sdk.ChargeVSlice[byte](1<<63, 4096)
			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			return fixture.build.BuildZeroedVSlice(field, 1<<63)
		}},
		{"past one block on 1 GiB pages", 1 << 30, func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			_, err := sdk.ChargeVSlice[byte](shmalloc.MaxSize+1, 1<<30)
			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
			err = fixture.build.BuildZeroedVSlice(field, shmalloc.MaxSize+1)
			require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
			return err
		}},
		{"past one block where no slice maps", 0, func(t *testing.T, fixture *vsliceFixture, field *shm.VSlice[byte]) error {
			_, err := sdk.ChargeVSlice[byte](shmalloc.MaxSize+1, 0)
			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
			err = fixture.build.BuildZeroedVSlice(field, shmalloc.MaxSize+1)
			require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 128<<10, tc.pageSize)
			field := allocVSlice[byte](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)
			freeBefore := shmalloc.FreeSize(fixture.allocator)

			require.ErrorIs(t, tc.call(t, fixture, field), sdk.ErrInvalidArgument)
			require.True(t, field.Extents.IsNil())
			require.Empty(t, linkedSlices(t, fixture))
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}

// Test_MapVSlice_ErrorsWithoutVMALeak verifies that mapping a multi-extent
// slice without an instance refuses with ErrInvalidArgument, that storage
// without its backing file fails with EBADF, and that neither leaks a
// virtual memory area.
func Test_MapVSlice_ErrorsWithoutVMALeak(t *testing.T) {
	fixture := newVsliceFixture(t, 128<<10, 4096)
	multi := allocVSlice[element104](t, fixture)
	defer shmalloc.FreeNode(fixture.context, multi, 0)
	require.NoError(t, fixture.build.BuildZeroedVSlice(multi, 100))
	defer sdk.FreeVSlice(fixture.context, multi)

	memOnly, err := zone.FromMemory(fixture.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, memOnly.Close()) }()

	cases := []struct {
		name     string
		instance *zone.Instance
		wantErr  error
	}{
		{"without instance", nil, sdk.ErrInvalidArgument},
		{"storage without backing file", memOnly.Instances[0], syscall.EBADF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vmasBefore := countFileVMAs(t, fixture.file)
			view, err := sdk.MapVSlice(tc.instance, multi)
			require.Nil(t, view)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, vmasBefore, countFileVMAs(t, fixture.file))
		})
	}
}

// Test_TruncateVSlice_KeepsPrefix verifies that shortening a mapped
// payload between builds preserves its contents and frees surplus blocks.
func Test_TruncateVSlice_KeepsPrefix(t *testing.T) {
	fixture := newVsliceFixture(t, 256<<10, 4096)
	field := allocVSlice[uint32](t, fixture)
	defer shmalloc.FreeNode(fixture.context, field, 0)
	freeBefore := shmalloc.FreeSize(fixture.allocator)
	require.NoError(t, fixture.build.BuildZeroedVSlice(field, 7*1024))
	extents := field.ExtentTable()
	require.Len(t, extents, 3)
	twoBlocks := uint64(extents[0].Bytes+extents[1].Bytes) / 4
	view, err := sdk.MapVSlice(fixture.instance, field)
	require.NoError(t, err)
	for idx := range view.Slice() {
		view.Slice()[idx] = uint32(idx + 1)
	}
	require.NoError(t, view.Close())

	for _, tc := range []struct {
		name   string
		length uint64
		blocks int
	}{
		{"two full extents", twoBlocks, 2},
		{"one partial extent", 17, 1},
		{"empty slice", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			free := shmalloc.FreeSize(fixture.allocator)
			sdk.TruncateVSlice(fixture.context, field, tc.length)
			require.Greater(t, shmalloc.FreeSize(fixture.allocator), free)
			require.Len(t, field.ExtentTable(), tc.blocks)
			view, err := sdk.MapVSlice(fixture.instance, field)
			require.NoError(t, err)
			require.Len(t, view.Slice(), int(tc.length))
			for idx, value := range view.Slice() {
				require.Equal(t, uint32(idx+1), value)
			}
			require.NoError(t, view.Close())
		})
	}
	require.Empty(t, linkedSlices(t, fixture))
	require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
}

// Test_TruncateVSlice_ExhaustedAllocatorKeepsStorage verifies that a
// failed shrink leaves the prefix readable and every block owned until free.
func Test_TruncateVSlice_ExhaustedAllocatorKeepsStorage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length uint64
		blocks int
	}{
		{"replacement extent table unavailable", 7 * 1024, 3},
		{"smaller single block unavailable", 1024, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newVsliceFixture(t, 256<<10, 4096)
			field := allocVSlice[uint32](t, fixture)
			defer shmalloc.FreeNode(fixture.context, field, 0)
			freeBefore := shmalloc.FreeSize(fixture.allocator)
			require.NoError(t, fixture.build.BuildZeroedVSlice(field, tc.length))
			require.Len(t, field.ExtentTable(), tc.blocks)
			const keep = 17
			view, err := sdk.MapVSlice(fixture.instance, field)
			require.NoError(t, err)
			for idx := range keep {
				view.Slice()[idx] = uint32(idx + 1)
			}
			require.NoError(t, view.Close())

			restore := nativetest.LeaveOnly(t, fixture.allocator)
			sdk.TruncateVSlice(fixture.context, field, keep)
			restore()

			require.Len(t, field.ExtentTable(), tc.blocks)
			view, err = sdk.MapVSlice(fixture.instance, field)
			require.NoError(t, err)
			require.Len(t, view.Slice(), keep)
			for idx, value := range view.Slice() {
				require.Equal(t, uint32(idx+1), value)
			}
			require.NoError(t, view.Close())
			sdk.FreeVSlice(fixture.context, field)
			require.Equal(t, freeBefore, shmalloc.FreeSize(fixture.allocator))
		})
	}
}
