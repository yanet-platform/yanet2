//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"math"
	"syscall"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

const (
	vmapProbePluginDir = "lib/dataplane_ut/tests/vmap_plugin"
	vmapProbeType      = "vmap_probe"
	vmapProbeXORMask   = 0x5A
	// vmapProbeWorkers matches VMAP_PROBE_WORKERS in vmap_probe.h.
	vmapProbeWorkers = 2
	// vmapProbeObjectSize is the size vmap_probe.h asserts for its object.
	vmapProbeObjectSize = 1264
)

// vmapProbeStats mirrors C struct dp_vmap_stats (56 bytes).
type vmapProbeStats struct {
	ActiveEntities    uint64
	ActiveDescriptors uint64
	ActiveExtents     uint64
	ActiveBytes       uint64
	MountCount        uint64
	MmapCalls         uint64
	MunmapCalls       uint64
}

// vmapProbeObject mirrors C struct vmap_probe_object in vmap_probe.h.
type vmapProbeObject struct {
	Header layout.CpObject

	Primary        shm.VSlice[byte]
	Secondary      shm.VSlice[byte]
	Single         shm.VSlice[byte]
	EmptyDesc      shm.VSlice[byte]
	ElemSize       uint64
	Seed           uint64
	WriteBack      uint64
	Refusal        syscall.Errno
	RefusingWorker uint64
	FollowPointer  uint64
	PrepareCnt     uint64

	PrimaryVbase         [vmapProbeWorkers]uint64
	SecondaryVbase       uint64
	SingleVbase          uint64
	SingleExpectedLinear uint64
	PrimaryBytes         uint64
	SingleBytes          uint64
	EmptyWasNull         uint64
	PrimaryMismatches    uint64
	SecondaryMismatches  uint64
	SingleMismatches     uint64
	WroteBack            uint64
	PointedValue         uint64
	StatsAtPrepare       vmapProbeStats
}

// vmapProbeByte matches vmap_probe_expected_byte in vmap_probe.h.
func vmapProbeByte(seed, elemIdx, byteIdx uint64) byte {
	return byte((seed*31 + elemIdx*17 + byteIdx*7 + 13) & 0xff)
}

// newVmapDataplane starts a two-worker dataplane with the vmap_probe object
// type loaded and an attached owner agent.
func newVmapDataplane(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     vmapProbeWorkers,
		Modules:     []string{"blackhole"},
		ObjectTypes: []string{vmapProbeType},
		PluginDir:   vmapProbePluginDir,
	})
	owner, err := agent.Attach(dataplane.Instance(), "vmap-owner", uint64(16*datasize.MB))
	require.NoError(t, err)
	return dataplane, owner
}

// newVmapProbeObject allocates and initializes a probe object in the owner
// agent's shared memory.
func newVmapProbeObject(t *testing.T, owner *agent.Agent, name string) *vmapProbeObject {
	t.Helper()
	require.EqualValues(t, vmapProbeObjectSize, unsafe.Sizeof(vmapProbeObject{}), "the mirror must match the C probe")
	object := shmalloc.AllocNode[vmapProbeObject](&owner.Agent.MemoryContext, 0)
	require.NotNil(t, object)
	*object = vmapProbeObject{}
	require.NoError(t, cpconfig.InitObject(&object.Header, owner, vmapProbeType, name))
	return object
}

// freeVmapProbeObject frees a detached probe object and all of its virtual
// slices.
func freeVmapProbeObject(t *testing.T, object *vmapProbeObject) {
	t.Helper()
	require.NoError(t, cpconfig.TryDestroyObject(&object.Header))
	owner := object.Header.Entity.Agent.Get()
	ctx := &object.Header.Entity.MemoryContext
	sdk.FreeVSlice(ctx, &object.Primary)
	sdk.FreeVSlice(ctx, &object.Secondary)
	sdk.FreeVSlice(ctx, &object.Single)
	sdk.FreeVSlice(ctx, &object.EmptyDesc)
	cpconfig.FiniObject(&object.Header)
	shmalloc.FreeNode(&owner.MemoryContext, object, 0)
	cpconfig.DestroyReleased(owner)
}

