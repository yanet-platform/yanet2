//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"errors"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// publishBound is how long a test waits for a publication to workers of
// their own before it fails.
//
// Such a publication waits for every worker without a timeout of its own,
// so a worker that never acknowledges would hang the test.
const publishBound = 10 * time.Second

// updateModules publishes the modules, delivering the contexts to the
// workers.
func updateModules(t testing.TB, memory *publishedFixture, modules ...*layout.CpModule) error {
	t.Helper()
	return cpconfig.UpdateModules(memory.Instance(), modules, memory.deliver())
}

// icmpPackets returns the frames of that many echo requests.
func icmpPackets(t *testing.T, count int) [][]byte {
	t.Helper()
	packets := make([][]byte, 0, count)
	for idx := range count {
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		}
		ip := layers.IPv4{
			Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4,
			SrcIP: net.IPv4(10, 0, 0, byte(idx+1)), DstIP: net.IPv4(192, 168, 1, 1),
		}
		icmp := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
		packets = append(packets, xpacket.LayersToPacket(t, &eth, &ip, &icmp).Data())
	}
	return packets
}

// handlePackets runs the frames through port0 on the first worker and
// returns the frames dropped.
func handlePackets(t *testing.T, memory *publishedFixture, frames [][]byte) [][]byte {
	t.Helper()
	result, err := memory.Round(0, 0, frames...)
	require.NoError(t, err)
	return result.Drop
}

// moduleDrops returns the drop count of blackhole a, summed over the
// workers.
func moduleDrops(t *testing.T, memory *publishedFixture) uint64 {
	t.Helper()
	return counterTotal(t, memory, "drop", zone.CounterTag{Key: "module_name", Value: "a"}, zone.CounterTag{Key: "kind", Value: "module"})
}

// requireWorkersRunPublished fails unless every worker runs the contexts
// the published generation built for it.
func requireWorkersRunPublished(t *testing.T, memory *publishedFixture) {
	t.Helper()
	instance := memory.Instance()
	published := instance.Cp.CpConfigGen.Get()
	roots := unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)
	workers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
	for idx := range workers {
		require.Same(t, roots[idx].Get(), workers[idx].Get().ConfigGenEctx.Get(), "worker %d runs the published contexts", idx)
	}
}

// publishedModules returns the module configurations the published
// generation lists.
func publishedModules(t *testing.T, memory *publishedFixture) []zone.Module {
	t.Helper()
	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	return pinned.Modules()
}

// Test_UpdateModules_DataplaneRunsGoGeneration verifies that the
// dataplane runs a module configuration Go published on contexts Go built.
//
// The workers take the new generation, the module drops its packets, and
// the module's counters continue from the generation it replaced.
func Test_UpdateModules_DataplaneRunsGoGeneration(t *testing.T) {
	memory := newPublishedFixture(t)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 3)), 3, "the first generation drops through blackhole a")
	before := moduleDrops(t, memory)
	generation := memory.Instance().Cp.CpConfigGen.Get().Gen

	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "a")))

	require.Equal(t, generation+1, memory.Instance().Cp.CpConfigGen.Get().Gen)
	requireWorkersRunPublished(t, memory)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 5)), 5, "the new generation drops through blackhole a")
	require.Equal(t, before+5, moduleDrops(t, memory), "module counters continue across the publication")
}

// Test_UpdateModules_ReplacesModule verifies that a module update
// publishes the configuration in place of the one of its name.
//
// The module is new, or replaces one a chain runs, or one no chain runs,
// on each fixture. The generation lists it, holds it once and releases a
// replaced one for its free; once that is freed, the zone and the agent
// hold the free bytes they held before the update's configuration was
// built.
func Test_UpdateModules_ReplacesModule(t *testing.T) {
	for _, fixture := range fixtures {
		for _, name := range []string{"fresh", "a", "b"} {
			t.Run(fixture.name+", module "+name, func(t *testing.T) {
				memory := fixture.newFunc(t)
				cp := memory.Instance().Cp
				listed := publishedModules(t, memory)
				replaces := slices.ContainsFunc(listed, func(module zone.Module) bool { return module.Name == name })
				var replaced *layout.CpModule
				if replaces {
					replaced = publishedModule(t, cp.CpConfigGen.Get(), name)
				} else {
					listed = append(listed, zone.Module{Type: "blackhole", Name: name, Agent: "owner"})
				}
				zoneFree := shmalloc.FreeSize(&cp.BlockAllocator)
				agentFree := shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator)
				module := newBlackhole(t, memory, name)

				require.NoError(t, updateModules(t, memory, module))

				require.ElementsMatch(t, listed, publishedModules(t, memory))
				require.Same(t, module, publishedModule(t, cp.CpConfigGen.Get(), name))
				require.Equal(t, uint64(1), atomic.LoadUint64(&module.Entity.ConfigItem.Refcnt), "the generation holds the module")
				if replaces {
					require.NoError(t, cpconfig.FreeBlackhole(replaced))
					require.Equal(t, zoneFree, shmalloc.FreeSize(&cp.BlockAllocator), "the zone's free bytes")
					require.Equal(t, agentFree, shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator), "the agent's free bytes")
				}
			})
		}
	}
}

// firstWorkerRoot returns the root context of the first worker of the
// published generation.
func firstWorkerRoot(memory *publishedFixture) *layout.ConfigGenEctx {
	published := memory.Instance().Cp.CpConfigGen.Get()
	return unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)[0].Get()
}

// linkedModuleContext returns the first worker's context of blackhole
// linked of the rich fixture: the second module of chain heavy, which
// function drop runs on port0's input.
func linkedModuleContext(t *testing.T, memory *publishedFixture) *layout.ModuleEctx {
	t.Helper()
	input := deviceContext(t, memory, "port0").InputPipelines.Get()
	drop := registry.EntryPipelines(input)[0].Get()
	function := registry.PipelineFunctions(drop)[0].Get()
	heavy := registry.FunctionChains(function)[0].Get()
	return registry.ChainModules(heavy)[1].Get()
}

