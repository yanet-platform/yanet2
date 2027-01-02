//go:build linux && (amd64 || arm64)

package zone_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Instance_Pin_RefusesGenerationOutsideInstance verifies that a
// published generation lying outside its instance is refused before its
// reference count is touched.
func Test_Instance_Pin_RefusesGenerationOutsideInstance(t *testing.T) {
	data, dp := craftedStorage(unsafe.Sizeof(layout.CpConfigGen{}))
	outside := (*layout.CpConfigGen)(unsafe.Pointer(&data[dp.StorageSize]))
	dp.CpConfig.Get().CpConfigGen.Set(outside)
	storage, err := zone.FromMemory(data)
	require.NoError(t, err)

	_, err = storage.Instances[0].Pin()
	require.ErrorContains(t, err, "published generation lies outside the instance")
	require.Zero(t, outside.Refcnt)
}

// Test_Generation_Release_LeavesUnpinnedGenerationAlone verifies that
// releasing a generation no pin produced keeps its references.
func Test_Generation_Release_LeavesUnpinnedGenerationAlone(t *testing.T) {
	gen := &layout.CpConfigGen{Refcnt: 1}
	generation := zone.Generation{Gen: gen}

	generation.Release()

	require.Equal(t, uint64(1), atomic.LoadUint64(&gen.Refcnt))
	require.Nil(t, generation.Gen)
}

// newGenerationDataplane returns a dataplane of two workers that loads
// the blackhole module.
func newGenerationDataplane(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{Workers: 2, Modules: []string{"blackhole"}})
}

// superseded returns how many earlier agents of the name still hold
// memory.
func superseded(t *testing.T, instance *zone.Instance, name string) int {
	t.Helper()
	return agentNamed(t, instance, name).Superseded
}

// restartAndRepublish publishes a blackhole configuration from an agent,
// attaches the agent again, as a restart does, and publishes the
// configuration anew; when asked to pin, it returns a pin taken before
// the restart, which holds the first generation, and nil otherwise.
func restartAndRepublish(t *testing.T, dataplane *nativetest.Dataplane, pin bool) *zone.Generation {
	t.Helper()
	instance := dataplane.Instance()
	publish := func() {
		owner, err := agent.Attach(instance, "restarting", uint64(2*datasize.MB))
		require.NoError(t, err)
		module, err := cpconfig.NewBlackhole(owner, "held")
		require.NoError(t, err)
		require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, cpconfig.WithDelivery(dataplane.Deliver)))
	}
	publish()
	var pinned *zone.Generation
	if pin {
		var err error
		pinned, err = instance.Pin()
		require.NoError(t, err)
	}
	publish()
	return pinned
}

// zoneFree returns the bytes the free lists of the instance's
// control-plane zone hold.
func zoneFree(instance *zone.Instance) uintptr {
	return shmalloc.FreeSize(&instance.Cp.BlockAllocator)
}

// Test_Generation_Release_FreesGenerationRetiredWhilePinned verifies that
// releasing the last pin of a retired generation frees it and reclaims
// the superseded agent only that generation held.
//
// The zone then holds the free bytes it holds after the same
// publications made without a pin, which free both at once.
func Test_Generation_Release_FreesGenerationRetiredWhilePinned(t *testing.T) {
	dataplane := newGenerationDataplane(t)
	instance := dataplane.Instance()
	unpinned := newGenerationDataplane(t)
	require.Nil(t, restartAndRepublish(t, unpinned, false))
	pinned := restartAndRepublish(t, dataplane, true)
	retired := pinned.Gen
	require.NotSame(t, retired, instance.Cp.CpConfigGen.Get())
	require.Equal(t, uint64(1), atomic.LoadUint64(&retired.Refcnt))
	require.Equal(t, 1, superseded(t, instance, "restarting"))

	pinned.Release()

	require.Nil(t, pinned.Gen)
	require.Zero(t, superseded(t, instance, "restarting"), "the release reclaims the agent only the retired generation held")
	require.Equal(t, zoneFree(unpinned.Instance()), zoneFree(instance), "the zone's free bytes")
}

