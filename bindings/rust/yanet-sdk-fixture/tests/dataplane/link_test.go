//go:build sdk_rust_fixtures

package dataplane_test

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// ringType is the type of the ring object, an object type other than the
// state's.
const ringType = "ring"

// withRing also loads the ring object type.
func withRing(config *nativetest.Config) {
	config.ObjectTypes = append(config.ObjectTypes, ringType)
}

// buildStash builds a stash configuration named name linking the state object
// named state over the agent, without registering it for cleanup.
func buildStash(owner *agent.Agent, name, state string) (*sdkfixture.StashHandle, error) {
	return sdkfixture.NewStashConfig(owner, name, state)
}

// stashInstance builds a stash configuration named name linking the state
// object named state, as an instance of the module type stash.
func (m *bed) stashInstance(name, state string) *instance {
	m.t.Helper()

	config, err := buildStash(m.agent, name, state)
	require.NoError(m.t, err)
	m.freeAtEnd(config)
	return &instance{moduleType: "stash", name: name, config: config}
}

// Test_Stash_Lookup_ExactNames verifies that malformed names cannot
// resolve to a valid prefix, even at the native field limit.
func Test_Stash_Lookup_ExactNames(t *testing.T) {
	bed := newBed(t)
	moduleName := strings.Repeat("m", len(layout.CpModule{}.Name)-1)
	objectName := strings.Repeat("s", len(layout.CpObject{}.Name)-1)
	state := bed.state(objectName, 10)
	bed.publishObjects(state, bed.state("target", 20))
	stash := bed.stashInstance(moduleName, "target")
	bed.publishModules(stash)
	generation, err := bed.instance.Pin()
	require.NoError(t, err)
	defer generation.Release()

	module := sdk.LookupModule[sdkfixture.StashModule](generation, moduleName)
	object := sdk.LookupObject[sdkfixture.StateObject](generation, objectName)
	require.Same(t, stash.config.Header(), &module.Header)
	require.Same(t, state.Header(), &object.Header)
	for _, suffix := range []string{"x", "\x00extra"} {
		require.Nil(t, sdk.LookupModule[sdkfixture.StashModule](generation, moduleName+suffix))
		require.Nil(t, sdk.LookupObject[sdkfixture.StateObject](generation, objectName+suffix))
	}
	require.Nil(t, sdk.LookupObject[sdkfixture.StateObject](generation, "target\x00suffix"))
	require.Nil(t, sdk.LookupModule[sdkfixture.StashModule](generation, "missing"))
	require.Nil(t, sdk.LookupObject[sdkfixture.StateObject](generation, "missing"))
	require.Nil(t, sdk.LookupModule[sdkfixture.TallyModule](generation, moduleName))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		sdk.LookupModule[sdkfixture.StashModule](generation, moduleName)
		sdk.LookupObject[sdkfixture.StateObject](generation, objectName)
		sdk.LookupModule[sdkfixture.StashModule](generation, "missing")
		sdk.LookupObject[sdkfixture.StateObject](generation, "missing")
	}))
}

// Test_Stash_Lookup_HeldGeneration verifies that both reads use the
// caller's pin across independent replacements.
func Test_Stash_Lookup_HeldGeneration(t *testing.T) {
	bed, state, stash := servedStashInstance(t)
	before, err := bed.instance.Pin()
	require.NoError(t, err)
	defer before.Release()
	require.Nil(t, sdk.LookupModule[sdkfixture.StashModule](before, "stash\x00suffix"))
	replacement := bed.state("state", 21)
	bed.publishObjects(replacement)
	current := bed.stashInstance("stash", "state")
	bed.publishModules(current)

	require.Same(t, stash.config.Header(), &sdk.LookupModule[sdkfixture.StashModule](before, "stash").Header)
	require.Same(t, state.Body(), &sdk.LookupObject[sdkfixture.StateObject](before, "state").Body)
	require.ErrorIs(t, state.Free(), cpconfig.ErrStillReferenced)
	after, err := bed.instance.Pin()
	require.NoError(t, err)
	defer after.Release()
	require.Same(t, current.config.Header(), &sdk.LookupModule[sdkfixture.StashModule](after, "stash").Header)
	require.Same(t, replacement.Body(), &sdk.LookupObject[sdkfixture.StateObject](after, "state").Body)
}