// Test_UpdateModules_LinksObjectsAndDevices verifies that a module
// context reaches the objects, runtime storages and devices it names.
//
// Weights and ports shape the device and function tables as well. The
// counter storage of an object link is found under the tags of both the
// module's path and the object, and carries the object's link counter.
func Test_UpdateModules_LinksObjectsAndDevices(t *testing.T) {
	memory := newRichFixture(t)
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "a")))
	root := firstWorkerRoot(memory)

	devices := map[string]*layout.DeviceEctx{}
	pointers := unsafe.Slice(root.DevicePtrs.Get(), root.DeviceCount)
	egress := unsafe.Slice(root.EgressBacking.Get(), root.DeviceCount)
	ports := map[string]uint16{}
	for idx := range pointers {
		if device := pointers[idx].Get(); device != nil {
			name := shm.String(device.CpDevice.Get().Name[:])
			devices[name] = device
			ports[name] = egress[idx]
		}
	}
	require.Equal(t, map[string]uint16{"port0": 0, "port1": 1, "virt": 0xffff}, ports)

	input := devices["port0"].InputPipelines.Get()
	require.Equal(t, uint64(3), input.PipelineMapSize, "drop at weight 2 and dummy at weight 1")
	require.Zero(t, devices["port0"].OutputPipelines.Get().PipelineCount, "no output pipelines")
	drop := registry.EntryPipelines(input)[0].Get()
	function := registry.PipelineFunctions(drop)[0].Get()
	require.Equal(t, uint64(4), function.ChainMapSize, "heavy at weight 3 and light at weight 1")
	linked := linkedModuleContext(t, memory)
	require.Equal(t, "linked", shm.String(linked.CpModule.Get().Name[:]))

	require.Equal(t, uint64(1), linked.ObjectLinkCount)
	link := &unsafe.Slice(linked.ObjectLinks.Get(), linked.ObjectLinkCount)[0]
	object := link.ObjectEctx.Get()
	require.NotNil(t, object)
	require.Equal(t, "events", shm.String(object.CpObject.Get().Name[:]))
	require.NotNil(t, link.CounterStorage.Get())
	generation, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	groups, err := generation.Counters([]zone.CounterTag{
		{Key: "device", Value: "port0"},
		{Key: "chain", Value: "heavy"},
		{Key: "module_type", Value: "blackhole"},
		{Key: "module_name", Value: "linked"},
		{Key: "object_type", Value: "ring"},
		{Key: "object_name", Value: "events"},
	})
	require.NoError(t, err)
	require.Len(t, groups, 1, "the tags of the module path and the object find the link storage alone")
	require.Len(t, groups[0].Counters, 1)
	require.Equal(t, "hits", groups[0].Counters[0].Name, "the link storage carries the object's link counter")
	require.Equal(t, uint64(1), linked.RuntimeCounterStorageCount)
	require.NotNil(t, unsafe.Slice(linked.RuntimeCounterStorages.Get(), 1)[0].Get())

	targets := unsafe.Slice(linked.DeviceTargets.Get(), linked.DeviceTargetCount)
	require.Len(t, targets, 3, "the device named \"\", port1 and virt")
	require.Equal(t, uint16(0xffff), targets[0].DeviceId)
	require.Same(t, devices["port1"].InputPipelines.Get(), targets[1].InputEntry.Get())
	require.Same(t, devices["virt"].OutputPipelines.Get(), targets[2].OutputEntry.Get())
	require.Zero(t, linked.ModuleDeviceId, "port0 is not among the module's devices")
}

// selectionMaps returns, for each worker's tree of a generation, which
// child each entry of the selection maps of port0's input and of the
// function its first pipeline runs holds, as an index among the children.
//
// The maps are read as the dataplane left them, by the addresses it gave
// the children.
func selectionMaps(t *testing.T, gen *layout.CpConfigGen) (entries, functions [][]int) {
	t.Helper()
	indices := func(held, children []shm.Local) []int {
		selected := []int{}
		for _, address := range held {
			child := slices.Index(children, address)
			require.GreaterOrEqual(t, child, 0, "a map entry holds the address of a child")
			selected = append(selected, child)
		}
		return selected
	}
	for root := range registry.Pointees(registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)) {
		for device := range registry.Pointees(registry.Slice(root.DevicePtrs.Get(), root.DeviceCount)) {
			if shm.String(device.CpDevice.Get().Name[:]) != "port0" {
				continue
			}
			entry := device.InputPipelines.Get()
			pipelines := registry.Slice(entry.Pipelines.Get(), entry.PipelineCount)
			if entry.PipelineCount == 1 {
				pipelines = []shm.Local{entry.AbsPipeline}
			}
			entries = append(entries, indices(addresses(entry.PipelineMap(int(entry.PipelineMapSize))), pipelines))

			function := registry.PipelineFunctions(registry.EntryPipelines(entry)[0].Get())[0].Get()
			chains := registry.Slice(function.Chains.Get(), function.ChainCount)
			if function.ChainCount == 1 {
				chains = []shm.Local{function.AbsChain}
			}
			functions = append(functions, indices(addresses(function.ChainMap(int(function.ChainMapSize))), chains))
		}
	}
	return entries, functions
}

// addresses views the pointers of a prepared selection map as the
// dataplane's own addresses, which preparation leaves in them.
func addresses[T any](pointers []shm.Ptr[T]) []shm.Local {
	return unsafe.Slice((*shm.Local)(unsafe.Pointer(unsafe.SliceData(pointers))), len(pointers))
}

// publishWeights publishes the function "split" of one chain per weight
// and the device port0 taking input through one pipeline per weight, each
// running that function.
func publishWeights(t *testing.T, memory *publishedFixture, options []cpconfig.UpdateOption, weights ...uint64) error {
	t.Helper()
	function := cpconfig.FunctionConfig{Name: "split"}
	var pipelines []cpconfig.PipelineConfig
	var input []cpconfig.DevicePipelineConfig
	for idx, weight := range weights {
		name := "part" + strconv.Itoa(idx)
		function.Chains = append(function.Chains, chainOf(name, weight, "a"))
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: name, Functions: []string{"split"}})
		input = append(input, cpconfig.DevicePipelineConfig{Name: name, Weight: weight})
	}
	require.NoError(t, updateFunctions(t, memory, function))
	require.NoError(t, updatePipelines(t, memory, pipelines...))
	device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{Name: "port0", Input: input})
	require.NoError(t, err)
	return cpconfig.UpdateDevices(memory.Instance(), []*layout.CpDevice{device}, options...)
}

// Test_SelectionMaps_DivideWeightsByCommonDivisor verifies that the maps
// of a device entry and of a function give each child a run of its weight
// divided by the common divisor of the weights, in every worker's tree,
// and that the published configuration keeps the weights as given.
func Test_SelectionMaps_DivideWeightsByCommonDivisor(t *testing.T) {
	cases := []struct {
		name    string
		weights []uint64
		want    []int
	}{
		{"weights with a common divisor", []uint64{2000, 4000}, []int{0, 1, 1}},
		{"coprime weights", []uint64{3, 2}, []int{0, 0, 0, 1, 1}},
		{"weights only pairwise divisible", []uint64{2, 4, 3}, []int{0, 0, 1, 1, 1, 1, 2, 2, 2}},
		{"zero weights among others", []uint64{0, 20, 0, 10, 0}, []int{1, 1, 3}},
		{"one active child among several", []uint64{0, 65535, 0}, []int{1}},
		{"only child", []uint64{65535}, []int{0}},
		{"only child of weight zero", []uint64{0}, []int{}},
		{"every weight zero", []uint64{0, 0}, []int{}},
		{"weights summing to the bound", []uint64{13107, 52428}, []int{0, 1, 1, 1, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)

			require.NoError(t, publishWeights(t, memory, []cpconfig.UpdateOption{memory.deliver()}, tc.weights...))

			entries, functions := selectionMaps(t, memory.Instance().Cp.CpConfigGen.Get())
			require.Equal(t, [][]int{tc.want, tc.want}, entries, "the entry's map in both workers")
			require.Equal(t, [][]int{tc.want, tc.want}, functions, "the function's map in both workers")
			entry := deviceContext(t, memory, "port0")
			function := registry.PipelineFunctions(registry.EntryPipelines(entry.InputPipelines.Get())[0].Get())[0].Get()
			for idx, weight := range tc.weights {
				require.Equal(t, weight, entry.CpDevice.Get().InputPipelines.Get().Pipelines(len(tc.weights))[idx].Weight)
				require.Equal(t, weight, function.CpFunction.Get().Chains(len(tc.weights))[idx].Weight)
			}
		})
	}
}