// Test_Generation_ReleaseContext defers a blocked sweep after cancellation
// without keeping the retired generation or its configurations pinned.
func Test_Generation_ReleaseContext(t *testing.T) {
	dataplane := newGenerationDataplane(t)
	instance := dataplane.Instance()
	pin := restartAndRepublish(t, dataplane, true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	lock := &instance.Cp.AgentLock.Locked
	shm.LockSpin(lock)
	done := make(chan struct{})
	go func() {
		defer close(done)
		pin.ReleaseContext(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("release waited for a contended sweep")
	}
	shm.UnlockSpin(lock)
	<-done
	require.Nil(t, pin.Gen)
	require.Equal(t, 1, superseded(t, instance, "restarting"))
	_, err := agent.Attach(instance, "next", 1<<20)
	require.NoError(t, err)
	require.Zero(t, superseded(t, instance, "restarting"))
}

// publishDropPipeline publishes a function whose chain runs a blackhole
// configuration and a pipeline of it, replacing both if published.
func publishDropPipeline(t *testing.T, dataplane *nativetest.Dataplane) {
	t.Helper()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateFunctions(dataplane.Instance(), []cpconfig.FunctionConfig{{
		Name: "drop",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name:    "drop_chain",
				Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "held"}},
			},
		}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(dataplane.Instance(), []cpconfig.PipelineConfig{
		{Name: "drop", Functions: []string{"drop"}},
	}, deliver))
}

// republishPipeline publishes a blackhole configuration from an agent and
// the function and pipeline running it, then publishes them again, and
// returns the agent; when asked to pin, it also returns a pin taken in
// between, which holds the generation that published the first ones.
func republishPipeline(t *testing.T, dataplane *nativetest.Dataplane, pin bool) (*zone.Generation, *agent.Agent) {
	t.Helper()
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "owner", uint64(2*datasize.MB))
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "held")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, cpconfig.WithDelivery(dataplane.Deliver)))
	publishDropPipeline(t, dataplane)
	var pinned *zone.Generation
	if pin {
		pinned, err = instance.Pin()
		require.NoError(t, err)
	}
	publishDropPipeline(t, dataplane)
	return pinned, owner
}

// Test_Generation_Release_FreesFunctionsAndPipelinesRetiredWhilePinned
// verifies that a last release frees the function and pipeline it held.
//
// Updates replace the function and the pipeline while a pin holds the
// generation that published them, so the pin keeps their last reference.
// The zone and the agent then hold the free bytes they hold after the
// same updates made without a pin.
func Test_Generation_Release_FreesFunctionsAndPipelinesRetiredWhilePinned(t *testing.T) {
	unpinned := newGenerationDataplane(t)
	_, unpinnedOwner := republishPipeline(t, unpinned, false)
	dataplane := newGenerationDataplane(t)
	pinned, owner := republishPipeline(t, dataplane, true)
	require.Equal(t, uint64(1), atomic.LoadUint64(&pinned.Gen.Refcnt))

	pinned.Release()

	require.Equal(t, zoneFree(unpinned.Instance()), zoneFree(dataplane.Instance()), "the zone's free bytes")
	require.Equal(
		t,
		shmalloc.FreeSize(&unpinnedOwner.Agent.BlockAllocator),
		shmalloc.FreeSize(&owner.Agent.BlockAllocator),
		"the agent's free bytes",
	)
}

// Test_Generation_Release_DropsThePin verifies that a pin holds one more
// reference on the published generation, that Release drops it, and that
// a second Release drops nothing more.
func Test_Generation_Release_DropsThePin(t *testing.T) {
	native := newPublished(t).Instance
	published := native.Cp.CpConfigGen.Load()
	require.NotNil(t, published)
	before := atomic.LoadUint64(&published.Refcnt)

	pinned, err := native.Pin()
	require.NoError(t, err)
	require.Same(t, published, pinned.Gen)
	require.Equal(t, before+1, atomic.LoadUint64(&published.Refcnt))

	pinned.Release()
	require.Nil(t, pinned.Gen)
	require.Equal(t, before, atomic.LoadUint64(&published.Refcnt))

	pinned.Release()
	require.Equal(t, before, atomic.LoadUint64(&published.Refcnt))
}

// ringSize is the size of a test ring object: its header and a raw body.
const ringSize = unsafe.Sizeof(layout.CpObject{}) + 64

// publishRing builds a ring object of the topology's agent and publishes
// it, replacing the one of its name.
func publishRing(t *testing.T, memory *published, name string) *layout.CpObject {
	t.Helper()
	object := (*layout.CpObject)(shmalloc.ContextAlloc(&memory.Owner.Agent.MemoryContext, ringSize))
	require.NotNil(t, object)
	require.NoError(t, cpconfig.InitObject(object, memory.Owner, "ring", name))
	require.NoError(t, cpconfig.UpdateObjects(memory.Instance, []*layout.CpObject{object}, memory.Deliver()))
	return object
}