// publishProbeLink publishes a blackhole module that links the named probe
// object, so every worker prepares the object's context, or links nothing
// when the name is empty.
func publishProbeLink(t *testing.T, dataplane *nativetest.Dataplane, owner *agent.Agent, moduleName, objectName string) {
	t.Helper()
	module, err := cpconfig.NewBlackhole(owner, moduleName)
	require.NoError(t, err)
	if objectName != "" {
		_, err = cpconfig.LinkObject(module, vmapProbeType, objectName)
		require.NoError(t, err)
	}
	require.NoError(t, cpconfig.UpdateModules(
		dataplane.Instance(),
		[]*layout.CpModule{module},
		cpconfig.WithDelivery(dataplane.Deliver),
	))
}

// buildVSliceForProbe builds a zeroed byte virtual slice for the requested
// element count and stride, prefills it through a scoped mapping, and
// records the logical element count for the dataplane probe.
func buildVSliceForProbe(
	t *testing.T,
	instance *zone.Instance,
	object *vmapProbeObject,
	field *shm.VSlice[byte],
	elemCount uint64,
	seed uint64,
) {
	t.Helper()
	elemSize := object.ElemSize
	require.NoError(t, sdk.ForEntity(&object.Header.Entity).BuildZeroedVSlice(field, elemCount*elemSize))

	view, err := sdk.MapVSlice(instance, field)
	require.NoError(t, err)
	bytes := view.Slice()
	for elemIdx := range elemCount {
		for byteIdx := range elemSize {
			bytes[elemIdx*elemSize+byteIdx] = vmapProbeByte(seed, elemIdx, byteIdx)
		}
	}
	require.NoError(t, view.Close())

	// Expose the logical element count to the C probe.
	field.ElemLen = elemCount
}

// readLinearVSlice reconstructs a descriptor's backing bytes directly from its
// linear shared-memory extents without remapping.
func readLinearVSlice(field *shm.VSlice[byte]) []byte {
	extents := field.ExtentTable()
	out := make([]byte, 0, vsliceBytes(field))
	for idx := range extents {
		out = append(out, unsafe.Slice(extents[idx].Block.Get(), extents[idx].Bytes)...)
	}
	return out
}

// vsliceBytes sums the bytes of a descriptor's extents.
func vsliceBytes(field *shm.VSlice[byte]) uint64 {
	extents := field.ExtentTable()
	var total uint64
	for idx := range extents {
		total += uint64(extents[idx].Bytes)
	}
	return total
}

// extentRuns counts the runs of a descriptor's extents that follow each other
// in shared memory, and so in the backing file the storage maps whole.
func extentRuns(field *shm.VSlice[byte]) uint64 {
	extents := field.ExtentTable()
	var runs uint64
	var end uintptr
	for idx := range extents {
		start := uintptr(unsafe.Pointer(extents[idx].Block.Get()))
		if idx == 0 || start != end {
			runs++
		}
		end = start + uintptr(extents[idx].Bytes)
	}
	return runs
}

