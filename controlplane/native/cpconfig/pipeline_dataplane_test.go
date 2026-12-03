//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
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
	names := registry.Slice(counters.Names.Get(), counters.Count)
	for idx := range names {
		registered[shm.String(names[idx].Name[:])] = names[idx].Size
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
		"input": 2, "output": 2, "drop": 2, "input histogram": 8, "pending_input": 2, "pending_output": 2,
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
	context := unsafe.Slice(input.PipelinePtrs.Get(), input.PipelineCount)[0].Get()
	var order []string
	for function := range registry.Pointees(registry.Slice(context.FunctionPtrs.Get(), context.Length)) {
		order = append(order, shm.String(function.CpFunction.Get().Name[:]))
	}
	require.Equal(t, []string{"drop", "second"}, order, "port0's input runs the functions in order")

	require.Len(t, handlePackets(t, memory, icmpPackets(t, 5)), 5)
	require.Equal(t, before+5, counterTotal(t, memory, "input", pipelineTags...), "pipeline counters continue")
	secondTags := []zone.CounterTag{{Key: "function", Value: "second"}, {Key: "kind", Value: "function"}}
	require.Zero(t, counterTotal(t, memory, "input", secondTags...), "the second function sees no packet")
}

// Test_UpdatePipelines_RefusesMissingFunction verifies that a pipeline
// running an unpublished function is refused by the contexts' build,
// publishing nothing and taking nothing.
func Test_UpdatePipelines_RefusesMissingFunction(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)

	err := updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "drop", Functions: []string{"absent"}})

	require.ErrorIs(t, err, cpconfig.ErrMissingFunction)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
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
	module := newBlackhole(t, memory, "native")
	registerRuntimeCounter(t, module)
	require.NoError(t, updateModules(t, memory, module))
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "native",
		Chains: []cpconfig.FunctionChainConfig{chainOf("native_chain", 1, "native")},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "drop", Functions: []string{"native"}}))
	deviceTags := []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}
	received := counterTotal(t, memory, "input_rx", deviceTags...)

	dropped := handlePackets(t, memory, icmpPackets(t, 4))

	require.Len(t, dropped, 4, "the Go module drops every packet")
	moduleTags := []zone.CounterTag{{Key: "module_name", Value: "native"}, {Key: "kind", Value: "module"}}
	require.Equal(t, uint64(4), counterTotal(t, memory, "drop", moduleTags...))
	require.Equal(t, received+4, counterTotal(t, memory, "input_rx", deviceTags...))
	runtimeTags := []zone.CounterTag{{Key: "module_name", Value: "native"}, {Key: "kind", Value: "runtime"}, {Key: "config", Value: "rules"}}
	require.Zero(t, counterTotal(t, memory, "hits", runtimeTags...), "the runtime registry has a storage")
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

// Test_DeletePipeline_ExhaustedZoneFreesCandidate verifies that exhaustion
// releases the candidate and retains the published graph and its references.
//
// Failures cover the generation copy and both workers' contexts.
func Test_DeletePipeline_ExhaustedZoneFreesCandidate(t *testing.T) {
	t.Run("copy allocation failures", func(t *testing.T) {
		for prefix := range 1 + 2*len(copiedRegistries) {
			t.Run(fmt.Sprintf("first %d copy allocations", prefix), func(t *testing.T) {
				memory := newIdlePipelineFixture(t)
				requests := copyRequests(memory.Instance().Cp.CpConfigGen.Get())
				restore := nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator, requests[:prefix]...)
				defer restore()
				before := sharedState(memory)
				err := cpconfig.DeletePipeline(memory.Instance(), "idle", memory.deliver())
				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				requireLeftAsFound[*layout.CpModule](t, before, memory)
			})
		}
	})
	t.Run("worker context failures", func(t *testing.T) {
		requireExhaustionLeavesAsFound(t, newIdlePipelineFixture, func(t *testing.T, memory *publishedFixture) error {
			return cpconfig.DeletePipeline(memory.Instance(), "idle", memory.deliver())
		}, prefixBudgets(nil, contextTails...), []string{"allocate worker roots", "worker 0", "worker 1"})
	})
}