// Test_SelectionMaps_SurviveRepeatedPreparation verifies that a generation
// delivered again after the second worker refused it keeps the selection
// maps the first worker's context already had prepared.
func Test_SelectionMaps_SurviveRepeatedPreparation(t *testing.T) {
	memory := newPublishedFixture(t)
	refusing := recordingProbe
	refusing.Refusal = syscall.EIO
	refusing.RefusingWorker = 1
	var refused error
	again := cpconfig.WithDelivery(func(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
		if gen.Verdict.State != layout.CpConfigGenVerdictPrepare {
			return memory.Deliver(dp, gen)
		}
		require.NoError(t, memory.ProbePrepare("blackhole", refusing))
		refused = memory.Deliver(dp, gen)
		require.NoError(t, memory.ProbePrepare("blackhole", recordingProbe))
		atomic.StoreUint32(&gen.Verdict.State, layout.CpConfigGenVerdictPrepare)
		return memory.Deliver(dp, gen)
	})

	require.NoError(t, publishWeights(t, memory, []cpconfig.UpdateOption{again}, 2000, 4000))

	require.Error(t, refused, "the first delivery")
	want := [][]int{{0, 1, 1}, {0, 1, 1}}
	entries, functions := selectionMaps(t, memory.Instance().Cp.CpConfigGen.Get())
	require.Equal(t, want, entries)
	require.Equal(t, want, functions)
	requireWorkersRunPublished(t, memory)
}

// Test_UpdateModules_RefusesSupersededOwner verifies that a module of a
// superseded agent is refused as a failed precondition, publishing
// nothing and taking nothing.
func Test_UpdateModules_RefusesSupersededOwner(t *testing.T) {
	memory := newPublishedFixture(t)
	supersedeOwner(t, memory)
	before := sharedState(memory)
	module := newBlackhole(t, memory, "late")

	err := updateModules(t, memory, module)

	require.ErrorIs(t, err, cpconfig.ErrSupersededOwner)
	requireLeftAsFound(t, before, memory, module)
}

// Test_UpdateModules_RefusesRepeatedModule verifies that an update naming
// a module twice, in a row or apart, is refused whole as a repeat.
func Test_UpdateModules_RefusesRepeatedModule(t *testing.T) {
	tests := []struct {
		name  string
		order func(first, second, other *layout.CpModule) []*layout.CpModule
	}{
		{name: "named twice in a row", order: func(first, second, other *layout.CpModule) []*layout.CpModule {
			return []*layout.CpModule{first, second, other}
		}},
		{name: "named again after others", order: func(first, second, other *layout.CpModule) []*layout.CpModule {
			return []*layout.CpModule{first, other, second}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			before := sharedState(memory)
			first := newBlackhole(t, memory, "twice")
			second := newBlackhole(t, memory, "twice")
			other := newBlackhole(t, memory, "other")
			modules := tt.order(first, second, other)

			err := updateModules(t, memory, modules...)

			require.ErrorIs(t, err, cpconfig.ErrRepeated)
			requireLeftAsFound(t, before, memory, modules...)
		})
	}
}

// Test_UpdateModules_ExhaustedZoneFreesUpdate verifies that an update the
// zone runs out of memory for part-way frees every block it took from the
// zone and drops every reference it took.
//
// The previous generation stays published and the exhaustion is reported,
// for a configuration of a new name, for a fresh configuration replacing
// a published one, whose counters it links inside the build, for one
// whose link carries names and so grows on its agent, for one with a
// tagged runtime registry and for the published configuration itself.
// The budgets of each kind together must run out in the copy and in both
// workers.
func Test_UpdateModules_ExhaustedZoneFreesUpdate(t *testing.T) {
	modules := []struct {
		name string
		// carried is whether a published configuration "carried" holds
		// counters the update's configuration lacks.
		carried bool
		// module returns the configuration the update publishes.
		module func(t *testing.T, memory *publishedFixture) *layout.CpModule
	}{
		{"configuration of a new name", false, func(t *testing.T, memory *publishedFixture) *layout.CpModule {
			return newBlackhole(t, memory, "fresh")
		}},
		{"fresh configuration", false, func(t *testing.T, memory *publishedFixture) *layout.CpModule {
			return newBlackhole(t, memory, "a")
		}},
		{"configuration carrying names", true, func(t *testing.T, memory *publishedFixture) *layout.CpModule {
			return newBlackhole(t, memory, "carried")
		}},
		{"configuration with a runtime registry", false, func(t *testing.T, memory *publishedFixture) *layout.CpModule {
			module := newBlackhole(t, memory, "a")
			registerRuntimeCounter(t, module)
			return module
		}},
		{"published configuration", false, func(t *testing.T, memory *publishedFixture) *layout.CpModule {
			return publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "a")
		}},
	}
	for _, kind := range modules {
		t.Run(kind.name, func(t *testing.T) {
			failures := map[string]bool{}
			for _, budget := range exhaustionBudgets {
				t.Run(budget.name, func(t *testing.T) {
					memory := newPublishedFixture(t)
					if kind.carried {
						publishCarried(t, memory)
					}
					nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator, budget.blocks...)
					before := sharedState(memory)
					module := kind.module(t, memory)

					err := updateModules(t, memory, module)

					require.ErrorIs(t, err, shmalloc.ErrNoMemory)
					requireLeftAsFound(t, before, memory, module)
					failures[failurePlace(t, err)] = true
				})
			}
			require.Equal(t, map[string]bool{"copy": true, "worker 0": true, "worker 1": true}, failures)
		})
	}
}

// Test_UpdateModules_ReleasedSlotStartsFromZero verifies that a counter
// placed in a slot released by a counted name starts from zero in every
// worker of the generation published with it.
func Test_UpdateModules_ReleasedSlotStartsFromZero(t *testing.T) {
	memory := newPublishedFixture(t)
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "a", "dropped")))
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "a")))
	countAll(memory)

	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "a", "novel")))

	workers := 0
	for counter, values := range publishedValues(memory.Instance().Cp.CpConfigGen.Get()) {
		if shm.String(counter.Name[:]) == "novel" {
			require.Equal(t, make([]uint64, len(values)), values)
			workers++
		}
	}
	require.Equal(t, 2, workers, "both workers count novel")
}

// Test_UpdateModules_CopyFailureFreesCopy verifies that a copy failing at
// any registry reports that registry and frees the generation it copied.
//
// The zone keeps the blocks of the generation and of every registry
// copied before the failing one, and the slots of the failing one, whose
// index then finds no block.
func Test_UpdateModules_CopyFailureFreesCopy(t *testing.T) {
	for failing, name := range copiedRegistries {
		t.Run(name+" registry", func(t *testing.T) {
			memory := newRichFixture(t)
			instance := memory.Instance()
			kept := copyRequests(instance.Cp.CpConfigGen.Get())[:2+2*failing]
			nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator, kept...)
			before := sharedState(memory)
			module := newBlackhole(t, memory, "a")

			err := updateModules(t, memory, module)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.ErrorContains(t, err, "copy "+name+" registry")
			requireLeftAsFound(t, before, memory, module)
		})
	}
}