// Test_Vmap_ObjectRoundTrip verifies that an object's multi-extent slices of
// 152-byte elements straddling extent boundaries pack tightly in one
// dataplane reservation that every worker shares, read identically across
// boundaries and write back visibly to linear shared memory, while its
// single-extent and empty slices resolve to linear memory and NULL without
// any mapping.
//
// The empty slice held several extents and was freed from between the other
// two, which publish without it. Each resolved view reports the bytes of its
// extents. The fresh pool leaves some extents adjacent in the backing file,
// and each such run maps with one call.
func Test_Vmap_ObjectRoundTrip(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	instance := dataplane.Instance()
	require.EqualValues(t, 4096, instance.Dp.VmapPageSize)

	obj := newVmapProbeObject(t, owner, "straddle-obj")
	obj.ElemSize = 152
	obj.Seed = 7
	obj.WriteBack = 1

	// Seven pages split into three extents and three pages into two. The
	// single slice fits one block and the freed one keeps none.
	const primaryCount = 188
	entity := &obj.Header.Entity
	buildVSliceForProbe(t, instance, obj, &obj.Primary, primaryCount, obj.Seed)
	require.NoError(t, sdk.ForEntity(entity).BuildZeroedVSlice(&obj.EmptyDesc, 3*4096))
	require.Len(t, obj.EmptyDesc.ExtentTable(), 2)
	buildVSliceForProbe(t, instance, obj, &obj.Secondary, 80, obj.Seed+1)
	buildVSliceForProbe(t, instance, obj, &obj.Single, 8, obj.Seed+2)
	sdk.FreeVSlice(&entity.MemoryContext, &obj.EmptyDesc)
	require.Len(t, obj.Primary.ExtentTable(), 3)
	require.Len(t, obj.Secondary.ExtentTable(), 2)
	require.Len(t, obj.Single.ExtentTable(), 1)

	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj.Header}, cpconfig.WithDelivery(dataplane.Deliver)))
	publishProbeLink(t, dataplane, owner, "probe-mod", "straddle-obj")

	require.EqualValues(t, 2, obj.PrepareCnt, "the linking generation prepares both workers' contexts")
	require.EqualValues(t, 1, obj.EmptyWasNull)
	require.NotZero(t, obj.SingleVbase)
	require.Equal(t, obj.SingleExpectedLinear, obj.SingleVbase)
	require.Zero(t, obj.PrimaryMismatches)
	require.Zero(t, obj.SecondaryMismatches)
	require.Zero(t, obj.SingleMismatches)
	require.EqualValues(t, 1, obj.WroteBack)
	require.NotZero(t, obj.PrimaryVbase[0])
	require.Equal(t, obj.PrimaryVbase[0], obj.PrimaryVbase[1], "every worker resolves the one mount")

	primaryBytes := vsliceBytes(&obj.Primary)
	secondaryBytes := vsliceBytes(&obj.Secondary)
	require.Equal(t, primaryBytes, obj.PrimaryBytes, "the mounted view spans the extents")
	require.EqualValues(t, obj.Single.Extents.Get().Bytes, obj.SingleBytes, "the linear view spans the one extent")

	// Both multi-extent descriptors share one reservation with no guard gap.
	primaryVbase := obj.PrimaryVbase[0]
	packedAdjacent := obj.SecondaryVbase+secondaryBytes == primaryVbase ||
		primaryVbase+primaryBytes == obj.SecondaryVbase
	require.True(
		t,
		packedAdjacent,
		"descriptors must pack tightly in one reservation (primary=%#x+%d, secondary=%#x+%d)",
		primaryVbase,
		primaryBytes,
		obj.SecondaryVbase,
		secondaryBytes,
	)

	// The dataplane's write-back is visible in linear shared memory across
	// every straddling element.
	linear := readLinearVSlice(&obj.Primary)
	for elemIdx := range uint64(primaryCount) {
		for byteIdx := range obj.ElemSize {
			want := vmapProbeByte(obj.Seed, elemIdx, byteIdx) ^ vmapProbeXORMask
			require.Equal(t, want, linear[elemIdx*obj.ElemSize+byteIdx], "elem %d byte %d", elemIdx, byteIdx)
		}
	}

	// One reservation plus one mapping per run of extents adjacent in the
	// backing file: the single and empty slices map nothing.
	extents := uint64(len(obj.Primary.ExtentTable()) + len(obj.Secondary.ExtentTable()))
	runs := extentRuns(&obj.Primary) + extentRuns(&obj.Secondary)
	require.Less(t, runs, extents, "the fresh pool leaves adjacent extents")
	stats := obj.StatsAtPrepare
	require.EqualValues(t, 1, stats.ActiveEntities)
	require.EqualValues(t, 2, stats.ActiveDescriptors)
	require.Equal(t, extents, stats.ActiveExtents)
	require.Equal(t, primaryBytes+secondaryBytes, stats.ActiveBytes)
	require.EqualValues(t, 1, stats.MountCount)
	require.Equal(t, 1+runs, stats.MmapCalls)
	require.Zero(t, stats.MunmapCalls)
}