// pinLookupTopology publishes the topology with ring objects "first" and
// "gone" and the plain device "gone", deletes them and the module
// "second", and pins the generation.
func pinLookupTopology(t *testing.T) *zone.Generation {
	t.Helper()
	memory := newPublished(t)
	publishRing(t, memory, "first")
	publishRing(t, memory, "gone")
	publishPlainDevice(t, memory, "gone")
	require.NoError(t, cpconfig.DeleteObject(memory.Instance, "ring", "gone", memory.Deliver()))
	require.NoError(t, cpconfig.DeleteDevice(memory.Instance, "gone", memory.Deliver()))
	require.NoError(t, cpconfig.DeleteModule(memory.Instance, "blackhole", "second", memory.Deliver()))
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)
	t.Cleanup(generation.Release)
	return generation
}

// lookupCase is a type and name looked up in a pinned generation and
// whether it is found.
type lookupCase struct {
	name       string
	entityType string
	entityName string
	found      bool
}

// Test_Generation_LookupModule_FindsPublishedModuleByTypeAndName verifies
// that a module configuration is found only under its published type and name.
func Test_Generation_LookupModule_FindsPublishedModuleByTypeAndName(t *testing.T) {
	generation := pinLookupTopology(t)
	cases := []lookupCase{
		{"published module", "blackhole", "first", true},
		{"unpublished name", "blackhole", "third", false},
		{"deleted module", "blackhole", "second", false},
		{"name of an object of another type", "ring", "first", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			module := generation.LookupModule(tc.entityType, tc.entityName)
			if !tc.found {
				require.Nil(t, module)
				return
			}
			require.NotNil(t, module)
			require.Equal(t, tc.entityType, shm.String(module.Type[:]))
			require.Equal(t, tc.entityName, shm.String(module.Name[:]))
		})
	}
}

// Test_Generation_LookupObject_FindsPublishedObjectByTypeAndName verifies
// that an object is found only under its published type and name.
func Test_Generation_LookupObject_FindsPublishedObjectByTypeAndName(t *testing.T) {
	generation := pinLookupTopology(t)
	cases := []lookupCase{
		{"published object", "ring", "first", true},
		{"unpublished name", "ring", "third", false},
		{"deleted object", "ring", "gone", false},
		{"name of a module of another type", "blackhole", "first", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object := generation.LookupObject(tc.entityType, tc.entityName)
			if !tc.found {
				require.Nil(t, object)
				return
			}
			require.NotNil(t, object)
			require.Equal(t, tc.entityType, shm.String(object.Type[:]))
			require.Equal(t, tc.entityName, shm.String(object.Name[:]))
		})
	}
}

// Test_Generation_LookupDevice_FindsPublishedDeviceByTypeAndName verifies
// that a device is found only under its published type and name.
func Test_Generation_LookupDevice_FindsPublishedDeviceByTypeAndName(t *testing.T) {
	generation := pinLookupTopology(t)
	cases := []lookupCase{
		{"published device", "plain", "port0", true},
		{"unpublished name", "plain", "port1", false},
		{"deleted device", "plain", "gone", false},
		{"name under another type", "vlan", "port0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			device := generation.LookupDevice(tc.entityType, tc.entityName)
			if !tc.found {
				require.Nil(t, device)
				return
			}
			require.NotNil(t, device)
			require.Equal(t, tc.entityType, shm.String(device.Type[:]))
			require.Equal(t, tc.entityName, shm.String(device.Name[:]))
		})
	}
}

// Test_Generation_Lookup_ReadsThePinnedGeneration verifies that lookups
// read the generation a pin holds, not a later one.
//
// A pin taken before a module, an object and a device are republished
// still finds the replaced ones, and a pin taken after finds their
// replacements.
func Test_Generation_Lookup_ReadsThePinnedGeneration(t *testing.T) {
	memory := newPublished(t)
	oldObject := publishRing(t, memory, "first")
	pinned, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()
	oldModule := pinned.LookupModule("blackhole", "first")
	require.NotNil(t, oldModule)
	oldDevice := pinned.LookupDevice("plain", "port0")
	require.NotNil(t, oldDevice)

	newModule, err := cpconfig.NewBlackhole(memory.Owner, "first")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(memory.Instance, []*layout.CpModule{newModule}, memory.Deliver()))
	newObject := publishRing(t, memory, "first")
	newDevice := publishPlainDevice(t, memory, "port0")
	fresh, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer fresh.Release()

	require.Same(t, oldModule, pinned.LookupModule("blackhole", "first"))
	require.Same(t, oldObject, pinned.LookupObject("ring", "first"))
	require.Same(t, newModule, fresh.LookupModule("blackhole", "first"))
	require.Same(t, newObject, fresh.LookupObject("ring", "first"))
	require.Same(t, oldDevice, pinned.LookupDevice("plain", "port0"))
	require.Same(t, newDevice, fresh.LookupDevice("plain", "port0"))
}