// Test_UpdateModules_FreesFailedArraysAtTheirSize verifies that a
// context whose pointer array fails goes back at its allocated size.
//
// Its first array goes back too. The zone keeps one block for each
// request the update makes before the failing array, in the update's
// order, so that array finds none; the free bytes and counts must be back
// where they were. The pointer arrays belong to a parent of several
// children, from the entry down to the first chain.
func Test_UpdateModules_FreesFailedArraysAtTheirSize(t *testing.T) {
	cases := []struct {
		name string
		// fixture returns the published dataplane, whose module a the
		// update replaces.
		fixture func(testing.TB) *publishedFixture
		// kept is the requests the zone serves after the copy and before
		// the failing one.
		kept func(devices, objects uintptr) []uintptr
		// failsAt is the allocation the update reports failing.
		failsAt string
	}{
		{
			"pipeline array of an entry of two pipelines",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:11]
			},
			"allocate pipelines of device",
		},
		{
			"pipeline address array of an entry of two pipelines",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:12]
			},
			"allocate pipeline addresses of device",
		},
		{
			"function array of a pipeline of two functions",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:14]
			},
			"allocate functions of pipeline",
		},
		{
			"function address array of a pipeline of two functions",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:15]
			},
			"allocate function addresses of pipeline",
		},
		{
			"chain array of a function of two chains",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:17]
			},
			"allocate chains of function",
		},
		{
			"chain address array of a function of two chains",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:18]
			},
			"allocate chain addresses of function",
		},
		{
			"module array of a chain of two modules",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:20]
			},
			"allocate modules of chain",
		},
		{
			"module address array of a chain of two modules",
			newSplitFixture,
			func(devices, objects uintptr) []uintptr {
				return splitRequests(devices, objects)[:21]
			},
			"allocate module addresses of chain",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := tc.fixture(t)
			instance := memory.Instance()
			published := instance.Cp.CpConfigGen.Get()
			// The published configuration replaces itself: its upsert and
			// link take no block.
			module := publishedModule(t, published, "a")
			devices := uintptr(published.DeviceRegistry.EntityRegistry.Registry.Capacity)
			objects := uintptr(published.ObjectRegistry.EntityRegistry.Registry.Capacity)
			kept := append(copyRequests(published), tc.kept(devices, objects)...)
			nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator, kept...)
			before := sharedState(memory)

			err := updateModules(t, memory, module)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.ErrorContains(t, err, tc.failsAt)
			requireLeftAsFound(t, before, memory, module)
		})
	}
}

// splitRequests returns what a one-worker update of the split fixture
// asks the zone for after the copy, in order, up to the context of the
// first chain.
//
// The entry has two pipelines, the pipeline drop two functions, the
// function two chains and the chain heavy two modules, so each takes its
// two pointer arrays: by relative address and then by absolute, the entry
// first and the chain last. The chain light has one module and takes no
// arrays.
func splitRequests(devices, objects uintptr) []uintptr {
	pointer := shm.PtrSize
	return append(
		treeRequests(devices, objects),
		unsafe.Sizeof(layout.DeviceEctx{}),
		unsafe.Sizeof(layout.DeviceEntryEctx{})+pointer*3,
		pointer*2, pointer*2,
		unsafe.Sizeof(layout.PipelineEctx{}),
		pointer*2, pointer*2,
		unsafe.Sizeof(layout.FunctionEctx{})+pointer*4,
		pointer*2, pointer*2,
		unsafe.Sizeof(layout.ChainEctx{}),
		pointer*2, pointer*2,
	)
}

// treeRequests returns what a one-worker update asks the zone for after
// the copy, in order, up to the worker's object contexts.
//
// The registries' capacities size the device and object tables, and the
// dataplane has one port, whose transmit buckets take a cache line.
func treeRequests(devices, objects uintptr) []uintptr {
	pointer := shm.PtrSize
	return []uintptr{
		pointer,
		unsafe.Sizeof(layout.ConfigGenEctx{}) + pointer*devices,
		pointer * devices,
		2 * devices,
		uintptr(layout.CacheLineSize),
		unsafe.Sizeof(layout.CpConfigCounterStorageRegistry{}),
		8 * unsafe.Sizeof(layout.CpCounterStorage{}),
		8 * 4 * unsafe.Sizeof(layout.HashIndexEntry{}),
		pointer * objects,
	}
}

// moduleRequests returns what a one-worker update of the weighted fixture
// asks the zone for after the copy, in order, up to blackhole a's module
// context.
//
// The entry has one pipeline, the function one chain and the chain one
// module, so none takes pointer arrays: a parent of one child keeps it
// in its own context.
func moduleRequests(devices, objects uintptr) []uintptr {
	pointer := shm.PtrSize
	return append(
		treeRequests(devices, objects),
		unsafe.Sizeof(layout.DeviceEctx{}),
		unsafe.Sizeof(layout.DeviceEntryEctx{})+pointer,
		unsafe.Sizeof(layout.PipelineEctx{}),
		unsafe.Sizeof(layout.FunctionEctx{})+pointer,
		unsafe.Sizeof(layout.ChainEctx{}),
		unsafe.Sizeof(layout.ModuleEctx{}),
	)
}