// Test_Vmap_CrossBlockPointerResolves verifies that a self-relative pointer
// written through a scoped view, from the first extent of a slice to a cell
// in its last one, leads the dataplane's view of the slice to the cell.
//
// The slice takes three free pages kept apart by allocated ones, so no
// extent follows another in the backing file and the pointer's distance
// holds only in a contiguous view. The dataplane then maps each extent with
// its own call.
func Test_Vmap_CrossBlockPointerResolves(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	instance := dataplane.Instance()
	require.EqualValues(t, 4096, instance.Dp.VmapPageSize)
	object := newVmapProbeObject(t, owner, "pointer-obj")
	object.ElemSize = 1
	object.FollowPointer = 1
	// Three pages split into page extents when the pool keeps no larger
	// block. Every other page of six stays allocated as a gap, and one small
	// block is left for the extent table.
	allocator := &owner.Agent.BlockAllocator
	pages := make([]unsafe.Pointer, 6)
	for idx := range pages {
		pages[idx] = shmalloc.Alloc(allocator, 4096)
		require.NotNil(t, pages[idx])
	}
	restore := nativetest.LeaveOnly(t, allocator, 64)
	for idx := len(pages) - 2; idx >= 0; idx -= 2 {
		shmalloc.Free(allocator, pages[idx], 4096)
	}
	err := sdk.ForEntity(&object.Header.Entity).BuildZeroedVSlice(&object.Primary, 3*4096)
	restore()
	for idx := 1; idx < len(pages); idx += 2 {
		shmalloc.Free(allocator, pages[idx], 4096)
	}
	require.NoError(t, err)
	extents := object.Primary.ExtentTable()
	require.Len(t, extents, 3)
	require.EqualValues(t, len(extents), extentRuns(&object.Primary), "no two extents adjacent")

	const value = uint64(0x0123456789abcdef)
	cell := object.Primary.ElemLen - uint64(extents[2].Bytes)/2
	view, err := sdk.MapVSlice(instance, &object.Primary)
	require.NoError(t, err)
	bytes := view.Slice()
	target := (*uint64)(unsafe.Pointer(&bytes[cell]))
	*target = value
	(*shm.Ptr[uint64])(unsafe.Pointer(&bytes[0])).Set(target)
	require.NoError(t, view.Close())

	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&object.Header}, cpconfig.WithDelivery(dataplane.Deliver)))
	publishProbeLink(t, dataplane, owner, "probe-mod", "pointer-obj")

	require.Equal(t, value, object.PointedValue)
	require.EqualValues(t, 1+len(extents), object.StatsAtPrepare.MmapCalls, "each extent maps with its own call")
}

