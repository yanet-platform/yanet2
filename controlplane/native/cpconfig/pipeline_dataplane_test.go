//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
)

// updatePipelines publishes the pipelines, delivering the contexts to
// the workers.
func updatePipelines(t testing.TB, memory *publishedFixture, pipelines ...cpconfig.PipelineConfig) error {
	t.Helper()
	return cpconfig.UpdatePipelines(memory.Instance(), pipelines, memory.deliver())
}

// publishedPipeline returns the pipeline of a name the published
// generation holds.
func publishedPipeline(t *testing.T, memory *publishedFixture, name string) *layout.CpPipeline {
	t.Helper()
	pipelines := &memory.Instance().Cp.CpConfigGen.Get().PipelineRegistry.Registry
	for _, item := range registry.Items(pipelines) {
		if pipeline := registry.Pipeline(item); shm.String(pipeline.Name[:]) == name {
			return pipeline
		}
	}
	t.Fatalf("the published generation holds no pipeline %q", name)
	return nil
}

// registeredCounters returns the size of each counter a registry holds,
// by name.
func registeredCounters(counters *layout.CounterRegistry) map[string]uint64 {
	registered := map[string]uint64{}
	for idx := range counters.Count {
		counter := counters.Counter(idx)
		registered[shm.String(counter.Name[:])] = counter.Size
	}
	return registered
}

// Test_UpdatePipelines_DataplaneRunsGoPipelines verifies that the
// dataplane runs pipelines Go published in place of published ones,
// their functions in the given order and an empty one with none.
//
// The first function drops every packet, so the second sees none, and the
// pipeline's counters continue from the replaced pipeline's.
func Test_UpdatePipelines_DataplaneRunsGoPipelines(t *testing.T) {
	memory := newPublishedFixture(t)
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "second",
		Chains: []cpconfig.FunctionChainConfig{chainOf("second_chain", 1, "c")},
	}))
	handlePackets(t, memory, icmpPackets(t, 3))
	pipelineTags := []zone.CounterTag{{Key: "pipeline", Value: "drop"}, {Key: "kind", Value: "pipeline"}}
	before := counterTotal(t, memory, "input", pipelineTags...)
	require.Equal(t, uint64(3), before)

	err := updatePipelines(t, memory,
		cpconfig.PipelineConfig{Name: "drop", Functions: []string{"drop", "second"}},
		cpconfig.PipelineConfig{Name: "dummy"},
	)
	require.NoError(t, err)

	drop := publishedPipeline(t, memory, "drop")
	require.Equal(t, uint64(2), drop.Length)
	functions := drop.Functions(2)
	require.Equal(t, []string{"drop", "second"}, []string{shm.String(functions[0].Name[:]), shm.String(functions[1].Name[:])})
	require.Equal(t, map[string]uint64{
		"input": 2, "output": 2, "drop": 2, "input histogram": 8, "reschedule": 2,
	}, registeredCounters(&drop.CounterRegistry))
	require.Zero(t, publishedPipeline(t, memory, "dummy").Length)

	published := memory.Instance().Cp.CpConfigGen.Get()
	root := unsafe.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)[0].Get()
	var device *layout.DeviceEctx
	for built := range registry.Pointees(registry.Slice(root.DevicePtrs.Get(), root.DeviceCount)) {
		device = built
	}
	require.NotNil(t, device, "port0 has a context")
	input := device.InputPipelines.Get()
	context := registry.EntryPipelines(input)[0].Get()
	var order []string
	for function := range registry.Pointees(registry.PipelineFunctions(context)) {
		order = append(order, shm.String(function.CpFunction.Get().Name[:]))
	}
	require.Equal(t, []string{"drop", "second"}, order, "port0's input runs the functions in order")

	require.Len(t, handlePackets(t, memory, icmpPackets(t, 5)), 5)
	require.Equal(t, before+5, counterTotal(t, memory, "input", pipelineTags...), "pipeline counters continue")
	secondTags := []zone.CounterTag{{Key: "function", Value: "second"}, {Key: "kind", Value: "function"}}
	require.Zero(t, counterTotal(t, memory, "input", secondTags...), "the second function sees no packet")
}

