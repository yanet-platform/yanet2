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
	PrepareCnt     uint64

	PrimaryVbase         uint64
	SecondaryVbase       uint64
	SingleVbase          uint64
	SingleExpectedLinear uint64
	EmptyWasNull         uint64
	PrimaryMismatches    uint64
	SecondaryMismatches  uint64
	SingleMismatches     uint64
	WroteBack            uint64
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
		Workers:     2,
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
	out := make([]byte, 0, field.TotalBytes)
	for idx := range extents {
		out = append(out, unsafe.Slice(extents[idx].Block.Get(), extents[idx].Bytes)...)
	}
	return out
}

// Test_Vmap_ObjectRoundTrip verifies that an object's multi-extent slices of
// 152-byte elements straddling extent boundaries pack tightly in one
// dataplane reservation, read identically across boundaries and write back
// visibly to linear shared memory, while its single-extent and empty slices
// resolve to linear memory and NULL without any mapping.
func Test_Vmap_ObjectRoundTrip(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	instance := dataplane.Instance()
	require.EqualValues(t, 4096, instance.Dp.VmapPageSize)
	require.Positive(t, instance.Dp.VmapVmaBudget)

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

	// Both multi-extent descriptors share one reservation with no guard gap.
	packedAdjacent := obj.SecondaryVbase+obj.Secondary.TotalBytes == obj.PrimaryVbase ||
		obj.PrimaryVbase+obj.Primary.TotalBytes == obj.SecondaryVbase
	require.True(
		t,
		packedAdjacent,
		"descriptors must pack tightly in one reservation (primary=%#x+%d, secondary=%#x+%d)",
		obj.PrimaryVbase,
		obj.Primary.TotalBytes,
		obj.SecondaryVbase,
		obj.Secondary.TotalBytes,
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

	// One reservation plus one mapping per extent: the single and empty
	// slices map nothing.
	stats := obj.StatsAtPrepare
	require.EqualValues(t, 1, stats.ActiveEntities)
	require.Zero(t, stats.RetiredEntities)
	require.EqualValues(t, 2, stats.ActiveDescriptors)
	require.Equal(t, entity.VmapExtentCount, stats.ActiveExtents)
	require.Equal(t, obj.Primary.TotalBytes+obj.Secondary.TotalBytes, stats.ActiveBytes)
	require.EqualValues(t, 1, stats.MountCount)
	require.Equal(t, 1+entity.VmapExtentCount, stats.MmapCalls)
	require.Zero(t, stats.MunmapCalls)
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
	require.Equal(t, 1+obj1.Header.Entity.VmapExtentCount, statsG1.MmapCalls)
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
		Workers:     2,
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

// Test_Vmap_RefusalReleasesNewMount verifies that a generation a module
// refuses after the generation mounted a new multi-extent object keeps no
// mount of it.
//
// The refusal names the module, the worker and the errno. A witness
// object stays mounted throughout, and the next generation prepares it
// with the active mappings it had before the refusal, which released the
// new mount in one unmap.
func Test_Vmap_RefusalReleasesNewMount(t *testing.T) {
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
	require.NotZero(t, added.Header.Entity.VmapExtentCount)

	err := updateObjects(t, memory, &added.Header)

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
	require.Zero(t, after.RetiredEntities, "nothing awaits a reap")
	require.Equal(t, before.MountCount+1, after.MountCount, "the refused generation mounted the added object")
	require.Equal(t, before.MunmapCalls+1, after.MunmapCalls, "the refusal released that mount")
	require.Equal(t, before.ReapCount, after.ReapCount, "the release is no reap")

	freeVmapProbeObject(t, added)
}

// Test_Vmap_RefusalKeepsDroppedMount verifies that a refused generation
// that drops a mounted object retires nothing.
//
// The refused generation replaces the object with one of its name that
// maps nothing. The next generation still carries the mounted object and
// finds its mount as a cache hit, with no remount and no unmap.
func Test_Vmap_RefusalKeepsDroppedMount(t *testing.T) {
	memory, mounted := newVmapChainFixture(t)
	before := mounted.StatsAtPrepare

	require.NoError(t, memory.ProbePrepare("blackhole", nativetest.PrepareProbe{
		PreparedSize: prepareBufferSize,
		Refusal:      syscall.EIO,
	}))
	replacement := newVmapProbeObject(t, memory.owner, "witness")

	err := updateObjects(t, memory, &replacement.Header)

	var refusal *cpconfig.PrepareError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, syscall.EIO, refusal.Errno)

	require.NoError(t, memory.ProbePrepare("blackhole", nativetest.PrepareProbe{}))
	publishProbeLink(t, memory.Dataplane, memory.owner, "reload-sink", "")
	after := mounted.StatsAtPrepare
	require.Equal(t, before.CacheHitCount+1, after.CacheHitCount, "the next generation finds the mount")
	require.Equal(t, before.MountCount, after.MountCount, "no remount")
	require.Equal(t, before.MunmapCalls, after.MunmapCalls, "no unmap")
	require.Zero(t, after.RetiredEntities, "nothing retired")

	freeVmapProbeObject(t, replacement)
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

// Test_Vmap_UnboundDescriptorRefused verifies that an object whose commit
// hook resolves a descriptor the sync never validated refuses the
// generation with EINVAL, naming the object and the first worker.
//
// The descriptor claims one extent with no extents array, which no sync
// visits. The previous generation stays published and running, and nothing
// leaks.
func Test_Vmap_UnboundDescriptorRefused(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	memory := &publishedFixture{Dataplane: dataplane, owner: owner}
	object := newVmapProbeObject(t, owner, "unbound")
	object.Single = shm.VSlice[byte]{ElemLen: 1, ExtentCount: 1}
	require.NoError(t, updateObjects(t, memory, &object.Header))
	before := sharedState(memory)
	module, err := cpconfig.NewBlackhole(owner, "probe-mod")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, vmapProbeType, "unbound")
	require.NoError(t, err)

	err = updateModules(t, memory, module)

	require.Equal(t, &cpconfig.PrepareError{
		Gen:    before.Published.Gen + 1,
		Kind:   "object",
		Type:   vmapProbeType,
		Name:   "unbound",
		Worker: 0,
		Errno:  syscall.EINVAL,
	}, err)
	requireLeftAsFound(t, before, memory, module)
	requireWorkersRunPublished(t, memory)

	// The descriptor owns no extents for the teardown to free.
	object.Single = shm.VSlice[byte]{}
}

// Test_Vmap_BudgetExceededRefusedWithoutLeak verifies that the dataplane
// refuses a generation exceeding its virtual memory area budget with
// ENOSPC, naming no entity.
//
// The prior generation stays active, no shared memory leaks and the
// refused generation maps nothing.
func Test_Vmap_BudgetExceededRefusedWithoutLeak(t *testing.T) {
	dataplane, owner := newVmapDataplane(t)
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)

	savedBudget := instance.Dp.VmapVmaBudget
	instance.Dp.VmapVmaBudget = 5
	defer func() { instance.Dp.VmapVmaBudget = savedBudget }()

	// Seven pages split into three extents each.
	obj1 := newVmapProbeObject(t, owner, "budget-a")
	require.NoError(t, sdk.BuildZeroedVSlice(&obj1.Header.Entity.MemoryContext, &obj1.Header.Entity, &obj1.Primary, 7*4096))
	require.EqualValues(t, 3, obj1.Header.Entity.VmapExtentCount)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj1.Header}, deliver))

	cpFreeBefore := shmalloc.FreeSize(&instance.Cp.BlockAllocator)
	oldGen := instance.Cp.CpConfigGen.Get()

	obj2 := newVmapProbeObject(t, owner, "budget-b")
	require.NoError(t, sdk.BuildZeroedVSlice(&obj2.Header.Entity.MemoryContext, &obj2.Header.Entity, &obj2.Primary, 7*4096))
	require.EqualValues(t, 3, obj2.Header.Entity.VmapExtentCount)

	err := cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj2.Header}, deliver)
	require.Equal(t, &cpconfig.PrepareError{Gen: oldGen.Gen + 1, Worker: -1, Errno: syscall.ENOSPC}, err)
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.ErrorIs(t, err, cpconfig.ErrPrecondition)
	require.Equal(t, oldGen, instance.Cp.CpConfigGen.Get(), "failed publish must keep prior generation active")
	require.Equal(t, cpFreeBefore, shmalloc.FreeSize(&instance.Cp.BlockAllocator), "rejected generation must leak zero bytes")

	// The next generation prepares obj1 with the mappings of its own
	// mount alone: the refused one mapped nothing.
	publishProbeLink(t, dataplane, owner, "probe-mod", "budget-a")
	stats := obj1.StatsAtPrepare
	require.EqualValues(t, 1, stats.MountCount)
	require.Equal(t, 1+obj1.Header.Entity.VmapExtentCount, stats.MmapCalls)
	require.Zero(t, stats.MunmapCalls)

	// Under the 1 GiB hugepage policy, with a zero budget, a slice that
	// would split on 4 KiB pages takes one block and publishes, while the
	// multi-extent object is still refused.
	savedPageSize := instance.Dp.VmapPageSize
	instance.Dp.VmapPageSize = 1 << 30
	instance.Dp.VmapVmaBudget = 0
	defer func() { instance.Dp.VmapPageSize = savedPageSize }()

	singleObj := newVmapProbeObject(t, owner, "budget-a")
	require.NoError(t, sdk.BuildZeroedVSlice(&singleObj.Header.Entity.MemoryContext, &singleObj.Header.Entity, &singleObj.Single, 3*4096))
	require.EqualValues(t, 1, singleObj.Single.ExtentCount)
	require.Zero(t, singleObj.Header.Entity.VmapExtentCount)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{&singleObj.Header}, deliver))

	err = cpconfig.UpdateObjects(instance, []*layout.CpObject{&obj2.Header}, deliver)
	require.ErrorIs(t, err, syscall.ENOSPC)

	freeVmapProbeObject(t, obj2)
	freeVmapProbeObject(t, obj1)
}