// Test_Stash_LinkState_RefusalPreservesTheTarget verifies that a refusal
// leaves the second index intact and relinking the first reuses index zero.
func Test_Stash_LinkState_RefusalPreservesTheTarget(t *testing.T) {
	bed := newBed(t)
	config, err := sdk.BuildModule(bed.agent, "stash", func(root *sdkfixture.StashModule) error {
		if err := root.LinkState("first"); err != nil {
			return err
		}
		if err := root.LinkState("second"); err != nil {
			return err
		}
		require.ErrorIs(t, root.LinkState("bad\x00name"), cpconfig.ErrInvalidName)
		require.EqualValues(t, 1, root.Body.State.Index)
		return root.LinkState("first")
	})
	require.NoError(t, err)
	require.Zero(t, config.Body().State.Index)
	require.EqualValues(t, 2, config.Header().ObjectCount)
	require.NoError(t, config.Free())
	require.Equal(t, bed.baseline, bed.agent.FreeSize())
}

// servedStash publishes a state object named state from seed 10 and serves a
// stash linking it before a forwarding instance.
func servedStash(t *testing.T) (*bed, *sdkfixture.StateHandle) {
	t.Helper()

	bed, object, _ := servedStashInstance(t)
	return bed, object
}

// servedStashInstance is servedStash that also returns the stash instance.
func servedStashInstance(t *testing.T) (*bed, *sdkfixture.StateHandle, *instance) {
	t.Helper()

	bed := newBed(t)
	object := bed.state("state", 10)
	bed.publishObjects(object)
	stash := bed.stashInstance("stash", "state")
	bed.serveBeforeForward(stash)
	return bed, object, stash
}

// Test_Stash_Build_OverlongStateName_IsInvalidArgument verifies that a link to
// an object name C would cut short is refused before C sees it.
func Test_Stash_Build_OverlongStateName_IsInvalidArgument(t *testing.T) {
	bed := newBed(t)

	_, err := buildStash(bed.agent, "stash", strings.Repeat("s", len(layout.CpObject{}.Name)))

	require.ErrorIs(t, err, cpconfig.ErrInvalidName)
}

// Test_Stash_Build_OverlongStateName_ReturnsMemoryToBaseline verifies that a
// build whose link is refused gives back every block it took.
func Test_Stash_Build_OverlongStateName_ReturnsMemoryToBaseline(t *testing.T) {
	bed := newBed(t)

	_, err := buildStash(bed.agent, "stash", strings.Repeat("s", len(layout.CpObject{}.Name)))

	require.Error(t, err)
	require.Equal(t, bed.baseline, bed.agent.FreeSize())
}

// Test_Stash_Build_LongestStateName_IsAccepted verifies that a link to an
// object name filling its C field with the terminator is built.
func Test_Stash_Build_LongestStateName_IsAccepted(t *testing.T) {
	bed := newBed(t)

	config, err := buildStash(bed.agent, "stash", strings.Repeat("s", len(layout.CpObject{}.Name)-1))

	require.NoError(t, err)
	require.NoError(t, config.Free())
}

// Test_Stash_Build_EachAllocationRefused_ReturnsMemoryToBaseline verifies
// that a build refused at any of its allocations refuses as exhausted and
// gives back all it took.
func Test_Stash_Build_EachAllocationRefused_ReturnsMemoryToBaseline(t *testing.T) {
	bed := newBed(t)

	sweepAllocations(t, bed.agent, func(owner *agent.Agent) (func() error, error) {
		config, err := buildStash(owner, "stash", "state")
		if err != nil {
			return nil, err
		}
		return config.Free, nil
	})
}