// Test_UpdatePipelines_KeepsASingleFunctionInline verifies that a
// pipeline of one function keeps the function in its context and takes
// no pointer arrays, and that a pipeline of several functions takes them.
//
// A worker walks the functions by index through either, so the slots name
// the functions in their order both ways.
func Test_UpdatePipelines_KeepsASingleFunctionInline(t *testing.T) {
	memory := newPublishedFixture(t)
	inputPipeline := func() *layout.PipelineEctx {
		input := deviceContext(t, memory, "port0").InputPipelines.Get()
		return registry.EntryPipelines(input)[0].Get()
	}
	functionNames := func(pipeline *layout.PipelineEctx) []string {
		var names []string
		slots := registry.PipelineFunctions(pipeline)
		for idx := range slots {
			names = append(names, shm.String(slots[idx].Get().CpFunction.Get().Name[:]))
		}
		return names
	}

	inline := inputPipeline()
	require.Equal(t, uint64(1), inline.Length)
	require.Nil(t, inline.FunctionPtrs.Get(), "a pipeline of one function takes no pointer array")
	require.Nil(t, inline.Functions.Get(), "a pipeline of one function takes no array of addresses")
	require.Same(t, &inline.Function, &registry.PipelineFunctions(inline)[0], "the single slot stands in for the array")
	require.Equal(t, []string{"drop"}, functionNames(inline))

	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "second",
		Chains: []cpconfig.FunctionChainConfig{chainOf("second_chain", 1, "c")},
	}))
	require.NoError(t, updatePipelines(t, memory,
		cpconfig.PipelineConfig{Name: "drop", Functions: []string{"drop", "second"}},
	))

	several := inputPipeline()
	require.Equal(t, uint64(2), several.Length)
	require.Nil(t, several.Function.Get(), "a pipeline of several functions keeps none in its context")
	require.NotNil(t, several.FunctionPtrs.Get())
	require.NotNil(t, several.Functions.Get())
	require.Same(t, several.FunctionPtrs.Get(), &registry.PipelineFunctions(several)[0])
	require.Equal(t, []string{"drop", "second"}, functionNames(several))
}

// Test_UpdatePipelines_RefusesMissingFunction verifies that a pipeline
// running an unpublished function is refused by the contexts' build,
// publishing nothing and taking nothing.
//
// The pipeline is refused as the only function and behind a published
// one, so the free of its context returns a context that took pointer
// arrays and one that kept its function in itself.
func Test_UpdatePipelines_RefusesMissingFunction(t *testing.T) {
	for _, tc := range []struct {
		name      string
		functions []string
	}{
		{"the only function", []string{"absent"}},
		{"behind a published function", []string{"drop", "absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			before := sharedState(memory)

			err := updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "drop", Functions: tc.functions})

			require.ErrorIs(t, err, cpconfig.ErrMissingFunction)
			requireLeftAsFound[*layout.CpModule](t, before, memory)
		})
	}
}

// Test_UpdatePipelines_RefusesRepeatedPipeline verifies that an update
// naming one pipeline twice is refused, publishing nothing and taking
// nothing.
func Test_UpdatePipelines_RefusesRepeatedPipeline(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	pipeline := cpconfig.PipelineConfig{Name: "twice"}

	err := updatePipelines(t, memory, pipeline, pipeline)

	require.ErrorIs(t, err, cpconfig.ErrRepeated)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
}

// pipelineRequests returns what building a pipeline of that many
// functions asks the zone for, in order.
func pipelineRequests(length int) []uintptr {
	node := unsafe.Sizeof(layout.CpPipeline{}) + uintptr(length)*unsafe.Sizeof(layout.CpPipelineFunction{})
	return append([]uintptr{node}, counterRequests(6)...)
}

// Test_UpdatePipelines_ExhaustedZoneFreesUpdate verifies that an update of
// pipelines the zone runs out of memory for at any step frees every block
// it took and drops every reference it took.
//
// The update replaces the published pipeline and adds a new one, so a
// failure inside the second finds the first in the copy. On a full
// registry the upsert of a new pipeline fails to grow it, and the
// pipeline it refused goes back too.
func Test_UpdatePipelines_ExhaustedZoneFreesUpdate(t *testing.T) {
	t.Run("registry with room", func(t *testing.T) {
		requests := append(pipelineRequests(1), pipelineRequests(2)...)
		budgets := prefixBudgets(requests, contextTails...)
		requireExhaustionLeavesAsFound(t, newPublishedFixture, func(t *testing.T, memory *publishedFixture) error {
			return updatePipelines(t, memory,
				cpconfig.PipelineConfig{Name: "drop", Functions: []string{"drop"}},
				cpconfig.PipelineConfig{Name: "fresh", Functions: []string{"drop", "drop"}},
			)
		}, budgets, []string{
			`pipeline "drop": allocate pipeline`,
			`pipeline "drop": register`,
			`pipeline "fresh": allocate pipeline`,
			`pipeline "fresh": register`,
			"worker 0",
			"worker 1",
		})
	})
	t.Run("full registry", func(t *testing.T) {
		requests := pipelineRequests(0)
		budgets := []requestBudget{
			{"no room for grown slots", requests},
			{"no room for a grown index", append(slices.Clip(requests), 16*shm.PtrSize)},
		}
		requireExhaustionLeavesAsFound(t, newFullPipelinesFixture, func(t *testing.T, memory *publishedFixture) error {
			return updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "ninth"})
		}, budgets, []string{`upsert pipeline "ninth"`})
	})
}