// Test_UpdateModules_FreesFailedContexts verifies that a context or
// counter storage failing part-way frees it and what it took.
//
// The zone keeps one block for each request the update makes before the
// failing one, in the update's order. A fresh module spawns storages of
// its own, whose block, value handles or pages find no block; a worker's
// storage index finds none; the ninth object's registration grows the
// worker's storage registry, which finds none.
func Test_UpdateModules_FreesFailedContexts(t *testing.T) {
	pointer := shm.PtrSize
	cases := []struct {
		name string
		// fixture returns the published dataplane.
		fixture func(t testing.TB) *publishedFixture
		// module returns the configuration the update publishes.
		module func(t *testing.T, memory *publishedFixture) *layout.CpModule
		// kept is the requests the zone serves after the copy and before
		// the failing one.
		kept func(devices, objects uintptr) []uintptr
		// failsAt is the allocation the update reports failing.
		failsAt string
	}{
		{
			"module whose storage fails",
			newWeightedFixture,
			func(t *testing.T, memory *publishedFixture) *layout.CpModule {
				return newBlackhole(t, memory, "a")
			},
			moduleRequests,
			"allocate storage",
		},
		{
			"worker whose storage index fails",
			newWeightedFixture,
			func(t *testing.T, memory *publishedFixture) *layout.CpModule {
				return newBlackhole(t, memory, "a")
			},
			func(devices, objects uintptr) []uintptr {
				return treeRequests(devices, objects)[:7]
			},
			"allocate counter storage index",
		},
		{
			"module whose value handles fail",
			newWeightedFixture,
			func(t *testing.T, memory *publishedFixture) *layout.CpModule {
				return newBlackhole(t, memory, "a")
			},
			func(devices, objects uintptr) []uintptr {
				return append(moduleRequests(devices, objects), unsafe.Sizeof(layout.CounterStorage{}), pointer)
			},
			"allocate value handles",
		},
		{
			"runtime storage whose page fails",
			newWeightedFixture,
			func(t *testing.T, memory *publishedFixture) *layout.CpModule {
				module := newBlackhole(t, memory, "a")
				registerRuntimeCounter(t, module)
				return module
			},
			func(devices, objects uintptr) []uintptr {
				return append(
					moduleRequests(devices, objects),
					unsafe.Sizeof(layout.CounterStorage{}), pointer, 5*pointer, pointer, pointer,
					unsafe.Sizeof(layout.CounterStorage{}), pointer, unsafe.Sizeof(layout.CounterStorageBlock{}),
				)
			},
			"allocate page of pool 2",
		},
		{
			"object whose registration grows the storage registry",
			func(t testing.TB) *publishedFixture { return newObjectsFixture(t, 9) },
			func(t *testing.T, memory *publishedFixture) *layout.CpModule {
				return publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "a")
			},
			func(devices, objects uintptr) []uintptr {
				requests := treeRequests(devices, objects)
				for range 9 {
					requests = append(requests, unsafe.Sizeof(layout.ObjectEctx{}))
				}
				return requests
			},
			"grow counter storage registry",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := tc.fixture(t)
			instance := memory.Instance()
			published := instance.Cp.CpConfigGen.Get()
			devices := uintptr(published.DeviceRegistry.EntityRegistry.Registry.Capacity)
			objects := uintptr(published.ObjectRegistry.EntityRegistry.Registry.Capacity)
			kept := append(copyRequests(published), tc.kept(devices, objects)...)
			nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator, kept...)
			before := sharedState(memory)
			module := tc.module(t, memory)

			err := updateModules(t, memory, module)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.ErrorContains(t, err, tc.failsAt)
			requireLeftAsFound(t, before, memory, module)
		})
	}
}

// Test_UpdateModules_UpsertFailureFreesCopy verifies that an upsert unable
// to grow a full module registry fails the update and frees the copy.
//
// The published registry holds eight modules, its capacity, so a new one
// needs a larger slot array and index. The zone keeps exactly the blocks
// of the copy, then also those of the grown slots, so the upsert fails at
// the slots or at the index.
func Test_UpdateModules_UpsertFailureFreesCopy(t *testing.T) {
	cases := []struct {
		name string
		// extra is the requests the zone keeps beyond the copy's blocks.
		extra []uintptr
	}{
		{"grown slots unavailable", nil},
		{"grown index unavailable", []uintptr{16 * shm.PtrSize}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			cp := memory.Instance().Cp
			for _, name := range []string{"d", "e", "f", "g", "h"} {
				require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, name)))
			}
			published := cp.CpConfigGen.Get()
			requireFull(t, &published.ModuleRegistry.EntityRegistry.Registry)
			nativetest.LeaveOnly(t, &cp.BlockAllocator, append(copyRequests(published), tc.extra...)...)
			before := sharedState(memory)
			module := newBlackhole(t, memory, "fresh")

			err := updateModules(t, memory, module)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.ErrorContains(t, err, "upsert module")
			requireLeftAsFound(t, before, memory, module)
		})
	}
}

// Test_UpdateModules_WaitsForInstanceCompletion verifies that the publisher
// retains the old generation until the instance acknowledges the new one.
//
// The helper delivers the proposal while the test acknowledges each worker.
// A pin keeps the old generation alive so its reference count shows when
// the publisher drops its reference.
func Test_UpdateModules_WaitsForInstanceCompletion(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	instance.Dp.ExternalWorkerRounds = false
	t.Cleanup(func() { instance.Dp.ExternalWorkerRounds = true })
	module := newBlackhole(t, memory, "a")
	pinned, err := instance.Pin()
	require.NoError(t, err)
	t.Cleanup(pinned.Release)
	old := pinned.Gen

	var publication errgroup.Group
	done := make(chan struct{})
	publication.Go(func() error {
		defer close(done)
		return cpconfig.UpdateModules(instance, []*layout.CpModule{module})
	})
	proposal := awaitProposal(t, memory, done, &publication)
	require.NoError(t, memory.Deliver(instance.Dp, proposal))
	require.Same(t, proposal, awaitProposal(t, memory, done, &publication))
	// A failed assertion can leave the helper waiting for a worker.
	defer func() {
		if t.Failed() {
			memory.Abandon()
		}
	}()
	var delivery errgroup.Group
	delivery.Go(func() error { return memory.Deliver(instance.Dp, proposal) })
	published := awaitGeneration(t, memory, old, done, &publication)
	require.Same(t, proposal, published, "the accepted proposal is published")

	workers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
	roots := unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)
	for idx := range workers {
		require.Equal(t, uint64(2), atomic.LoadUint64(&old.Refcnt), "retired before worker %d acknowledged", idx)
		select {
		case <-done:
			t.Fatalf("the publication returned before worker %d acknowledged: %v", idx, publication.Wait())
		default:
		}
		worker := workers[idx].Get()
		require.Eventually(t, func() bool {
			return worker.ConfigGenEctx.Load() == roots[idx].Get()
		}, publishBound, time.Millisecond, "worker %d was not assigned", idx)
		atomic.StoreUint64(&worker.Gen, published.Gen)
	}
	select {
	case <-done:
		require.NoError(t, publication.Wait())
		require.Equal(t, proposal.Gen, atomic.LoadUint64(&instance.Dp.CompletedGen))
		require.NoError(t, delivery.Wait())
	case <-time.After(publishBound):
		t.Fatalf("the publication did not return within %s", publishBound)
	}
	require.Equal(t, uint64(1), atomic.LoadUint64(&old.Refcnt))
}

// Test_UpdateModules_RefusedProposalPublishesNothing verifies that a
// publication to workers of their own returns the assigner's refusal and
// publishes nothing.
//
// The test refuses the proposal as the dataplane's assigner would, naming
// a module and a worker. The published generation keeps its reference
// count, since the refused one replaced nothing.
func Test_UpdateModules_RefusedProposalPublishesNothing(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	instance.Dp.ExternalWorkerRounds = false
	t.Cleanup(func() { instance.Dp.ExternalWorkerRounds = true })
	before := sharedState(memory)
	refcnt := atomic.LoadUint64(&before.Published.Refcnt)
	module := newBlackhole(t, memory, "a")

	var publication errgroup.Group
	done := make(chan struct{})
	publication.Go(func() error {
		defer close(done)
		return cpconfig.UpdateModules(instance, []*layout.CpModule{module})
	})
	generation := refuseProposal(t, memory, done, &publication)
	var err error
	select {
	case <-done:
		err = publication.Wait()
	case <-time.After(publishBound):
		// The publication still runs on the dataplane's memory.
		memory.Abandon()
		t.Fatalf("the publication did not return within %s", publishBound)
	}

	require.Equal(t, &cpconfig.PrepareError{
		Gen:    generation,
		Kind:   "module",
		Type:   "blackhole",
		Name:   "a",
		Worker: 1,
		Errno:  syscall.EIO,
	}, err)
	requireLeftAsFound(t, before, memory, module)
	require.Equal(t, refcnt, atomic.LoadUint64(&before.Published.Refcnt), "the published generation's references")
}