// Test_Stash_Install_ObjectUnpublished_IsFailedPrecondition verifies that a
// configuration linking an object no generation holds is not installed.
func Test_Stash_Install_ObjectUnpublished_IsFailedPrecondition(t *testing.T) {
	bed := newBed(t)
	stash := bed.stashInstance("stash", "state")

	err := bed.updateModules(stash)

	require.ErrorIs(t, err, cpconfig.ErrMissingObject)
}

// Test_Stash_Install_ObjectUnpublished_ReturnsMemoryToBaseline verifies that a
// refused install keeps nothing of the configuration once it is freed.
func Test_Stash_Install_ObjectUnpublished_ReturnsMemoryToBaseline(t *testing.T) {
	bed := newBed(t)
	stash := bed.stashInstance("stash", "state")
	require.Error(t, bed.updateModules(stash))

	require.NoError(t, stash.config.Free())

	require.Equal(t, bed.baseline, bed.agent.FreeSize())
}

// Test_Stash_Install_ObjectOfAnotherType_IsFailedPrecondition verifies that a
// link resolves by type and name: an object of another type under the linked
// name does not satisfy it.
func Test_Stash_Install_ObjectOfAnotherType_IsFailedPrecondition(t *testing.T) {
	bed := newBed(t, withRing)
	ring := shmalloc.AllocNode[layout.CpObject](&bed.agent.Agent.MemoryContext, 0)
	require.NotNil(t, ring)
	require.NoError(t, cpconfig.InitObject(ring, bed.agent, ringType, "state"))
	require.NoError(t, cpconfig.UpdateObjects(bed.instance, []*layout.CpObject{ring}, bed.deliver()))
	stash := bed.stashInstance("stash", "state")

	err := bed.updateModules(stash)

	require.ErrorIs(t, err, cpconfig.ErrMissingObject)
}

// Test_Stash_DeleteObject_Linked_IsBusy verifies that an object a published
// configuration links is not deleted.
func Test_Stash_DeleteObject_Linked_IsBusy(t *testing.T) {
	bed := newBed(t)
	object := bed.state("state", 10)
	bed.publishObjects(object)
	bed.publishModules(bed.stashInstance("stash", "state"))

	err := bed.deleteState("state")

	require.ErrorIs(t, err, cpconfig.ErrObjectLinked)
}

// Test_Stash_DeleteObject_Linked_KeepsTheObjectServed verifies that a refused
// delete leaves the object in the generation, still written by the module
// linking it.
func Test_Stash_DeleteObject_Linked_KeepsTheObjectServed(t *testing.T) {
	bed, object := servedStash(t)
	require.ErrorIs(t, bed.deleteState("state"), cpconfig.ErrObjectLinked)

	bed.run(0, arpFrames(1)...)

	require.Equal(t, []uint64{20, 11, 12, 13}, slots(t, object))
}

// Test_Stash_DeleteObject_Unlinked_Succeeds verifies that an object is
// deleted once the configuration that linked it is replaced by one linking
// another object.
func Test_Stash_DeleteObject_Unlinked_Succeeds(t *testing.T) {
	bed, _ := servedStash(t)
	bed.publishObjects(bed.state("other", 20))
	bed.publishModules(bed.stashInstance("stash", "other"))

	err := bed.deleteState("state")

	require.NoError(t, err)
}

// Test_Stash_Run_WritesTheLinkedSlots verifies that the module adds, per
// packet, the seed the linked object prepared for the worker to the slot its
// first byte selects.
func Test_Stash_Run_WritesTheLinkedSlots(t *testing.T) {
	bed, object, _ := servedStashInstance(t)

	bed.run(0, arpFrames(6)...)

	require.Equal(t, []uint64{30, 31, 22, 23}, slots(t, object))
}