// Test_Generation_Lookup_ReleasedGenerationFindsNothing verifies that a
// released pin no longer reads the generation it held.
func Test_Generation_Lookup_ReleasedGenerationFindsNothing(t *testing.T) {
	memory := newPublished(t)
	publishRing(t, memory, "first")
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)

	generation.Release()

	require.Nil(t, generation.LookupModule("blackhole", "first"))
	require.Nil(t, generation.LookupObject("ring", "first"))
	require.Nil(t, generation.LookupDevice("plain", "port0"))
}

// publishTwoChainTopology republishes the topology so its device runs one
// function of two chains on its input and its output.
//
// The function "drop" has chain "a" running blackhole configurations first
// and second and chain "b" running second; pipeline "dummy" runs it.
func publishTwoChainTopology(t *testing.T, memory *published) {
	t.Helper()
	blackholes := func(names ...string) []cpconfig.ChainModuleConfig {
		var modules []cpconfig.ChainModuleConfig
		for _, name := range names {
			modules = append(modules, cpconfig.ChainModuleConfig{Type: "blackhole", Name: name})
		}
		return modules
	}
	require.NoError(t, cpconfig.UpdateFunctions(memory.Instance, []cpconfig.FunctionConfig{{
		Name: "drop",
		Chains: []cpconfig.FunctionChainConfig{
			{Weight: 1, Chain: cpconfig.ChainConfig{Name: "a", Modules: blackholes("first", "second")}},
			{Weight: 1, Chain: cpconfig.ChainConfig{Name: "b", Modules: blackholes("second")}},
		},
	}}, memory.Deliver()))
	require.NoError(t, cpconfig.UpdatePipelines(memory.Instance, []cpconfig.PipelineConfig{
		{Name: "dummy", Functions: []string{"drop"}},
	}, memory.Deliver()))
}

// Test_Generation_ModulePositions_WalksTopology verifies that a module
// type's positions are yielded in topology order and only for that type.
//
// The order is the device's input and then output pipelines, their
// functions, chains and chain modules; other types and released pins yield
// none.
func Test_Generation_ModulePositions_WalksTopology(t *testing.T) {
	memory := newPublished(t)
	publishTwoChainTopology(t, memory)
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	position := func(pipeline, chain, module string) zone.ModulePosition {
		return zone.ModulePosition{
			Device:     "port0",
			Pipeline:   pipeline,
			Function:   "drop",
			Chain:      chain,
			ModuleType: "blackhole",
			ModuleName: module,
		}
	}

	cases := []struct {
		name  string
		check func(t *testing.T)
	}{
		{"every position in walk order", func(t *testing.T) {
			require.Equal(t, []zone.ModulePosition{
				position("drop", "a", "first"),
				position("drop", "a", "second"),
				position("drop", "b", "second"),
				position("dummy", "a", "first"),
				position("dummy", "a", "second"),
				position("dummy", "b", "second"),
			}, slices.Collect(generation.ModulePositions("blackhole")))
		}},
		{"type no chain runs", func(t *testing.T) {
			require.Empty(t, slices.Collect(generation.ModulePositions("ring")))
		}},
		{"walk stopped by its consumer", func(t *testing.T) {
			var seen []zone.ModulePosition
			for found := range generation.ModulePositions("blackhole") {
				seen = append(seen, found)
				break
			}
			require.Equal(t, []zone.ModulePosition{position("drop", "a", "first")}, seen)
		}},
		{"released pin", func(t *testing.T) {
			released, err := memory.Instance.Pin()
			require.NoError(t, err)
			released.Release()
			require.Empty(t, slices.Collect(released.ModulePositions("blackhole")))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.check)
	}
}

// The shape of the pin race: writers publish devices of rotating names
// while readers pin and walk the published generation.
const (
	pinRaceWriters   = 2
	pinRaceReaders   = 4
	pinRaceWrites    = 800
	pinRacePipelines = 4
)

// publishRaceDevice publishes a plain device of the name whose input runs
// every race pipeline at weight one, leaving the device it replaces to the
// agent's memory.
func publishRaceDevice(owner *agent.Agent, deliver cpconfig.UpdateOption, name string) error {
	config := cpconfig.DeviceConfig{Name: name}
	for idx := range pinRacePipelines {
		config.Input = append(config.Input, cpconfig.DevicePipelineConfig{Name: fmt.Sprintf("race-pipe-%d", idx), Weight: 1})
	}
	device, err := cpconfig.NewPlainDevice(owner, config)
	if err != nil {
		return err
	}
	return cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, deliver)
}