// newFullPipelinesFixture returns a published fixture whose pipeline
// registry is full: drop, dummy and six empty pipelines no device runs
// fill its eight slots.
func newFullPipelinesFixture(t testing.TB) *publishedFixture {
	t.Helper()
	memory := newPublishedFixture(t)
	var pipelines []cpconfig.PipelineConfig
	for idx := range 6 {
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: fmt.Sprintf("idle%d", idx)})
	}
	require.NoError(t, updatePipelines(t, memory, pipelines...))
	requireFull(t, &memory.Instance().Cp.CpConfigGen.Get().PipelineRegistry.Registry)
	return memory
}

// Test_UpdatePipelines_DataplaneRunsGoTopology verifies that packets on a
// device run a module, function and pipeline Go published, the module
// counting into a runtime registry Go added.
//
// The device's input pipeline runs the Go function, whose chain runs the
// Go module; the module drops every packet, and the module's counters and
// the device's count them by their tags.
func Test_UpdatePipelines_DataplaneRunsGoTopology(t *testing.T) {
	memory := newPublishedFixture(t)
	name := strings.Repeat("n", 78) + "N"
	module := newBlackhole(t, memory, name)
	registerRuntimeCounter(t, module)
	require.NoError(t, updateModules(t, memory, module))
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "native",
		Chains: []cpconfig.FunctionChainConfig{chainOf("native_chain", 1, name)},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "drop", Functions: []string{"native"}}))
	deviceTags := []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}
	received := counterTotal(t, memory, "input_rx", deviceTags...)

	dropped := handlePackets(t, memory, icmpPackets(t, 4))

	require.Len(t, dropped, 4, "the Go module drops every packet")
	moduleTags := []zone.CounterTag{{Key: "module_name", Value: name}, {Key: "kind", Value: "module"}}
	require.Equal(t, uint64(4), counterTotal(t, memory, "drop", moduleTags...))
	require.Equal(t, received+4, counterTotal(t, memory, "input_rx", deviceTags...))
	runtimeTags := []zone.CounterTag{{Key: "module_name", Value: name}, {Key: "kind", Value: "runtime"}, {Key: "config", Value: "rules"}}
	require.Zero(t, counterTotal(t, memory, "hits", runtimeTags...), "the runtime registry has a storage")
}