// Test_Stash_Run_AddsToTheLockedCount verifies that the module adds one per
// packet to the linked object's locked count, from the seed the control
// plane wrote there.
func Test_Stash_Run_AddsToTheLockedCount(t *testing.T) {
	bed, object := servedStash(t)

	bed.run(0, arpFrames(3)...)

	require.Equal(t, uint64(13), sdkfixture.StateLocked(object.Body()))
}

// Test_Stash_Run_LockedCount_CountsEveryAddUnderContention verifies that
// adds from control-plane goroutines and from workers running packets, all
// under the count's lock, are each counted once.
//
// The workers take the lock in the plugin and the goroutines in Go, on the
// same 32-bit word. Everyone starts together, the goroutines add until the
// workers stop, and the workers run at least one round that starts after a
// goroutine has added, so the two always overlap and a lost add means they
// do not exclude each other.
func Test_Stash_Run_LockedCount_CountsEveryAddUnderContention(t *testing.T) {
	const goroutines, minRounds, packets = 4, 1000, 32
	bed, object := servedStash(t)
	body := object.Body()
	frames := make([][][]byte, 0, packets)
	for _, frame := range arpFrames(packets) {
		frames = append(frames, [][]byte{frame})
	}

	start := make(chan struct{})
	var stopped atomic.Bool
	var adds atomic.Uint64
	rounds := 0
	var group errgroup.Group
	group.Go(func() error {
		defer stopped.Store(true)
		<-start
		for overlapped := false; rounds < minRounds || !overlapped; rounds++ {
			overlapped = adds.Load() > 0
			if _, err := bed.harness.SegmentedRound(rounds%workerCount, 0, frames...); err != nil {
				return err
			}
		}
		return nil
	})
	for range goroutines {
		group.Go(func() error {
			<-start
			for !stopped.Load() {
				sdkfixture.StateLockedAdd(body, 1)
				adds.Add(1)
			}
			return nil
		})
	}
	close(start)
	require.NoError(t, group.Wait())

	want := 10 + adds.Load() + uint64(rounds*packets)
	require.Equal(t, want, sdkfixture.StateLocked(body))
}

// Test_Stash_Run_ObjectWithoutSlots_PassesEveryPacket verifies that the
// module passes the packets on when the linked object has no slot to write.
func Test_Stash_Run_ObjectWithoutSlots_PassesEveryPacket(t *testing.T) {
	bed := newBed(t)
	bed.publishObjects(bed.stateOf("state", 10, 0))
	bed.serveBeforeForward(bed.stashInstance("stash", "state"))
	frames := arpFrames(2)

	result := bed.run(1, frames...)

	require.Equal(t, []fate{fateOutput, fateOutput}, fatesOf(result, frames))
}

// Test_Stash_Run_PassesEveryPacket verifies that the module passes the packets
// on to the forwarding instance after it.
func Test_Stash_Run_PassesEveryPacket(t *testing.T) {
	bed, _ := servedStash(t)
	frames := arpFrames(3)

	result := bed.run(0, frames...)

	require.Equal(t, []fate{fateOutput, fateOutput, fateOutput}, fatesOf(result, frames))
}

// Test_Stash_Run_AfterObjectReplace_WritesTheNewObject verifies that a
// same-name upsert of the object switches the unchanged configuration to the
// new object.
func Test_Stash_Run_AfterObjectReplace_WritesTheNewObject(t *testing.T) {
	bed, old := servedStash(t)
	replacement := bed.state("state", 20)
	bed.publishObjects(replacement)

	bed.run(0, arpFrames(1)...)

	require.Equal(t, [][]uint64{{10, 11, 12, 13}, {40, 21, 22, 23}}, [][]uint64{slots(t, old), slots(t, replacement)})
}

// Test_Stash_ObjectReplace_ReleasesTheOldObject verifies that an object
// replaced under a configuration linking it is freed and gives back what its
// build took.
func Test_Stash_ObjectReplace_ReleasesTheOldObject(t *testing.T) {
	bed, old, _ := servedStashInstance(t)
	before := bed.used()
	replacement := bed.state("state", 20)
	cost := bed.used() - before
	bed.publishObjects(replacement)
	published := bed.used()

	require.NoError(t, old.Free())

	require.Equal(t, published-cost, bed.used())
}