// refuseProposal takes the pending proposal and refuses it as the blackhole
// type refusing with EIO on worker 1, and returns its number.
//
// The verdict's record is written before its refused state, after which
// the publication may free the generation.
func refuseProposal(
	t *testing.T,
	memory *publishedFixture,
	done <-chan struct{},
	publication *errgroup.Group,
) uint64 {
	t.Helper()
	proposal := takeProposal(t, memory, done, publication)
	generation := proposal.Gen
	verdict := &proposal.Verdict
	verdict.Kind = layout.CpConfigGenVerdictModule
	copy(verdict.Type[:], "blackhole")
	copy(verdict.Name[:], "a")
	verdict.Worker = 1
	verdict.Error = uint32(syscall.EIO)
	atomic.StoreUint32(&verdict.State, layout.CpConfigGenVerdictRefused)
	return generation
}

// takeProposal takes the generation a running publication proposes to
// workers of their own out of the proposal slot, as the dataplane's
// assigner does, leaving its verdict pending.
//
// The test fails if the publication, which closes done when it returns,
// returns first or proposes nothing within the bound.
func takeProposal(
	t *testing.T,
	memory *publishedFixture,
	done <-chan struct{},
	publication *errgroup.Group,
) *layout.CpConfigGen {
	t.Helper()
	proposal := awaitProposal(t, memory, done, publication)
	memory.Instance().Cp.Proposal.Store(nil)
	return proposal
}

func awaitProposal(t *testing.T, memory *publishedFixture, done <-chan struct{}, publication *errgroup.Group) *layout.CpConfigGen {
	t.Helper()
	cp := memory.Instance().Cp
	deadline := time.Now().Add(publishBound)
	for {
		select {
		case <-done:
			t.Fatalf("the publication returned before proposing: %v", publication.Wait())
		default:
		}
		if proposal := cp.Proposal.Load(); proposal != nil {
			return proposal
		}
		if time.Now().After(deadline) {
			memory.Abandon()
			t.Fatalf("no generation was proposed within %s", publishBound)
		}
		runtime.Gosched()
	}
}

// awaitGeneration returns the generation a running publication publishes
// in place of the replaced one, failing the test otherwise.
//
// The test fails if the publication, which closes done when it returns,
// returns first or publishes nothing within the bound.
func awaitGeneration(
	t *testing.T,
	memory *publishedFixture,
	old *layout.CpConfigGen,
	done <-chan struct{},
	publication *errgroup.Group,
) *layout.CpConfigGen {
	t.Helper()
	deadline := time.Now().Add(publishBound)
	for {
		select {
		case <-done:
			t.Fatalf("the publication returned before publishing: %v", publication.Wait())
		default:
		}
		if published := memory.Instance().Cp.CpConfigGen.Load(); published != old {
			return published
		}
		if time.Now().After(deadline) {
			memory.Abandon()
			t.Fatalf("the generation was not published within %s", publishBound)
		}
		runtime.Gosched()
	}
}

// Test_UpdateModules_RefusesMissingObject verifies that a module linking
// an unpublished object is refused after the copy, which is freed.
func Test_UpdateModules_RefusesMissingObject(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	module := newBlackhole(t, memory, "a")
	_, err := cpconfig.LinkObject(module, "ring", "absent")
	require.NoError(t, err)

	err = updateModules(t, memory, module)

	require.ErrorIs(t, err, cpconfig.ErrMissingObject)
	requireLeftAsFound(t, before, memory, module)
}

// publishCarried publishes a blackhole configuration "carried" whose
// extra counters a replacement lacks.
//
// The replacement carries their names and grows its counter registry on
// its agent.
func publishCarried(t *testing.T, memory *publishedFixture) {
	t.Helper()
	var extra []string
	for idx := range 12 {
		extra = append(extra, "extra"+strconv.Itoa(idx))
	}
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "carried", extra...)))
}

// Test_UpdateModules_AgentMemoryFailureFreesCopy verifies that an update
// whose counter link exhausts its agent's memory fails at the link.
//
// The configuration carries twelve names of the one it replaces, and the
// index of the registry that receives them grows twice, to 32 and then
// 64 slots, before the names outgrow its first chunk. The agent keeps no
// block, or one for the first growth only, so the link fails at the first
// growth or at the second. The zone's blocks and every reference go back,
// the module keeps what its link grew until it is freed, and the
// exhaustion is reported.
func Test_UpdateModules_AgentMemoryFailureFreesCopy(t *testing.T) {
	budgets := []struct {
		name   string
		blocks []uintptr
		// indexSlots is the index capacity the failed link leaves.
		indexSlots uint64
	}{
		{"no room for the first index growth", nil, 16},
		{"room for the first index growth only", []uintptr{kilobyte / 4}, 32},
	}
	for _, budget := range budgets {
		t.Run(budget.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			publishCarried(t, memory)
			before := sharedState(memory)
			module := newBlackhole(t, memory, "carried")
			restore := nativetest.LeaveOnly(t, &memory.owner.Agent.BlockAllocator, budget.blocks...)

			err := updateModules(t, memory, module)
			restore()

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.ErrorContains(t, err, "link counter registry")
			require.EqualValues(t, budget.indexSlots, module.CounterRegistry.StrIndex.Capacity, "the growth the link stopped at")
			requireLeftAsFound(t, before, memory, module)
		})
	}
}

// Test_UpdateModules_GenerationCheckSeesBuiltGeneration verifies that a
// check runs under the configuration lock on the generation just built.
//
// It runs once, after the change and the worker contexts are in the copy
// and before the install, with the generation published at hand.
func Test_UpdateModules_GenerationCheckSeesBuiltGeneration(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	published := instance.Cp.CpConfigGen.Get()
	module := newBlackhole(t, memory, "late")
	calls := 0
	var seen *layout.CpConfigGen
	check := cpconfig.WithGenerationCheck(func(old, built *layout.CpConfigGen) error {
		calls++
		require.EqualValues(t, os.Getpid(), atomic.LoadInt32(&instance.Cp.ConfigLock), "the check runs under the configuration lock")
		require.Same(t, published, old, "the check sees the generation published")
		require.Same(t, published, instance.Cp.CpConfigGen.Get(), "the check runs before the install")
		require.Equal(t, published.Gen+1, built.Gen, "the built generation carries the number of its install")
		publishedModule(t, built, "late")
		require.Equal(t, instance.Dp.WorkerCount, built.ConfigGenEctxCount, "the built generation carries a context per worker")
		seen = built
		return nil
	})

	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, memory.deliver(), check))

	require.Equal(t, 1, calls, "the check runs once")
	require.Same(t, seen, instance.Cp.CpConfigGen.Get(), "the generation the check saw is the one installed")
}