// Test_UpdatePipelines_DataplaneRunsEveryStageOfSeveral verifies that
// the dataplane runs every function of a pipeline of several and every
// module of a chain of several, each behind the one before it.
//
// The first function runs a chain of two decap modules and the second a
// blackhole. The first decap strips the tunnel of the frames that carry
// one and hands every frame on, so the second receives every frame at
// its plain length, and the blackhole behind the first function drops
// every frame.
func Test_UpdatePipelines_DataplaneRunsEveryStageOfSeveral(t *testing.T) {
	memory := newFixture(t, nativetest.Config{
		Devices: []string{"port0"},
		Modules: []string{"blackhole", "decap"},
	})
	strip, err := decapshm.NewConfig(
		memory.owner, "strip", []netip.Prefix{netip.MustParsePrefix("2001:db8::2/128")},
	)
	require.NoError(t, err)
	count, err := decapshm.NewConfig(memory.owner, "count", nil)
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, strip, count, newBlackhole(t, memory, "a")))
	require.NoError(t, updateFunctions(t, memory,
		cpconfig.FunctionConfig{Name: "pass", Chains: []cpconfig.FunctionChainConfig{{
			Chain: cpconfig.ChainConfig{Name: "pass_chain", Modules: []cpconfig.ChainModuleConfig{
				{Type: "decap", Name: "strip"},
				{Type: "decap", Name: "count"},
			}},
			Weight: 1,
		}}},
		cpconfig.FunctionConfig{Name: "sink", Chains: []cpconfig.FunctionChainConfig{chainOf("sink_chain", 1, "a")}},
	))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "stages", Functions: []string{"pass", "sink"}}))
	device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "stages", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, device))

	plain := icmpPackets(t, 1)[0]
	tunnel := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
			DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
			EthernetType: layers.EthernetTypeIPv6,
		},
		&layers.IPv6{
			Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolIPv4,
			SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8::2"),
		},
		gopacket.Payload(plain[14:]),
	).Data()
	const each = 3
	var frames [][]byte
	for range each {
		frames = append(frames, plain, tunnel)
	}
	require.Len(t, handlePackets(t, memory, frames), 2*each, "the blackhole drops every frame")

	passing := zone.ModulePosition{
		Device: "port0", Pipeline: "stages", Function: "pass", Chain: "pass_chain", ModuleType: "decap",
	}
	stripping := passing
	stripping.ModuleName = "strip"
	memory.RequireModuleCounter(
		t, stripping, "rx", 2*each, uint64(each*(len(plain)+len(tunnel))),
	)
	memory.RequireModuleCounter(t, stripping, "tx", 2*each, uint64(2*each*len(plain)))
	counting := passing
	counting.ModuleName = "count"
	memory.RequireModuleCounter(t, counting, "rx", 2*each, uint64(2*each*len(plain)))
	sink := zone.ModulePosition{
		Device: "port0", Pipeline: "stages", Function: "sink", Chain: "sink_chain", ModuleType: "blackhole", ModuleName: "a",
	}
	memory.RequireModuleCounter(t, sink, "drop", 2*each, uint64(2*each*len(plain)))

	// Decapsulation changes bytes between the boundaries. The second
	// function receives the shorter frames and leaves no pipeline output.
	current, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer current.Release()
	check := func(kind, name, counter string, packets, bytes uint64) {
		t.Helper()
		groups, err := current.CountersByTags([]zone.CounterTag{
			{Key: "kind", Value: kind}, {Key: kind, Value: name},
		}, []string{counter})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Counters, 1)
		require.Equal(t, []uint64{packets, bytes}, groups[0].Counters[0].Values[0], "%s %s", name, counter)
	}
	incoming := uint64(each * (len(plain) + len(tunnel)))
	stripped := uint64(2 * each * len(plain))
	check("function", "pass", "input", 2*each, incoming)
	check("function", "pass", "output", 2*each, stripped)
	check("function", "sink", "input", 2*each, stripped)
	check("pipeline", "stages", "input", 2*each, incoming)
	check("pipeline", "stages", "drop", 2*each, stripped)
	check("pipeline", "stages", "output", 0, 0)
}

// Test_DeletePipeline_InvalidNameBeforeInstance verifies that names the shared
// field cannot represent are refused before touching shared memory.
func Test_DeletePipeline_InvalidNameBeforeInstance(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"overlong name", strings.Repeat("x", len(layout.CpPipeline{}.Name))},
		{"embedded NUL", "idle\x00suffix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, cpconfig.DeletePipeline(nil, tc.value), cpconfig.ErrInvalidName)
		})
	}
}

// Test_DeletePipeline_AbsentBeforeAllocation verifies that an absent delete
// reports not found even when the generation pool has no free blocks.
func Test_DeletePipeline_AbsentBeforeAllocation(t *testing.T) {
	memory := newPublishedFixture(t)
	restore := nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator)
	defer restore()
	before := sharedState(memory)
	err := cpconfig.DeletePipeline(memory.Instance(), "absent", memory.deliver())
	require.ErrorIs(t, err, cpconfig.ErrNotFound)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
}

// Test_DeletePipeline_LiveRefusalPreservesGraph verifies that deleting a
// device-reachable pipeline leaves its graph and packet processing intact.
func Test_DeletePipeline_LiveRefusalPreservesGraph(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	err := cpconfig.DeletePipeline(memory.Instance(), "drop", memory.deliver())
	require.ErrorIs(t, err, cpconfig.ErrMissingPipeline)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 3)), 3)
}