// Test_Stash_ConfigReplace_KeepsTheObjectState verifies that the state of a
// linked object outlives the configuration linking it: the configuration that
// replaces it writes on the same object.
func Test_Stash_ConfigReplace_KeepsTheObjectState(t *testing.T) {
	bed, object := servedStash(t)
	bed.run(0, arpFrames(1)...)

	bed.publishModules(bed.stashInstance("stash", "state"))
	bed.run(0, arpFrames(1)...)

	require.Equal(t, []uint64{30, 11, 12, 13}, slots(t, object))
}

// Test_Stash_ObjectWorkerSlot_CountsPerWorker verifies that the module counts
// in the linked object's slot of the worker it runs on, from the seed 10 the
// slots start at: two packets on worker 1 add 11 and 12, one on worker 2 adds
// 11.
func Test_Stash_ObjectWorkerSlot_CountsPerWorker(t *testing.T) {
	bed, _, stash := servedStashInstance(t)

	bed.run(1, arpFrames(2)...)
	bed.run(2, arpFrames(1)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 11 + 12, 2: 11}), bed.counter(stash, "seen"))
}

// Test_Stash_ObjectWorkerSlot_RefusedFreeKeepsProgress verifies that a live
// link protects the worker's slot, region and the object's allocation.
func Test_Stash_ObjectWorkerSlot_RefusedFreeKeepsProgress(t *testing.T) {
	bed, object, stash := servedStashInstance(t)
	bed.run(1, arpFrames(2)...)
	used := bed.used()
	ctx := &object.Header().Entity.MemoryContext
	allocs, frees := ctx.BallocCount, ctx.BfreeCount
	allocated, freed := ctx.BallocSize, ctx.BfreeSize

	err := object.Free()

	require.ErrorIs(t, err, cpconfig.ErrStillReferenced)
	require.Equal(t, used, bed.used())
	require.Equal(t, allocs, ctx.BallocCount)
	require.Equal(t, frees, ctx.BfreeCount)
	require.Equal(t, allocated, ctx.BallocSize)
	require.Equal(t, freed, ctx.BfreeSize)
	bed.publishModules(bed.forwardInstance())
	before := bed.counter(stash, "seen")
	filled := bed.counter(stash, "filled")
	bed.run(1, arpFrames(1)...)
	growth := counterGrowth(t, before, bed.counter(stash, "seen"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 13}), growth)
	require.Equal(t, perWorkerValues(map[int]uint64{1: 26}), counterGrowth(t, filled, bed.counter(stash, "filled")))
}

// Test_Stash_ObjectWorkerSlot_SurvivesConfigReplace verifies that the
// object's slot of a worker outlives the configuration linking it: after a
// replacement, two more packets on worker 1 go on from 12 to 13 and 14, and
// no other worker counts.
func Test_Stash_ObjectWorkerSlot_SurvivesConfigReplace(t *testing.T) {
	bed, _, stash := servedStashInstance(t)
	bed.run(1, arpFrames(2)...)
	replacement := bed.stashInstance("stash", "state")
	replacement.path = stash.path
	bed.publishModules(replacement)
	before := bed.counter(replacement, "seen")

	bed.run(1, arpFrames(1)...)

	first := counterGrowth(t, before, bed.counter(replacement, "seen"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 13}), first)
	bed.run(1, arpFrames(1)...)
	growth := counterGrowth(t, before, bed.counter(replacement, "seen"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 13 + 14}), growth)
}