// Test_UpdateModules_GenerationCheckRefusalFreesCopy verifies that a
// check's error returns from the update as it is and frees the copy.
//
// The generation built goes with its worker contexts and references,
// leaving the published generation and the owner's holds as they were.
func Test_UpdateModules_GenerationCheckRefusalFreesCopy(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	module := newBlackhole(t, memory, "late")
	refusal := errors.New("the linked map holds sessions")
	refuse := func(*layout.CpConfigGen, *layout.CpConfigGen) error { return refusal }

	err := cpconfig.UpdateModules(memory.Instance(), []*layout.CpModule{module}, memory.deliver(), cpconfig.WithGenerationCheck(refuse))

	require.Same(t, refusal, err)
	requireLeftAsFound(t, before, memory, module)
}

// Test_UpdateModules_DeliveryFailure verifies that only preparation can
// abort publication and a failed switch keeps the old worker roots alive.
func Test_UpdateModules_DeliveryFailure(t *testing.T) {
	for _, phase := range []string{"prepare", "switch"} {
		t.Run(phase, func(t *testing.T) {
			memory := newPublishedFixture(t)
			instance := memory.Instance()
			before := sharedState(memory)
			failure := errors.New("delivery failed")
			deliver := cpconfig.WithDelivery(func(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
				if gen.Verdict.State == layout.CpConfigGenVerdictPrepare {
					require.NoError(t, memory.Deliver(dp, gen))
					require.EqualValues(t, layout.CpConfigGenVerdictAccepted, gen.Verdict.State)
					if phase == "switch" {
						return nil
					}
				}
				if gen.Verdict.State == layout.CpConfigGenVerdictAbort {
					return memory.Deliver(dp, gen)
				}
				return failure
			})
			err := cpconfig.UpdateModules(instance, nil, deliver)
			require.Nil(t, instance.Cp.Proposal.Load())
			require.Same(t, before.Published, instance.Dp.CommittedGen.Get())
			if phase == "prepare" {
				require.ErrorIs(t, err, failure)
				requireLeftAsFound[*layout.CpModule](t, before, memory)
				requireWorkersRunPublished(t, memory)
				return
			}
			require.NoError(t, err)
			installed := instance.Cp.CpConfigGen.Load()
			require.Equal(t, before.Published.Gen+1, installed.Gen)
			require.EqualValues(t, 1, before.Published.Refcnt)
			workers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
			for idx := range workers {
				require.Same(t, before.Roots[idx], workers[idx].Get().ConfigGenEctx.Load())
			}
		})
	}
}

// Test_UpdateModules_InstallReservations verifies that even partial reservations
// unwind before delivery and that a failed reservation cannot publish.
func Test_UpdateModules_InstallReservations(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail string
		want string
	}{
		{"check refused", "c", "c"},
		{"second check refused", "k", "ck"},
		{"second reservation refused", "b", "ckabBA"},
		{"published before release", "", "ckabijpqBAd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			before := sharedState(memory)
			module := newBlackhole(t, memory, "late")
			refused := errors.New("reservation refused")
			trace := make([]byte, 0, len(tc.want))
			step := func(event byte) error {
				trace = append(trace, event)
				if tc.fail == string(event) {
					return refused
				}
				return nil
			}
			err := cpconfig.UpdateModules(memory.Instance(), []*layout.CpModule{module},
				cpconfig.WithInstallReservation(func() error { return step('a') }, func() { step('A') }),
				cpconfig.WithInstallReservation(func() error { return step('b') }, func() { step('B') }),
				cpconfig.WithInstallCheck(func() error { return step('c') }),
				cpconfig.WithInstall(func() { step('i') }),
				cpconfig.WithPublished(func() { step('p') }),
				cpconfig.WithInstallCheck(func() error { return step('k') }),
				cpconfig.WithInstall(func() { step('j') }),
				cpconfig.WithPublished(func() { step('q') }),
				cpconfig.WithDelivery(memory.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) { step('d') })),
			)
			require.Equal(t, tc.want, string(trace))
			if tc.fail != "" {
				require.ErrorIs(t, err, refused)
				requireLeftAsFound(t, before, memory, module)
				requireWorkersRunPublished(t, memory)
				require.Same(t, before.Published, memory.Instance().Dp.CommittedGen.Get())
				return
			}
			require.NoError(t, err)
			requireWorkersRunPublished(t, memory)
		})
	}
}

// newBlackhole returns a blackhole configuration of the name with extra
// own counters of one value each.
func newBlackhole(t testing.TB, memory *publishedFixture, name string, extra ...string) *layout.CpModule {
	t.Helper()
	module, err := cpconfig.NewBlackhole(memory.owner, name)
	require.NoError(t, err)
	for _, counter := range extra {
		_, err = cpconfig.RegisterCounter(&module.CounterRegistry, counter, 1)
		require.NoError(t, err)
	}
	return module
}

// deleteModule deletes the blackhole configuration, delivering the
// contexts to the workers.
func deleteModule(t *testing.T, memory *publishedFixture, name string) error {
	t.Helper()
	return cpconfig.DeleteModule(memory.Instance(), "blackhole", name, memory.deliver())
}

// Test_DeleteModule_RemovesModule verifies that deleting a published
// module configuration no chain runs empties its registry slot, drops its
// owner's loaded count and releases it for its free, and that the workers
// run the generation published without it.
func Test_DeleteModule_RemovesModule(t *testing.T) {
	memory := newPublishedFixture(t)
	module := publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "b")
	loaded := atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount)

	require.NoError(t, deleteModule(t, memory, "b"))

	require.ElementsMatch(t, []zone.Module{
		{Type: "blackhole", Name: "a", Agent: "owner"},
		{Type: "blackhole", Name: "c", Agent: "owner"},
	}, publishedModules(t, memory))
	require.Equal(t, loaded-1, atomic.LoadUint64(&memory.owner.Agent.LoadedEntityCount))
	require.Zero(t, atomic.LoadUint64(&module.Entity.ConfigItem.Refcnt))
	requireWorkersRunPublished(t, memory)
}

// Test_DeleteModule_FailureFreesCopy verifies that a delete of a module
// the generation does not publish, or of one a chain of a device-run
// pipeline runs, is refused before anything is built, publishing nothing
// and taking nothing.
func Test_DeleteModule_FailurePublishesNothing(t *testing.T) {
	cases := []struct {
		name string
		// module is the name of the module the delete names.
		module string
		// check checks the error the delete reports.
		check func(t *testing.T, err error)
	}{
		{
			name:   "module not published",
			module: "absent",
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, cpconfig.ErrNotFound)
			},
		},
		{
			name:   "module a chain runs",
			module: "a",
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, cpconfig.ErrMissingModule)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			before := sharedState(memory)

			err := deleteModule(t, memory, tc.module)

			tc.check(t, err)
			requireLeftAsFound[*layout.CpModule](t, before, memory)
		})
	}
}

// Test_DeleteModule_GenerationCheckRefusalKeepsModule verifies that a
// delete returns its check's refusal as it is and publishes nothing.
func Test_DeleteModule_GenerationCheckRefusalKeepsModule(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	refusal := errors.New("sessions still drain")
	refuse := func(*layout.CpConfigGen, *layout.CpConfigGen) error { return refusal }

	err := cpconfig.DeleteModule(memory.Instance(), "blackhole", "b", memory.deliver(), cpconfig.WithGenerationCheck(refuse))

	require.Same(t, refusal, err)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
}