// Test_Instance_Pin_RacesPublications verifies that readers pinning the
// published generation and walking it with no lock of their own, while
// writers keep publishing, find every pinned generation whole, holding a
// race device, and that every publication succeeds.
//
// A pin that slipped onto a freed or half-built generation shows up as a
// crash, a sanitizer report or a walk finding no race device.
func Test_Instance_Pin_RacesPublications(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(64 * datasize.MB),
		Workers:  2,
		Devices:  []string{"port0"},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	// Replaced devices stay in the agent's memory, which holds several times
	// the writers' counts, since they write on until a read raced.
	owner, err := agent.Attach(instance, "pin-race", uint64(32*datasize.MB))
	require.NoError(t, err)
	var pipelines []cpconfig.PipelineConfig
	for idx := range pinRacePipelines {
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: fmt.Sprintf("race-pipe-%d", idx)})
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, pipelines, deliver))
	require.NoError(t, publishRaceDevice(owner, deliver, "race-dev-0"))

	var race readRace
	race.Run(t, pinRaceReaders, func() error {
		generation, err := instance.Pin()
		if err != nil {
			return err
		}
		found := slices.ContainsFunc(generation.Devices(), func(device zone.Device) bool {
			return strings.HasPrefix(device.Name, "race-dev-")
		})
		generation.Release()
		if !found {
			return errors.New("a pinned generation holds no race device")
		}
		return nil
	}, func(writers *errgroup.Group) {
		for range pinRaceWriters {
			writers.Go(func() error {
				for idx := range race.Writes(pinRaceWrites) {
					if err := publishRaceDevice(owner, deliver, fmt.Sprintf("race-dev-%d", idx%8)); err != nil {
						return err
					}
				}
				return nil
			})
		}
	})
}

// Test_WorkerAdoption_InvalidCohort verifies that each worker needs its own root.
func Test_WorkerAdoption_InvalidCohort(t *testing.T) {
	dp := newGenerationDataplane(t)
	restartAndRepublish(t, dp, false)
	instance := dp.Instance()
	pin, err := instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	gen := pin.Gen
	require.Equal(t, zone.WorkersAdopted, zone.WorkerAdoption(instance.Dp, gen, nil))
	roots := unsafe.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	second := roots[1].Get()
	roots[1].Set(roots[0].Get())
	state := zone.WorkerAdoption(instance.Dp, gen, nil)
	roots[1].Set(second)
	require.Equal(t, zone.WorkersUnavailable, state)
	count := instance.Dp.WorkerCount
	instance.Dp.WorkerCount = 0
	gen.ConfigGenEctxCount = 0
	state = zone.WorkerAdoption(instance.Dp, gen, nil)
	instance.Dp.WorkerCount = count
	gen.ConfigGenEctxCount = count
	require.Equal(t, zone.WorkersUnavailable, state)
}

// newSwappable returns the published topology with a blackhole pipeline on
// either side of port0, "drop" on the input and "second" on the output, so
// that port0 never sends a frame it received, however the two are placed.
//
// The function "pass" follows the blackhole in "drop" and sees no frame.
func newSwappable(t *testing.T) *published {
	t.Helper()
	memory := newPublished(t)
	require.NoError(t, cpconfig.UpdateFunctions(memory.Instance, []cpconfig.FunctionConfig{
		{Name: "second", Chains: []cpconfig.FunctionChainConfig{blackholeChain("second_chain", 1, "second")}},
		{Name: "pass", Chains: []cpconfig.FunctionChainConfig{blackholeChain("pass_chain", 1)}},
	}, memory.Deliver()))
	require.NoError(t, publishFunctions(memory, "drop", "drop", "pass"))
	require.NoError(t, publishFunctions(memory, "second", "second"))
	require.NoError(t, publishSides(memory, "drop", "second"))
	return memory
}

// publishFunctions publishes a pipeline running the functions in order.
func publishFunctions(memory *published, pipeline string, functions ...string) error {
	return cpconfig.UpdatePipelines(
		memory.Instance, []cpconfig.PipelineConfig{{Name: pipeline, Functions: functions}}, memory.Deliver(),
	)
}