// Test_Stash_ObjectWorkerSlice_FillsTheRegionOfItsWorker verifies that the
// module changes the linked object's region of the worker it runs on in
// place: each packet adds one to both values, which start at the seed 10, so
// two packets on worker 1 sum to 22 and 24, and one on worker 2 to 22.
func Test_Stash_ObjectWorkerSlice_FillsTheRegionOfItsWorker(t *testing.T) {
	bed, _, stash := servedStashInstance(t)

	bed.run(1, arpFrames(2)...)
	bed.run(2, arpFrames(1)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 22 + 24, 2: 22}), bed.counter(stash, "filled"))
}

// Test_Stash_ObjectWorkerSlice_SurvivesConfigReplace verifies that the
// object's region of a worker outlives the configuration linking it: after a
// replacement, two more packets on worker 1 go on to sums of 26 and 28, and no
// other worker counts.
func Test_Stash_ObjectWorkerSlice_SurvivesConfigReplace(t *testing.T) {
	bed, _, stash := servedStashInstance(t)
	bed.run(1, arpFrames(2)...)
	replacement := bed.stashInstance("stash", "state")
	replacement.path = stash.path
	bed.publishModules(replacement)
	before := bed.counter(replacement, "filled")

	bed.run(1, arpFrames(2)...)

	growth := counterGrowth(t, before, bed.counter(replacement, "filled"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 26 + 28}), growth)
}

// Test_Stash_ObjectWorkerSlot_RestartsWithANewObject verifies that the slots
// live as long as their object: after a same-name object from seed 20
// replaces the one counted from seed 10, two packets on worker 1 count 21 and
// 22.
func Test_Stash_ObjectWorkerSlot_RestartsWithANewObject(t *testing.T) {
	bed, _, stash := servedStashInstance(t)
	bed.run(1, arpFrames(2)...)
	bed.publishObjects(bed.state("state", 20))
	before := bed.counter(stash, "seen")

	bed.run(1, arpFrames(1)...)

	first := counterGrowth(t, before, bed.counter(stash, "seen"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 21}), first)
	bed.run(1, arpFrames(1)...)
	growth := counterGrowth(t, before, bed.counter(stash, "seen"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 21 + 22}), growth)
}

// Test_Stash_ObjectWorkerSlice_RestartsWithANewObject verifies that the
// regions live as long as their object: after a same-name object from seed 20
// replaces the one filled from seed 10, two packets on worker 1 sum to 42 and
// 44.
func Test_Stash_ObjectWorkerSlice_RestartsWithANewObject(t *testing.T) {
	bed, _, stash := servedStashInstance(t)
	bed.run(1, arpFrames(2)...)
	bed.publishObjects(bed.state("state", 20))
	before := bed.counter(stash, "filled")

	bed.run(1, arpFrames(2)...)

	growth := counterGrowth(t, before, bed.counter(stash, "filled"))
	require.Equal(t, perWorkerValues(map[int]uint64{1: 42 + 44}), growth)
}

// gaugeFrames returns frames for the stash's gauge, all different: hold frames,
// whose first byte is even, then release frames, whose first byte is odd.
func gaugeFrames(hold, release int) [][]byte {
	frames := arpFrames(2 * max(hold, release))
	picked := make([][]byte, 0, hold+release)
	for idx := range hold {
		picked = append(picked, frames[2*idx])
	}
	for idx := range release {
		picked = append(picked, frames[2*idx+1])
	}
	return picked
}

// stateGauge returns, per worker, the value of the counter held of the state
// object named state, which the stash keeps as a gauge.
func (m *bed) stateGauge(state string) [][]uint64 {
	m.t.Helper()

	return m.objectCounter(sdkfixture.StateType, state, "held")
}

// Test_Stash_ObjectGauge_KeepsTheLevelOfEachWorker verifies that the module
// raises and lowers the linked object's counter of the worker it runs on:
// three packets held on worker 1 leave 3, two held and one let go on worker 2
// leave 1, and no other worker's value moves.
func Test_Stash_ObjectGauge_KeepsTheLevelOfEachWorker(t *testing.T) {
	bed, _, _ := servedStashInstance(t)

	bed.run(1, gaugeFrames(3, 0)...)
	bed.run(2, gaugeFrames(2, 1)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 3, 2: 1}), bed.stateGauge("state"))
}