// Test_DeleteModule_FreeRepublishAndDeleteAgain verifies that a module
// configuration deleted, freed, published again under its name and
// deleted again leaves nothing behind.
//
// Once both are freed the agent's memory and loaded count are back where
// they were, and a third delete finds no module.
func Test_DeleteModule_FreeRepublishAndDeleteAgain(t *testing.T) {
	memory := newPublishedFixture(t)
	owner := memory.owner.Agent
	original := publishedModule(t, memory.Instance().Cp.CpConfigGen.Get(), "b")
	require.NoError(t, deleteModule(t, memory, "b"))
	require.NoError(t, cpconfig.FreeBlackhole(original))
	free := shmalloc.FreeSize(&owner.BlockAllocator)
	loaded := atomic.LoadUint64(&owner.LoadedEntityCount)

	replacement := newBlackhole(t, memory, "b")
	require.NoError(t, updateModules(t, memory, replacement))
	require.NoError(t, deleteModule(t, memory, "b"))
	require.NoError(t, cpconfig.FreeBlackhole(replacement))

	require.Equal(t, free, shmalloc.FreeSize(&owner.BlockAllocator), "the agent's free bytes")
	require.Equal(t, loaded, atomic.LoadUint64(&owner.LoadedEntityCount), "the agent's loaded count")
	require.ErrorIs(t, deleteModule(t, memory, "b"), cpconfig.ErrNotFound)
}

// Test_DeleteModule_CutKeepsTheRunningContexts verifies that deleting a
// module no chain of a device-run pipeline runs takes it out of the
// published generation as it is: no generation is built, the workers'
// contexts and the counter values they hold stay, the module leaves the
// registry and its owner's free reclaims its memory.
func Test_DeleteModule_CutKeepsTheRunningContexts(t *testing.T) {
	memory := newPublishedFixture(t)
	published := memory.Instance().Cp.CpConfigGen.Get()
	roots := registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)
	module := publishedModule(t, published, "b")
	countAll(memory)
	before := publishedCounterValues(memory)
	free := shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator)

	require.NoError(t, deleteModule(t, memory, "b"))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Equal(t, roots, registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount), "the workers' contexts")
	require.Equal(t, before, publishedCounterValues(memory), "the counter values")
	require.Nil(t, registry.LookupModule(&published.ModuleRegistry, "blackhole", "b"))
	require.NoError(t, cpconfig.FreeBlackhole(module), "the owner frees the module")
	require.Greater(t, shmalloc.FreeSize(&memory.owner.Agent.BlockAllocator), free, "the module's memory is freed")
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 2)), 2)
}

// Test_DeleteModule_UnreachedChainStillCuts verifies that a module only a
// chain of a function no device-run pipeline runs names is deleted in
// place as well: the chain holds names alone, and a device update that
// later reaches the chain fails its build naming the missing module.
func Test_DeleteModule_UnreachedChainStillCuts(t *testing.T) {
	memory := newPublishedFixture(t)
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "idle",
		Chains: []cpconfig.FunctionChainConfig{chainOf("spare", 1, "b")},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "spare", Functions: []string{"idle"}}))
	published := memory.Instance().Cp.CpConfigGen.Get()

	require.NoError(t, deleteModule(t, memory, "b"))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Nil(t, registry.LookupModule(&published.ModuleRegistry, "blackhole", "b"))
	reaching, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "spare", Weight: 1}},
	})
	require.NoError(t, err)
	require.ErrorIs(t, updateDevices(t, memory, reaching), cpconfig.ErrMissingModule)
}

// Test_DeleteModule_PinnedGenerationPublishesOne verifies that a pinning
// reader keeps the generation it holds whole: the delete publishes one
// without the module instead, and returns once every worker runs it.
func Test_DeleteModule_PinnedGenerationPublishesOne(t *testing.T) {
	memory := newPublishedFixture(t)
	old, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer old.Release()
	oldSnapshot := old.Modules()

	require.NoError(t, deleteModule(t, memory, "b"))

	current, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer current.Release()
	require.Nil(t, registry.LookupModule(&current.Gen.ModuleRegistry, "blackhole", "b"))
	require.Equal(t, oldSnapshot, old.Modules(), "the pinned generation's modules")
	requireWorkersRunPublished(t, memory)
}

// Test_DeleteModule_ExhaustedZoneDeletesInPlace verifies that the
// in-place delete takes nothing from the control-plane zone: with the
// zone exhausted it still removes the module.
func Test_DeleteModule_ExhaustedZoneDeletesInPlace(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	published := instance.Cp.CpConfigGen.Get()
	t.Cleanup(nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator))

	require.NoError(t, deleteModule(t, memory, "b"))

	require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
	require.Nil(t, registry.LookupModule(&published.ModuleRegistry, "blackhole", "b"))
}

// Test_DeleteModule_LinkingModulePublishesGeneration verifies that a
// module that links objects leaves the published generation whole: the
// workers' trees hold the contexts its links built, so the delete
// publishes a generation without it, and the unlinked object's own
// delete then cuts that one in place.
func Test_DeleteModule_LinkingModulePublishesGeneration(t *testing.T) {
	memory := newFixture(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"blackhole"},
		ObjectTypes: []string{"ring"},
	})
	object := newObject(t, memory, memory.owner.Agent, "events", "hits")
	require.NoError(t, updateObjects(t, memory, object))
	holder := newBlackhole(t, memory, "holder")
	_, err := cpconfig.LinkObjects(holder, "ring", []string{"events"})
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, holder))
	published := memory.Instance().Cp.CpConfigGen.Get()

	require.NoError(t, deleteModule(t, memory, "holder"))

	withoutHolder := memory.Instance().Cp.CpConfigGen.Get()
	require.NotSame(t, published, withoutHolder, "a linking module publishes a generation")
	require.Nil(t, registry.LookupModule(&withoutHolder.ModuleRegistry, "blackhole", "holder"))
	requireWorkersRunPublished(t, memory)

	require.NoError(t, cpconfig.DeleteObject(memory.Instance(), "ring", "events", memory.deliver()))
	require.Same(t, withoutHolder, memory.Instance().Cp.CpConfigGen.Get(), "the unlinked object cuts")
	freeObject(t, object)
	require.NoError(t, cpconfig.FreeBlackhole(holder))

	// A publication past the freed object retires the running contexts
	// and their object links cleanly.
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "late")))
	requireWorkersRunPublished(t, memory)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 2)), 2)
}

// Benchmark_UpdateModules_Blackhole measures building a blackhole
// configuration and publishing it.
//
// The dataplane helper delivers the workers' contexts, and each iteration
// frees the configuration its publication replaced, so the agent's memory
// lasts the run.
func Benchmark_UpdateModules_Blackhole(b *testing.B) {
	b.ReportAllocs()
	memory := newPublishedFixture(b)
	replaced := publishedModule(b, memory.Instance().Cp.CpConfigGen.Get(), "a")
	for b.Loop() {
		module := newBlackhole(b, memory, "a")
		require.NoError(b, updateModules(b, memory, module))
		require.NoError(b, cpconfig.FreeBlackhole(replaced))
		replaced = module
	}
}