// publishSides publishes port0 with the pipelines on its input and output,
// under the options.
func publishSides(memory *published, input, output string, options ...cpconfig.UpdateOption) error {
	device, err := cpconfig.NewPlainDevice(memory.Owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: output, Weight: 1}},
	})
	if err != nil {
		return err
	}
	options = append([]cpconfig.UpdateOption{memory.Deliver()}, options...)
	return cpconfig.UpdateDevices(memory.Instance, []*layout.CpDevice{device}, options...)
}

// receive runs frames into port0 on the first worker, which drops them.
func receive(t *testing.T, memory *published, count int) {
	t.Helper()
	result, err := memory.Dataplane.Round(0, 0, slices.Repeat([][]byte{echoFrame(t)}, count)...)
	require.NoError(t, err)
	require.Len(t, result.Drop, count)
}

// deviceTags select the counters of port0's two sides.
var deviceTags = []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}

// Test_ReadCurrent_RestartsOvertakenRead verifies that a read an update
// overtakes returns the totals of the topology published last, whether the
// update lands before, between or after the counter reads of an attempt.
//
// Each update moves slots the first attempt reads as one stage's traffic
// to another stage, and frames follow it.
func Test_ReadCurrent_RestartsOvertakenRead(t *testing.T) {
	cases := []struct {
		name   string
		update func(t *testing.T, memory *published)
		tags   []zone.CounterTag
		want   map[string]uint64
	}{
		{
			name: "pipelines swapped",
			update: func(t *testing.T, memory *published) {
				require.NoError(t, publishSides(memory, "second", "drop"))
			},
			tags: deviceTags,
			want: map[string]uint64{"input_rx": 7, "input_drop": 7, "output_rx": 0, "output_drop": 0},
		},
		{
			name: "pipelines swapped and swapped back",
			update: func(t *testing.T, memory *published) {
				require.NoError(t, publishSides(memory, "second", "drop"))
				receive(t, memory, 3)
				require.NoError(t, publishSides(memory, "drop", "second"))
			},
			tags: deviceTags,
			want: map[string]uint64{"input_rx": 10, "input_drop": 10, "output_rx": 0, "output_drop": 0},
		},
		{
			name: "functions reordered",
			update: func(t *testing.T, memory *published) {
				require.NoError(t, publishFunctions(memory, "drop", "pass", "drop"))
			},
			tags: inputPipelineTags,
			want: map[string]uint64{"input": 7, "drop": 7, "output": 0},
		},
	}
	for _, tc := range cases {
		names := slices.Sorted(maps.Keys(tc.want))
		for moment, overtaken := range map[string]int{
			"before the first read": 0,
			"between two reads":     1,
			"after the last read":   len(names),
		} {
			t.Run(tc.name+" "+moment, func(t *testing.T) {
				memory := newSwappable(t)
				receive(t, memory, 2)
				first, err := memory.Instance.Pin()
				require.NoError(t, err)
				defer first.Release()

				attempts := 0
				packets, err := zone.ReadCurrent(memory.Instance.Pin, func(generation *zone.Generation) (map[string]uint64, error) {
					attempts++
					packets := map[string]uint64{}
					for idx := range len(names) + 1 {
						if attempts == 1 && idx == overtaken {
							tc.update(t, memory)
							receive(t, memory, 5)
						}
						if idx == len(names) {
							break
						}
						groups, err := generation.CountersByTags(tc.tags, names[idx:idx+1])
						if err != nil {
							return nil, err
						}
						require.Len(t, groups, 1)
						require.Len(t, groups[0].Counters, 1)
						packets[names[idx]] = groups[0].Counters[0].Values[0][0]
					}
					return packets, nil
				})

				require.NoError(t, err)
				require.Equal(t, 2, attempts)
				require.Equal(t, tc.want, packets)
				require.Equal(t, uint64(1), atomic.LoadUint64(&first.Gen.Refcnt), "the overtaken attempt's pin is dropped")
				requireUnpinned(t, memory)
			})
		}
	}
}

// requireUnpinned fails unless the publication alone holds the published
// generation.
func requireUnpinned(t *testing.T, memory *published) {
	t.Helper()
	require.Equal(t, uint64(1), atomic.LoadUint64(&memory.Instance.Cp.CpConfigGen.Load().Refcnt), "the published generation is not pinned")
}