// Test_Vmap_ReloadRetirementAndAddressReuse checks that a retained item
// keeps its mount and unlinking frees it before in-place address reuse.
func Test_Vmap_ReloadRetirementAndAddressReuse(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	// G1 mounts an entity carrying two multi-extent fields.
	obj1 := newVmapProbeObject(t, owner, "lifecycle-obj")
	obj1.ElemSize = 104
	obj1.Seed = 19
	buildVSliceForProbe(t, instance, obj1, &obj1.Primary, 100, obj1.Seed)
	buildVSliceForProbe(t, instance, obj1, &obj1.Secondary, 80, obj1.Seed+1)
	firstAddress := unsafe.Pointer(obj1)

	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj1.Header}, deliver))
	publishProbeLink(t, dataplane, owner, "probe-mod", "lifecycle-obj")
	statsG1 := obj1.StatsAtPrepare
	require.EqualValues(t, 1, statsG1.ActiveEntities)
	require.EqualValues(t, 2, statsG1.ActiveDescriptors)
	require.EqualValues(t, 1, statsG1.MountCount)
	require.Equal(t, 1+extentRuns(&obj1.Primary)+extentRuns(&obj1.Secondary), statsG1.MmapCalls)
	require.Zero(t, statsG1.MunmapCalls)
	require.Zero(t, obj1.PrimaryMismatches)
	require.Zero(t, obj1.SecondaryMismatches)

	// G2 is an unrelated reload retaining the mounted object.
	publishProbeLink(t, dataplane, owner, "reload-sink", "")
	statsG2 := obj1.StatsAtPrepare
	require.Equal(t, statsG1.MountCount, statsG2.MountCount, "retained entity must not remount")
	require.Equal(t, statsG1.MmapCalls, statsG2.MmapCalls, "retained entity must perform zero new mmap calls")
	require.Equal(t, statsG1.MunmapCalls, statsG2.MunmapCalls, "retained entity must perform zero munmap calls")

	// G3 unlinks the object, whose delete then cuts it out of the
	// published generation in place. The dataplane sees no generation
	// without it.
	publishProbeLink(t, dataplane, owner, "probe-mod", "")
	published := instance.Cp.CpConfigGen.Get()
	require.NoError(t, cpconfig.DeleteObject(instance, vmapProbeType, "lifecycle-obj", deliver))
	require.Equal(t, published, instance.Cp.CpConfigGen.Get(), "delete must cut in place")

	// G4 frees the object so the allocator recycles its address and its
	// descriptors' addresses for a replacement at the same address.
	freeVmapProbeObject(t, obj1)
	obj2 := newVmapProbeObject(t, owner, "lifecycle-obj")
	require.Equal(t, firstAddress, unsafe.Pointer(obj2), "allocator must recycle freed object address for ABA check")
	obj2.ElemSize = 152
	obj2.Seed = 41
	buildVSliceForProbe(t, instance, obj2, &obj2.Primary, 70, obj2.Seed)
	buildVSliceForProbe(t, instance, obj2, &obj2.Secondary, 55, obj2.Seed+1)

	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj2.Header}, deliver))
	publishProbeLink(t, dataplane, owner, "probe-mod", "lifecycle-obj")
	statsG4 := obj2.StatsAtPrepare
	require.EqualValues(t, 1, statsG4.ActiveEntities)
	require.EqualValues(t, 2, statsG4.MountCount)
	require.EqualValues(t, 1, statsG4.MunmapCalls, "retiring entity with two fields must release in one munmap")
	require.Zero(t, obj2.PrimaryMismatches)
	require.Zero(t, obj2.SecondaryMismatches)
}

// newVmapChainFixture starts a two-worker dataplane whose port0 runs the
// probe-mod blackhole, which links a mounted multi-extent probe object.
//
// Each worker prepares a module context of probe-mod, so a blackhole
// probe can refuse a generation, and the statistics of the returned object
// show the mappings each generation prepares it with.
func newVmapChainFixture(t *testing.T) (*publishedFixture, *vmapProbeObject) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     vmapProbeWorkers,
		Devices:     []string{"port0"},
		Modules:     []string{"blackhole"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{vmapProbeType},
		PluginDir:   vmapProbePluginDir,
	})
	owner, err := agent.Attach(dataplane.Instance(), "vmap-owner", uint64(16*datasize.MB))
	require.NoError(t, err)
	memory := &publishedFixture{Dataplane: dataplane, owner: owner}

	mounted := newVmapProbeObject(t, owner, "witness")
	mounted.ElemSize = 104
	buildVSliceForProbe(t, dataplane.Instance(), mounted, &mounted.Primary, 100, 3)
	require.NoError(t, updateObjects(t, memory, &mounted.Header))
	publishProbeLink(t, dataplane, owner, "probe-mod", "witness")
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "func0",
		Chains: []cpconfig.FunctionChainConfig{chainOf("chain0", 1, "probe-mod")},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "pipe0", Functions: []string{"func0"}}))
	installPrepareDevice(t, memory, "port0")
	require.EqualValues(t, 1, mounted.StatsAtPrepare.ActiveEntities)
	return memory, mounted
}

