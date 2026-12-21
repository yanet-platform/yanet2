//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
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
	vmapProbeObjectSize = 1288
)

// vmapProbeStats mirrors C struct dp_vmap_stats (80 bytes).
type vmapProbeStats struct {
	ActiveEntities    uint64
	RetiredEntities   uint64
	ActiveDescriptors uint64
	ActiveExtents     uint64
	ActiveBytes       uint64
	MountCount        uint64
	CacheHitCount     uint64
	MmapCalls         uint64
	MunmapCalls       uint64
	ReapCount         uint64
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
	entity := &object.Header.Entity
	require.NoError(t, sdk.FreeVSlice(ctx, entity, &object.Primary))
	require.NoError(t, sdk.FreeVSlice(ctx, entity, &object.Secondary))
	require.NoError(t, sdk.FreeVSlice(ctx, entity, &object.Single))
	require.NoError(t, sdk.FreeVSlice(ctx, entity, &object.EmptyDesc))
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
	ctx := &object.Header.Entity.MemoryContext
	require.NoError(t, sdk.BuildZeroedVSlice(ctx, &object.Header.Entity, field, elemCount*elemSize))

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
	extents := unsafe.Slice(field.Extents.Get(), field.ExtentCount)
	out := make([]byte, 0, vsliceBytes(field))
	for idx := range extents {
		out = append(out, unsafe.Slice(extents[idx].Block.Get(), extents[idx].Bytes)...)
	}
	return out
}

// vsliceBytes sums the bytes of a descriptor's extents.
func vsliceBytes(field *shm.VSlice[byte]) uint64 {
	extents := unsafe.Slice(field.Extents.Get(), field.ExtentCount)
	var total uint64
	for idx := range extents {
		total += extents[idx].Bytes
	}
	return total
}

// extentRuns counts the runs of a descriptor's extents that follow each other
// in shared memory, and so in the backing file the storage maps whole.
func extentRuns(field *shm.VSlice[byte]) uint64 {
	extents := unsafe.Slice(field.Extents.Get(), field.ExtentCount)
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
// Each resolved view reports the bytes of its extents. The fresh pool leaves
// some extents adjacent in the backing file, and each such run maps with one
// call.
func Test_Vmap_ObjectRoundTrip(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	instance := dataplane.Instance()
	require.EqualValues(t, 4096, instance.Dp.VmapPageSize)

	obj := newVmapProbeObject(t, owner, "straddle-obj")
	obj.ElemSize = 152
	obj.Seed = 7
	obj.WriteBack = 1

	// Seven pages split into three extents and three pages into two. The
	// single slice fits one block and the empty one takes none.
	const primaryCount = 188
	buildVSliceForProbe(t, instance, obj, &obj.Primary, primaryCount, obj.Seed)
	buildVSliceForProbe(t, instance, obj, &obj.Secondary, 80, obj.Seed+1)
	buildVSliceForProbe(t, instance, obj, &obj.Single, 8, obj.Seed+2)
	entity := &obj.Header.Entity
	require.NoError(t, sdk.BuildZeroedVSlice(&entity.MemoryContext, entity, &obj.EmptyDesc, 0))
	require.EqualValues(t, 3, obj.Primary.ExtentCount)
	require.EqualValues(t, 2, obj.Secondary.ExtentCount)
	require.EqualValues(t, 1, obj.Single.ExtentCount)
	require.EqualValues(t, 5, entity.VmapExtentCount)
	require.NotZero(t, entity.VmapId)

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
	require.Equal(t, obj.Single.Extents.Get().Bytes, obj.SingleBytes, "the linear view spans the one extent")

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
	runs := extentRuns(&obj.Primary) + extentRuns(&obj.Secondary)
	require.Less(t, runs, entity.VmapExtentCount, "the fresh pool leaves adjacent extents")
	stats := obj.StatsAtPrepare
	require.EqualValues(t, 1, stats.ActiveEntities)
	require.Zero(t, stats.RetiredEntities)
	require.EqualValues(t, 2, stats.ActiveDescriptors)
	require.Equal(t, entity.VmapExtentCount, stats.ActiveExtents)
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
	entity := &object.Header.Entity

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
	err := sdk.BuildZeroedVSlice(&entity.MemoryContext, entity, &object.Primary, 3*4096)
	restore()
	for idx := 1; idx < len(pages); idx += 2 {
		shmalloc.Free(allocator, pages[idx], 4096)
	}
	require.NoError(t, err)
	extents := unsafe.Slice(object.Primary.Extents.Get(), object.Primary.ExtentCount)
	require.Len(t, extents, 3)
	require.EqualValues(t, len(extents), extentRuns(&object.Primary), "no two extents adjacent")

	const value = uint64(0x0123456789abcdef)
	cell := object.Primary.ElemLen - extents[2].Bytes/2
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
	require.Equal(t, 1+entity.VmapExtentCount, object.StatsAtPrepare.MmapCalls, "each extent maps with its own call")
}

// Test_Vmap_ReloadRetirementAndAddressReuse verifies that a reload retaining
// an entity performs no remapping, and that an entity deleted in place, whose
// address a new entity takes before any generation drops it, retires when
// the next generation mounts the replacement and releases its reservation in
// one unmap.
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
	firstVmapID := obj1.Header.Entity.VmapId
	require.NotZero(t, firstVmapID)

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
	require.Equal(t, statsG1.CacheHitCount+1, statsG2.CacheHitCount)

	// G3 unlinks the object, whose delete then cuts it out of the
	// published generation in place. The dataplane sees no generation
	// without it.
	publishProbeLink(t, dataplane, owner, "probe-mod", "")
	published := instance.Cp.CpConfigGen.Get()
	require.NoError(t, cpconfig.DeleteObject(instance, vmapProbeType, "lifecycle-obj", deliver))
	require.Equal(t, published, instance.Cp.CpConfigGen.Get(), "delete must cut in place")

	// G4 frees the object so the allocator recycles its address and its
	// descriptors' addresses for a replacement with a fresh identifier.
	freeVmapProbeObject(t, obj1)
	obj2 := newVmapProbeObject(t, owner, "lifecycle-obj")
	require.Equal(t, firstAddress, unsafe.Pointer(obj2), "allocator must recycle freed object address for ABA check")
	obj2.ElemSize = 152
	obj2.Seed = 41
	buildVSliceForProbe(t, instance, obj2, &obj2.Primary, 70, obj2.Seed)
	buildVSliceForProbe(t, instance, obj2, &obj2.Secondary, 55, obj2.Seed+1)
	require.Greater(t, obj2.Header.Entity.VmapId, firstVmapID)

	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj2.Header}, deliver))
	publishProbeLink(t, dataplane, owner, "probe-mod", "lifecycle-obj")
	statsG4 := obj2.StatsAtPrepare
	require.EqualValues(t, 1, statsG4.ActiveEntities)
	require.Zero(t, statsG4.RetiredEntities)
	require.EqualValues(t, 2, statsG4.MountCount)
	require.EqualValues(t, 1, statsG4.MunmapCalls, "retiring entity with two fields must release in one munmap")
	require.EqualValues(t, 1, statsG4.ReapCount)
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