// Test_ReadCurrent_GivesUpWhenOutpaced verifies that a read overtaken on
// every attempt fails as superseded after four, with no result and no
// generation left pinned.
//
// The attempts read no counters, so nothing but the check that ends them
// tells that they were overtaken.
func Test_ReadCurrent_GivesUpWhenOutpaced(t *testing.T) {
	memory := newSwappable(t)
	var attempts []*zone.Generation

	result, err := zone.ReadCurrent(memory.Instance.Pin, func(*zone.Generation) (string, error) {
		// A pin of the test keeps the reference count readable.
		pinned, err := memory.Instance.Pin()
		require.NoError(t, err)
		t.Cleanup(pinned.Release)
		attempts = append(attempts, pinned)
		require.NoError(t, publishSides(memory, "drop", "second"))
		return "overtaken", nil
	})

	require.ErrorIs(t, err, zone.ErrGenerationSuperseded)
	require.Empty(t, result)
	require.Len(t, attempts, 4)
	for idx, pinned := range attempts {
		require.Equal(t, uint64(1), atomic.LoadUint64(&pinned.Gen.Refcnt), "attempt %d dropped its pin", idx)
	}
	requireUnpinned(t, memory)
}

// Test_ReadCurrent_EndsWithItsContext verifies that a read whose context
// ends while it waits for a lock fails with the error of that context. It
// neither takes the generation for superseded and pins another one nor
// stays pinned.
//
// The waits pass in the fake time of a synctest bubble.
func Test_ReadCurrent_EndsWithItsContext(t *testing.T) {
	memory := newSwappable(t)
	publication, agents := &memory.Instance.Cp.GenLock.Locked, &memory.Instance.Cp.AgentLock.Locked
	unlock := func() {
		shm.UnlockSpin(publication)
		shm.UnlockSpin(agents)
	}
	cases := []struct {
		name string
		// locked takes the publication lock before the pin. Otherwise read
		// takes the lock its attempt then waits for.
		locked bool
		read   func(generation *zone.Generation) ([]zone.CounterGroup, error)
		pins   int
	}{
		{name: "at the pin", locked: true, pins: 1},
		{name: "during the walk", read: func(generation *zone.Generation) ([]zone.CounterGroup, error) {
			shm.LockSpin(publication)
			return generation.Counters(deviceTags)
		}, pins: 1},
		{name: "after the walk", read: func(generation *zone.Generation) ([]zone.CounterGroup, error) {
			groups, err := generation.Counters(deviceTags)
			shm.LockSpin(publication)
			return groups, err
		}, pins: 1},
		// This read is superseded first, so another pin finds the context
		// ended.
		{name: "at the release of a replaced generation", read: func(*zone.Generation) ([]zone.CounterGroup, error) {
			err := publishSides(memory, "second", "drop")
			shm.LockSpin(agents)
			return nil, err
		}, pins: 2},
	}
	ends := map[error]func(context.Context) (context.Context, context.CancelFunc){
		context.Canceled: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		},
		context.DeadlineExceeded: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Second)
		},
	}
	for _, tc := range cases {
		for want, bound := range ends {
			t.Run(tc.name+" "+want.Error(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					// A read that outlives its context gets the lock after all.
					defer time.AfterFunc(time.Minute, unlock).Stop()
					defer unlock()
					ctx, cancel := bound(t.Context())
					defer cancel()
					began, pins := time.Now(), 0
					if tc.locked {
						shm.LockSpin(publication)
					}

					groups, err := zone.ReadCurrent(func() (*zone.Generation, error) {
						pins++
						return memory.Instance.PinContext(ctx)
					}, tc.read)

					require.ErrorIs(t, err, want)
					require.NotErrorIs(t, err, zone.ErrGenerationSuperseded)
					require.Nil(t, groups)
					require.Equal(t, tc.pins, pins)
					require.Less(t, time.Since(began), 2*time.Second)
					requireUnpinned(t, memory)
				})
			})
		}
	}
}

// Test_ReadCurrent_KeepsQueryErrors verifies that a query refused for what
// it asks fails at once with that error, even when an update overtook it.
func Test_ReadCurrent_KeepsQueryErrors(t *testing.T) {
	cases := []struct {
		name  string
		tags  []zone.CounterTag
		query []string
		want  error
	}{
		{name: "repeated tag key", tags: append(slices.Clone(deviceTags), deviceTags[0]), want: zone.ErrInvalidTag},
		{name: "malformed name pattern", query: []string{"["}, want: zone.ErrInvalidQuery},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newSwappable(t)
			attempts := 0

			_, err := zone.ReadCurrent(memory.Instance.Pin, func(generation *zone.Generation) ([]zone.CounterGroup, error) {
				attempts++
				require.NoError(t, publishSides(memory, "second", "drop"))
				return generation.CountersByTags(tc.tags, tc.query)
			})

			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, zone.ErrGenerationSuperseded)
			require.Equal(t, 1, attempts)
			requireUnpinned(t, memory)
		})
	}
}