// Test_DeletePipeline_PinnedReplacementDeleteRecreate verifies that pinned
// generations retain their definitions across replacement and deletion.
//
// Later readers see recreation, and releasing pins reclaims their memory.
func Test_DeletePipeline_PinnedReplacementDeleteRecreate(t *testing.T) {
	memory := newPublishedFixture(t)
	original := idlePipeline()
	require.NoError(t, updatePipelines(t, memory, original))
	old, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer old.Release()
	originalSnapshot := old.Pipelines()
	replacement := cpconfig.PipelineConfig{Name: "idle", Functions: []string{"drop", "absent"}}
	require.NoError(t, updatePipelines(t, memory, replacement))
	middle, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer middle.Release()
	replacementSnapshot := middle.Pipelines()
	require.NotEqual(t, originalSnapshot, replacementSnapshot)
	require.NoError(t, cpconfig.DeletePipeline(memory.Instance(), "idle", memory.deliver()))
	current, err := memory.Instance().Pin()
	require.NoError(t, err)
	require.Nil(t, registry.LookupPipeline(&current.Gen.PipelineRegistry, "idle"))
	current.Release()
	require.Equal(t, originalSnapshot, old.Pipelines())
	require.Equal(t, replacementSnapshot, middle.Pipelines())
	require.NoError(t, updatePipelines(t, memory, original))
	current, err = memory.Instance().Pin()
	require.NoError(t, err)
	require.Equal(t, originalSnapshot, current.Pipelines())
	current.Release()
	free := shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator)
	old.Release()
	middle.Release()
	require.Greater(t, shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator), free)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 2)), 2)
}

// Test_DeletePipeline_UnpinnedHonorsFences verifies that an in-place delete
// cannot bypass writer or install checks when the last reader leaves.
func Test_DeletePipeline_UnpinnedHonorsFences(t *testing.T) {
	memory := newIdlePipelineFixture(t)
	instance := memory.Instance()
	before := instance.Cp.CpConfigGen.Load()
	require.EqualValues(t, 1, before.Refcnt)

	err := cpconfig.DeletePipeline(instance, "idle", memory.deliver(), cpconfig.WithInstallCheck(func() error {
		return cpconfig.ErrPrecondition
	}))
	require.ErrorIs(t, err, cpconfig.ErrPrecondition)
	released := false
	reservation := cpconfig.WithInstallReservation(func() error {
		return cpconfig.ErrPrecondition
	}, func() { released = true })
	err = cpconfig.DeletePipeline(instance, "idle", memory.deliver(), reservation)
	require.ErrorIs(t, err, cpconfig.ErrPrecondition)
	require.True(t, released)
	require.Same(t, before, instance.Cp.CpConfigGen.Load())
	require.NotNil(t, registry.LookupPipeline(&before.PipelineRegistry, "idle"))

	for _, tc := range []struct {
		name      string
		option    func(func()) cpconfig.UpdateOption
		published bool
	}{
		{"install", cpconfig.WithInstall, false},
		{"published", cpconfig.WithPublished, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := newIdlePipelineFixture(t)
			instance := memory.Instance()
			before := instance.Cp.CpConfigGen.Load()
			require.EqualValues(t, 1, before.Refcnt)
			var observed *layout.CpConfigGen
			calls := 0
			observe := tc.option(func() {
				calls++
				observed = instance.Cp.CpConfigGen.Load()
			})
			require.NoError(t, cpconfig.DeletePipeline(instance, "idle", memory.deliver(), observe))
			after := instance.Cp.CpConfigGen.Load()
			require.NotSame(t, before, after)
			require.Nil(t, registry.LookupPipeline(&after.PipelineRegistry, "idle"))
			require.Equal(t, 1, calls)
			if tc.published {
				require.Same(t, after, observed)
			} else {
				require.Same(t, before, observed)
			}
		})
	}
}

// Test_DeletePipeline_CutKeepsTheRunningContexts verifies that deleting
// a pipeline no device runs takes it out of the published generation as
// it is: no generation is built, the workers' contexts and the counter
// values they hold stay, the pipeline leaves the registry and its memory
// goes back to the zone.
func Test_DeletePipeline_CutKeepsTheRunningContexts(t *testing.T) {
	memory := newIdlePipelineFixture(t)
	published := memory.Instance().Cp.CpConfigGen.Get()
	roots := registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)
	countAll(memory)
	before := publishedCounterValues(memory)
	free := shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator)

	require.NoError(t, cpconfig.DeletePipeline(memory.Instance(), "idle", memory.deliver()))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Equal(t, roots, registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount), "the workers' contexts")
	require.Equal(t, before, publishedCounterValues(memory), "the counter values")
	require.Nil(t, registry.LookupPipeline(&published.PipelineRegistry, "idle"))
	require.Greater(t, shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator), free, "the pipeline's memory is freed")
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 2)), 2)
}