// Test_Vmap_RefusalLeavesMountsAsFound checks that a module refusal
// unmaps a replacement and preserves the published object's view.
func Test_Vmap_RefusalLeavesMountsAsFound(t *testing.T) {
	memory, witness := newVmapChainFixture(t)
	instance := memory.Instance()
	before := witness.StatsAtPrepare

	require.NoError(t, memory.ProbePrepare("blackhole", nativetest.PrepareProbe{
		PreparedSize: prepareBufferSize,
		Refusal:      syscall.EIO,
	}))
	replacement := newVmapProbeObject(t, memory.owner, "witness")
	replacement.ElemSize = 152
	buildVSliceForProbe(t, instance, replacement, &replacement.Primary, 70, 5)
	err := updateObjects(t, memory, &replacement.Header)

	var refusal *cpconfig.PrepareError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "module", refusal.Kind)
	require.Equal(t, "blackhole", refusal.Type)
	require.Equal(t, "probe-mod", refusal.Name)
	require.Zero(t, refusal.Worker)
	require.Equal(t, syscall.EIO, refusal.Errno)

	require.NoError(t, memory.ProbePrepare("blackhole", nativetest.PrepareProbe{}))
	publishProbeLink(t, memory.Dataplane, memory.owner, "reload-sink", "")
	after := witness.StatsAtPrepare
	require.Equal(t, before.ActiveEntities, after.ActiveEntities, "the active entities")
	require.Equal(t, before.ActiveDescriptors, after.ActiveDescriptors, "the active descriptors")
	require.Equal(t, before.ActiveExtents, after.ActiveExtents, "the active extents")
	require.Equal(t, before.ActiveBytes, after.ActiveBytes, "the active bytes")
	require.Equal(t, before.MountCount+1, after.MountCount, "the refused generation mounted the added object")
	require.Equal(t, before.MunmapCalls+1, after.MunmapCalls, "the refusal released that mount")

	freeVmapProbeObject(t, replacement)
}