// The shape of the swap race: one writer swaps the pipelines of port0's
// sides, another sends it frames, and readers read its counters, querying
// a generation several times over as a scrape does.
const (
	swapRaceReaders = 2
	swapRaceQueries = 16
	swapRaceSwaps   = 1000
	// swapRaceBurst is the length of a run of swaps whose first one waits for
	// a read.
	swapRaceBurst = 100
)

// Test_ReadCurrent_RacesSwaps verifies that reads racing traffic and
// updates that swap the pipelines of the port receiving it never report a
// received frame as sent, nor fewer received frames than an earlier read.
//
// Swaps can outpace every read, so the first of each burst stays proposed
// but unpublished until a read succeeds that counts a frame sent since.
func Test_ReadCurrent_RacesSwaps(t *testing.T) {
	memory := newSwappable(t)
	frame := echoFrame(t)
	query := func(generation *zone.Generation) (groups []zone.CounterGroup, err error) {
		for range swapRaceQueries {
			if groups, err = generation.CountersByTags(deviceTags, []string{"input_rx", "output_rx"}); err != nil {
				return nil, err
			}
		}
		return groups, nil
	}
	// The frames received, how many of them a read that begins now has to
	// count, and the most a read counted.
	var frames, settled, highest atomic.Uint64
	race, ctx := errgroup.WithContext(t.Context())
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// sending is held until the frame is counted, so that a read reaches the
	// new count only by counting this frame.
	var sending sync.Mutex
	send := func() (uint64, error) {
		sending.Lock()
		defer sending.Unlock()
		_, err := memory.Dataplane.Round(0, 0, frame)
		return frames.Add(1), err
	}
	// awaitRead returns once a read counted a frame sent since the call.
	awaitRead := func() error {
		count, err := send()
		if err != nil {
			return err
		}
		settled.Store(count)
		waiting, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		for ; highest.Load() < count; runtime.Gosched() {
			if err := waiting.Err(); err != nil {
				return fmt.Errorf("no read counted the %d frames received: %w", count, err)
			}
		}
		return nil
	}

	for range swapRaceReaders {
		race.Go(func() error {
			for ; ctx.Err() == nil; runtime.Gosched() {
				floor := max(highest.Load(), settled.Load())
				groups, err := zone.ReadCurrent(memory.Instance.Pin, query)
				if errors.Is(err, zone.ErrGenerationSuperseded) {
					continue
				}
				if err != nil {
					return err
				}
				received, sent := groups[0].Counters[0].Values[0][0], groups[0].Counters[1].Values[0][0]
				if sent != 0 || received < floor {
					return fmt.Errorf("read %d received and %d sent frames, at least %d were received", received, sent, floor)
				}
				for current := highest.Load(); received > current && !highest.CompareAndSwap(current, received); {
					current = highest.Load()
				}
			}
			return nil
		})
	}
	race.Go(func() error {
		for ctx.Err() == nil {
			if _, err := send(); err != nil {
				return err
			}
		}
		return nil
	})
	race.Go(func() error {
		defer stop()
		input, output := "drop", "second"
		for idx := range swapRaceSwaps {
			held := idx%swapRaceBurst == 0
			deliver := func(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
				if held {
					held = false
					if err := awaitRead(); err != nil {
						return err
					}
				}
				return memory.Dataplane.Deliver(dp, gen)
			}
			input, output = output, input
			if err := publishSides(memory, input, output, cpconfig.WithDelivery(deliver)); err != nil {
				return err
			}
		}
		return nil
	})

	require.NoError(t, race.Wait())
	require.NotZero(t, highest.Load(), "a read among the frames succeeded")
}

// Test_Generation_Counters_RefusedOnceSuperseded verifies that a pinned
// generation refuses counter reads once another is published, even one of
// the same topology, and still answers for its configurations.
func Test_Generation_Counters_RefusedOnceSuperseded(t *testing.T) {
	memory := newSwappable(t)
	first, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer first.Release()
	_, err = first.Counters(deviceTags)
	require.NoError(t, err)
	devices := first.Devices()

	for _, sides := range [][2]string{{"second", "drop"}, {"drop", "second"}} {
		require.NoError(t, publishSides(memory, sides[0], sides[1]))

		groups, err := first.Counters(deviceTags)

		require.ErrorIs(t, err, zone.ErrGenerationSuperseded)
		require.Nil(t, groups)
		require.Equal(t, devices, first.Devices())
	}
}