// Test_Vmap_RefusalLeavesMountsAsFound verifies that a generation a module
// refuses after its sync leaves the mounts as the last accepted generation
// had them.
//
// The refused generation mounts a new multi-extent object and drops the
// mounted witness, replacing it with an object of its name that maps
// nothing. The refusal names the module, the worker and the errno. It
// releases the new mount in one unmap and retires nothing, so the next
// generation finds the witness mount as a cache hit with the active
// mappings it had before.
func Test_Vmap_RefusalLeavesMountsAsFound(t *testing.T) {
	memory, witness := newVmapChainFixture(t)
	instance := memory.Instance()
	before := witness.StatsAtPrepare

	require.NoError(t, memory.ProbePrepare("blackhole", nativetest.PrepareProbe{
		PreparedSize: prepareBufferSize,
		Refusal:      syscall.EIO,
	}))
	added := newVmapProbeObject(t, memory.owner, "added")
	added.ElemSize = 152
	buildVSliceForProbe(t, instance, added, &added.Primary, 70, 5)
	replacement := newVmapProbeObject(t, memory.owner, "witness")

	err := updateObjects(t, memory, &added.Header, &replacement.Header)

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
	require.Zero(t, after.RetiredEntities, "nothing retired")
	require.Equal(t, before.CacheHitCount+1, after.CacheHitCount, "the next generation finds the witness mount")
	require.Equal(t, before.MountCount+1, after.MountCount, "the refused generation mounted the added object")
	require.Equal(t, before.MunmapCalls+1, after.MunmapCalls, "the refusal released that mount")
	require.Equal(t, before.ReapCount, after.ReapCount, "the release is no reap")

	freeVmapProbeObject(t, replacement)
	freeVmapProbeObject(t, added)
}

// Test_Vmap_SyncRefusalReleasesEarlierMounts verifies that a sync refused
// by an object's broken descriptor releases the mount it made for an
// object before it, and names the broken object with no worker.
//
// One update adds both objects. The broken one declares an extent more
// than its descriptors link. A witness object's next prepare shows the
// active mappings unchanged, with the released mount's map and unmap.
func Test_Vmap_SyncRefusalReleasesEarlierMounts(t *testing.T) {
	memory, witness := newVmapChainFixture(t)
	instance := memory.Instance()
	before := witness.StatsAtPrepare
	generation := instance.Cp.CpConfigGen.Get().Gen + 1
	valid := newVmapProbeObject(t, memory.owner, "valid")
	valid.ElemSize = 152
	buildVSliceForProbe(t, instance, valid, &valid.Primary, 70, 5)
	broken := newVmapProbeObject(t, memory.owner, "broken")
	broken.ElemSize = 152
	buildVSliceForProbe(t, instance, broken, &broken.Primary, 70, 7)
	broken.Header.Entity.VmapExtentCount++

	err := updateObjects(t, memory, &valid.Header, &broken.Header)

	require.Equal(t, &cpconfig.PrepareError{
		Gen:    generation,
		Kind:   "object",
		Type:   vmapProbeType,
		Name:   "broken",
		Worker: -1,
		Errno:  syscall.EINVAL,
	}, err)
	publishProbeLink(t, memory.Dataplane, memory.owner, "reload-sink", "")
	after := witness.StatsAtPrepare
	require.Equal(t, before.ActiveEntities, after.ActiveEntities, "the active entities")
	require.Equal(t, before.ActiveDescriptors, after.ActiveDescriptors, "the active descriptors")
	require.Equal(t, before.ActiveExtents, after.ActiveExtents, "the active extents")
	require.Equal(t, before.ActiveBytes, after.ActiveBytes, "the active bytes")
	require.Equal(t, before.MountCount+1, after.MountCount, "the refused sync mounted the valid object")
	require.Equal(t, before.MunmapCalls+1, after.MunmapCalls, "the refusal released that mount")

	broken.Header.Entity.VmapExtentCount--
	freeVmapProbeObject(t, broken)
	freeVmapProbeObject(t, valid)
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