// Test_Stash_ObjectGauge_ReadsTheWorkersOwnValue verifies that the module reads
// the gauge of the worker it runs on: while worker 1 holds two, a packet to
// let go on worker 2, which holds none, takes nothing.
func Test_Stash_ObjectGauge_ReadsTheWorkersOwnValue(t *testing.T) {
	bed, _ := servedStash(t)
	bed.run(1, gaugeFrames(2, 0)...)

	bed.run(2, gaugeFrames(0, 1)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 2}), bed.stateGauge("state"))
}

// Test_Stash_ObjectGauge_CarriesOverToASameNameObject verifies that the values
// of the object's counter carry over to an object of the same type and name
// that replaces the one that counted: two held before the replacement and one
// after it make 3 on worker 1.
func Test_Stash_ObjectGauge_CarriesOverToASameNameObject(t *testing.T) {
	bed, _, _ := servedStashInstance(t)
	bed.run(1, gaugeFrames(2, 0)...)
	bed.publishObjects(bed.state("state", 20))

	bed.run(1, gaugeFrames(1, 0)...)

	require.Equal(t, perWorkerValues(map[int]uint64{1: 3}), bed.stateGauge("state"))
}

// Test_Stash_PublishedSeed_ReadsTheLinkedObject verifies that a read of the
// configuration a generation publishes resolves its link to the object the
// same generation holds.
func Test_Stash_PublishedSeed_ReadsTheLinkedObject(t *testing.T) {
	bed, _ := servedStash(t)

	seed, err := sdkfixture.PublishedSeed(bed.instance, "stash")

	require.NoError(t, err)
	require.Equal(t, uint64(10), seed)
}

// Test_Stash_PublishedSeed_Unpublished_IsNotFound verifies that a
// configuration built but not published is not found by a read of what the
// dataplane runs.
func Test_Stash_PublishedSeed_Unpublished_IsNotFound(t *testing.T) {
	bed := newBed(t)
	bed.stashInstance("stash", "state")

	_, err := sdkfixture.PublishedSeed(bed.instance, "stash")

	require.ErrorIs(t, err, cpconfig.ErrNotFound)
}

// Test_Stash_PublishedValues_AfterObjectReplace_ReadsTheNewObject verifies
// that a read follows the generation: once a same-name object from seed 20
// replaces the linked one, the link resolves to the new object.
func Test_Stash_PublishedValues_AfterObjectReplace_ReadsTheNewObject(t *testing.T) {
	bed, _ := servedStash(t)
	bed.publishObjects(bed.state("state", 20))
	values := make([]uint64, stateSlots)

	_, err := sdkfixture.PublishedValues(bed.instance, "stash", values)
	require.NoError(t, err)

	require.Equal(t, []uint64{20, 21, 22, 23}, values)
}

// Test_Stash_PublishedLinks_NamesTheLinkedObject verifies that a read lists
// the objects the published configuration links, by type and name.
func Test_Stash_PublishedLinks_NamesTheLinkedObject(t *testing.T) {
	bed, _ := servedStash(t)

	links, err := sdkfixture.PublishedLinks(bed.instance, "stash")

	require.NoError(t, err)
	require.Equal(t, []sdkfixture.LinkedObject{{Type: sdkfixture.StateType, Name: "state"}}, links)
}

// Test_Stash_PublishedSeed_ReleasesThePin verifies that a read releases its
// pin of the generation: the configuration a later one replaces is freed at
// once.
func Test_Stash_PublishedSeed_ReleasesThePin(t *testing.T) {
	bed, _, stash := servedStashInstance(t)
	_, err := sdkfixture.PublishedSeed(bed.instance, "stash")
	require.NoError(t, err)

	bed.publishModules(bed.stashInstance("stash", "state"))

	require.NoError(t, stash.config.Free())
}