// idlePipeline returns a pipeline no device runs, its first function one
// the generation does not publish.
func idlePipeline() cpconfig.PipelineConfig {
	return cpconfig.PipelineConfig{Name: "idle", Functions: []string{"absent", "drop"}}
}

// newIdlePipelineFixture returns a live topology plus a disconnected entry.
func newIdlePipelineFixture(t testing.TB) *publishedFixture {
	t.Helper()
	memory := newPublishedFixture(t)
	require.NoError(t, updatePipelines(t, memory, idlePipeline()))
	return memory
}

// Test_DeletePipeline_ExhaustedZoneFreesCandidate verifies that deleting
// an unreached pipeline takes nothing from the zone, and that exhaustion
// releases the candidate and retains the published graph and its
// references when a reader pins the generation and the delete builds.
//
// The pinned failures cover the generation copy and both workers'
// contexts.
func Test_DeletePipeline_ExhaustedZoneFreesCandidate(t *testing.T) {
	deleteIdle := func(t *testing.T, memory *publishedFixture) error {
		t.Helper()
		instance := memory.Instance()
		pinned, err := instance.Pin()
		require.NoError(t, err)
		defer pinned.Release()
		return cpconfig.DeletePipeline(instance, "idle", memory.deliver())
	}
	t.Run("copy allocation failures", func(t *testing.T) {
		for prefix := range 1 + 2*len(copiedRegistries) {
			t.Run(fmt.Sprintf("first %d copy allocations", prefix), func(t *testing.T) {
				memory := newIdlePipelineFixture(t)
				requests := copyRequests(memory.Instance().Cp.CpConfigGen.Get())
				restore := nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator, requests[:prefix]...)
				defer restore()
				before := sharedState(memory)
				err := deleteIdle(t, memory)
				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				requireLeftAsFound[*layout.CpModule](t, before, memory)
			})
		}
	})
	t.Run("worker context failures", func(t *testing.T) {
		requireExhaustionLeavesAsFound(t, newIdlePipelineFixture, deleteIdle, prefixBudgets(nil, contextTails...), []string{"allocate worker roots", "worker 0", "worker 1"})
	})
	t.Run("unpinned", func(t *testing.T) {
		memory := newIdlePipelineFixture(t)
		instance := memory.Instance()
		published := instance.Cp.CpConfigGen.Get()
		t.Cleanup(nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator))

		require.NoError(t, cpconfig.DeletePipeline(instance, "idle", memory.deliver()))

		require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
		require.Nil(t, registry.LookupPipeline(&published.PipelineRegistry, "idle"))
	})
}

// Test_UpdatePipelines_BoundaryHistory verifies that changing the first
// or last function neither imports prior traffic nor loses old totals.
//
// The empty chain passes traffic, while a blackhole consumes it.
func Test_UpdatePipelines_BoundaryHistory(t *testing.T) {
	memory := newPublishedFixture(t)
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name: "wire", Chains: []cpconfig.FunctionChainConfig{chainOf("empty", 1)},
	}))
	frames := icmpPackets(t, 3)
	var packets, passed uint64
	check := func() {
		t.Helper()
		current, err := memory.Instance().Pin()
		require.NoError(t, err)
		defer current.Release()
		groups, err := current.CountersByTags([]zone.CounterTag{
			{Key: "pipeline", Value: "drop"}, {Key: "kind", Value: "pipeline"},
		}, []string{"input", "output"})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Counters, 2)
		for _, counter := range groups[0].Counters {
			want := packets
			if counter.Name == "output" {
				want = passed
			}
			require.Equal(t, [][]uint64{{want, want * uint64(len(frames[0]))}, {0, 0}}, counter.Values, counter.Name)
		}
	}
	for _, functions := range [][]string{
		{"wire"}, {"wire", "drop"}, {"drop", "wire"}, {"wire", "drop"}, {"wire"}, nil, {"drop"},
	} {
		require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "drop", Functions: functions}))
		check()
		handlePackets(t, memory, frames)
		packets += uint64(len(frames))
		if !slices.Contains(functions, "drop") {
			passed += uint64(len(frames))
		}
		check()
	}
}