// Test_Vmap_MountRefusalReleasesEarlierMounts verifies that slices the
// dataplane cannot walk refuse the generation, unwind the earlier object's
// mount and permit a retry once repaired.
func Test_Vmap_MountRefusalReleasesEarlierMounts(t *testing.T) {
	cases := []struct {
		name string
		// corrupt breaks an object's two linked slices, the primary one last
		// on the list, and returns their repair.
		corrupt func(object *vmapProbeObject) func()
	}{
		// A link sits at the start of its descriptor, so one to the
		// descriptor itself reads as nil, and the shortest cycle takes two.
		{"cyclic list", func(object *vmapProbeObject) func() {
			tail := &object.Primary.Next
			tail.Set(&object.Secondary)
			return func() { tail.Set(nil) }
		}},
		{"extent table outside the storage", func(object *vmapProbeObject) func() {
			extents := &object.Primary.Extents
			table := extents.Get()
			extents.Set((*shm.VMapExtent)(unsafe.Add(unsafe.Pointer(table), -(1 << 40))))
			return func() { extents.Set(table) }
		}},
		{"extent count past the storage", func(object *vmapProbeObject) func() {
			first := &object.Primary.ExtentTable()[0]
			count := first.ExtentCount
			first.ExtentCount = math.MaxUint32
			return func() { first.ExtentCount = count }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory, witness := newVmapChainFixture(t)
			instance := memory.Instance()
			before := witness.StatsAtPrepare
			valid := newVmapProbeObject(t, memory.owner, "valid")
			valid.ElemSize = 152
			buildVSliceForProbe(t, instance, valid, &valid.Primary, 70, 5)
			broken := newVmapProbeObject(t, memory.owner, "broken")
			broken.ElemSize = 152
			buildVSliceForProbe(t, instance, broken, &broken.Primary, 70, 7)
			buildVSliceForProbe(t, instance, broken, &broken.Secondary, 70, 8)
			require.True(t, broken.Primary.Next.IsNil())
			repair := tc.corrupt(broken)

			require.NoError(t, updateObjects(t, memory, &valid.Header, &broken.Header))
			require.Zero(t, valid.Header.Entity.AbsVmap)
			require.Zero(t, broken.Header.Entity.AbsVmap)
			module, err := cpconfig.NewBlackhole(memory.owner, "probe-mod")
			require.NoError(t, err)
			for _, name := range []string{"valid", "broken"} {
				_, err = cpconfig.LinkObject(module, vmapProbeType, name)
				require.NoError(t, err)
			}
			generation := instance.Cp.CpConfigGen.Get().Gen + 1
			err = updateModules(t, memory, module)
			require.Equal(t, &cpconfig.PrepareError{
				Gen:    generation,
				Kind:   "object",
				Type:   vmapProbeType,
				Name:   "broken",
				Worker: 0,
				Errno:  syscall.EINVAL,
			}, err)
			publishProbeLink(t, memory.Dataplane, memory.owner, "reload-sink", "")
			after := witness.StatsAtPrepare
			require.Equal(t, before.ActiveEntities, after.ActiveEntities, "the active entities")
			require.Equal(t, before.ActiveDescriptors, after.ActiveDescriptors, "the active descriptors")
			require.Equal(t, before.ActiveExtents, after.ActiveExtents, "the active extents")
			require.Equal(t, before.ActiveBytes, after.ActiveBytes, "the active bytes")
			require.Equal(t, before.MountCount+1, after.MountCount, "the refused update mounted the valid object")
			require.Equal(t, before.MunmapCalls+1, after.MunmapCalls, "the refusal released that mount")

			repair()
			require.NoError(t, updateModules(t, memory, module))
			require.NotZero(t, valid.Header.Entity.AbsVmap)
			require.NotZero(t, broken.Header.Entity.AbsVmap)
			requireWorkersRunPublished(t, memory)
		})
	}
}

// Test_Vmap_ObjectRefusalKeepsPublished verifies that an object's commit
// hook refusing on one worker refuses the generation, naming the object,
// the worker and the errno.
//
// The previous generation stays published and running, and the next update
// once the object accepts publishes.
func Test_Vmap_ObjectRefusalKeepsPublished(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	memory := &publishedFixture{Dataplane: dataplane, owner: owner}
	object := newVmapProbeObject(t, owner, "refusing")
	object.Refusal = syscall.EIO
	object.RefusingWorker = 1
	require.NoError(t, updateObjects(t, memory, &object.Header))
	before := sharedState(memory)
	generation := before.Published.Gen + 1
	module, err := cpconfig.NewBlackhole(owner, "probe-mod")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, vmapProbeType, "refusing")
	require.NoError(t, err)

	err = updateModules(t, memory, module)

	require.Equal(t, &cpconfig.PrepareError{
		Gen:    generation,
		Kind:   "object",
		Type:   vmapProbeType,
		Name:   "refusing",
		Worker: 1,
		Errno:  syscall.EIO,
	}, err)
	requireLeftAsFound(t, before, memory, module)
	requireWorkersRunPublished(t, memory)

	object.Refusal = 0
	publishProbeLink(t, dataplane, owner, "probe-mod", "refusing")
	require.Equal(t, generation, memory.Instance().Cp.CpConfigGen.Get().Gen, "the next update publishes")
	requireWorkersRunPublished(t, memory)
}
