//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// updateFunctions publishes the functions, delivering the contexts to
// the workers.
func updateFunctions(t testing.TB, memory *publishedFixture, functions ...cpconfig.FunctionConfig) error {
	t.Helper()
	return cpconfig.UpdateFunctions(memory.Instance(), functions, memory.deliver())
}

// chainOf returns a chain of the name running the blackhole
// configurations of the names, in order.
func chainOf(name string, weight uint64, modules ...string) cpconfig.FunctionChainConfig {
	chain := cpconfig.FunctionChainConfig{Chain: cpconfig.ChainConfig{Name: name}, Weight: weight}
	for _, module := range modules {
		chain.Chain.Modules = append(chain.Chain.Modules, cpconfig.ChainModuleConfig{Type: "blackhole", Name: module})
	}
	return chain
}

// counterTotal returns the first values of a counter of the storages the
// tags select in the published generation, summed over the workers.
func counterTotal(t *testing.T, memory *publishedFixture, name string, tags ...zone.CounterTag) uint64 {
	t.Helper()
	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters(tags)
	require.NoError(t, err)
	total := uint64(0)
	found := false
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name != name {
				continue
			}
			found = true
			for _, values := range counter.Values {
				total += values[0]
			}
		}
	}
	require.True(t, found, "a storage of the tags %v counts %q", tags, name)
	return total
}

// publishedFunction returns the function of a name the published
// generation holds.
func publishedFunction(t *testing.T, memory *publishedFixture, name string) *layout.CpFunction {
	t.Helper()
	functions := &memory.Instance().Cp.CpConfigGen.Get().FunctionRegistry.Registry
	for _, item := range registry.Items(functions) {
		if function := registry.Function(item); shm.String(function.Name[:]) == name {
			return function
		}
	}
	t.Fatalf("the published generation holds no function %q", name)
	return nil
}

// Test_UpdateFunctions_DataplaneRunsGoFunction verifies that the dataplane
// runs weighted chains Go published in place of a published function.
//
// The chains' modules together drop every packet, the function's counters
// continue from the replaced function's, and the storage of the chain of
// the replaced chain's name keeps the values counted before the update.
func Test_UpdateFunctions_DataplaneRunsGoFunction(t *testing.T) {
	memory := newPublishedFixture(t)
	handlePackets(t, memory, icmpPackets(t, 3))
	countAll(memory)
	functionTags := []zone.CounterTag{{Key: "function", Value: "drop"}, {Key: "kind", Value: "function"}}
	chainTags := []zone.CounterTag{{Key: "chain", Value: "drop_chain"}, {Key: "kind", Value: "chain"}}
	// Each of two workers has one synthetic reschedule in both the
	// chain and the module that the update will remove.
	require.Equal(t, uint64(4), counterTotal(t, memory, "reschedule", chainTags...))
	before := counterTotal(t, memory, "input", functionTags...)

	err := updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "drop",
		Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 3, "b"), chainOf("light", 1, "c")},
	})
	require.NoError(t, err)

	function := publishedFunction(t, memory, "drop")
	require.Equal(t, uint64(2), function.ChainCount)
	chains := function.Chains(2)
	require.Equal(t, "drop_chain", shm.String(chains[0].CpChain.Get().Name[:]))
	require.Equal(t, uint64(3), chains[0].Weight)
	require.Equal(t, "light", shm.String(chains[1].CpChain.Get().Name[:]))

	require.Len(t, handlePackets(t, memory, icmpPackets(t, 5)), 5, "the chains' blackholes drop every packet")
	require.Equal(t, before+5, counterTotal(t, memory, "input", functionTags...), "function counters continue")
	drops := uint64(0)
	for _, name := range []string{"b", "c"} {
		drops += counterTotal(t, memory, "drop",
			zone.CounterTag{Key: "module_name", Value: name}, zone.CounterTag{Key: "kind", Value: "module"},
		)
	}
	require.Equal(t, uint64(5), drops, "the chains' modules count the drops")
	require.Equal(t, uint64(4), counterTotal(t, memory, "reschedule", chainTags...))
	require.Equal(t, uint64(6), counterTotal(t, memory, "reschedule", functionTags...))
	require.Equal(t, uint64(8), counterTotal(t, memory, "reschedule",
		zone.CounterTag{Key: "pipeline", Value: "drop"}, zone.CounterTag{Key: "kind", Value: "pipeline"},
	))
}

// Test_UpdateFunctions_KeepsASingleModuleInline verifies that a chain of
// one module keeps the module in its context and takes no pointer
// arrays, and that a chain of several modules takes them.
//
// A worker walks the modules by index through either, so the slots name
// the modules in their order both ways, and the link pass reaches a
// module kept in its chain: one that names devices gets their entries.
func Test_UpdateFunctions_KeepsASingleModuleInline(t *testing.T) {
	memory := newRichFixture(t)
	input := deviceContext(t, memory, "port0").InputPipelines.Get()
	pipeline := registry.EntryPipelines(input)[0].Get()
	function := registry.PipelineFunctions(pipeline)[0].Get()
	chains := map[string]*layout.ChainEctx{}
	slots := registry.FunctionChains(function)
	for idx := range slots {
		chain := slots[idx].Get()
		chains[shm.String(chain.CpChain.Get().Name[:])] = chain
	}
	moduleNames := func(chain *layout.ChainEctx) []string {
		var names []string
		slots := registry.ChainModules(chain)
		for idx := range slots {
			module := slots[idx].Get().CpModule.Get()
			names = append(names, shm.String(module.Name[:]))
		}
		return names
	}

	light, heavy := chains["light"], chains["heavy"]
	require.NotNil(t, light)
	require.NotNil(t, heavy)

	require.Equal(t, uint64(1), light.Length)
	require.Nil(t, light.ModulePtrs.Get(), "a chain of one module takes no pointer array")
	require.Nil(t, light.Modules.Get(), "a chain of one module takes no array of addresses")
	require.Same(t, &light.Module, &registry.ChainModules(light)[0], "the single slot stands in for the array")
	require.Equal(t, []string{"a"}, moduleNames(light))

	require.Equal(t, uint64(2), heavy.Length)
	require.Nil(t, heavy.Module.Get(), "a chain of several modules keeps none in its context")
	require.NotNil(t, heavy.ModulePtrs.Get())
	require.NotNil(t, heavy.Modules.Get())
	require.Same(t, heavy.ModulePtrs.Get(), &registry.ChainModules(heavy)[0])
	require.Equal(t, []string{"a", "linked"}, moduleNames(heavy))

	// The module that names devices runs behind a function of one chain,
	// which the second pipeline of the entry runs.
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "alone",
		Chains: []cpconfig.FunctionChainConfig{chainOf("alone_chain", 1, "linked")},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "dummy", Functions: []string{"alone"}}))
	var alone *layout.ModuleEctx
	pipelines := registry.EntryPipelines(deviceContext(t, memory, "port0").InputPipelines.Get())
	for idx := range pipelines {
		pipeline := pipelines[idx].Get()
		if shm.String(pipeline.CpPipeline.Get().Name[:]) != "dummy" {
			continue
		}
		function := registry.PipelineFunctions(pipeline)[0].Get()
		chain := registry.FunctionChains(function)[0].Get()
		alone = registry.ChainModules(chain)[0].Get()
	}
	require.NotNil(t, alone)
	require.Equal(t, "linked", shm.String(alone.CpModule.Get().Name[:]))
	require.Equal(t, uint64(3), alone.DeviceTargetCount, "the devices named, port1 and virt")
	targets := unsafe.Slice(alone.DeviceTargets.Get(), alone.DeviceTargetCount)
	require.Same(t, deviceContext(t, memory, "port1").InputPipelines.Get(), targets[1].InputEntry.Get())
	require.Same(t, deviceContext(t, memory, "virt").OutputPipelines.Get(), targets[2].OutputEntry.Get())
}

// Test_UpdateFunctions_RefusesMissingModule verifies that a function whose
// chain runs an unpublished module is refused by the contexts' build,
// publishing nothing and taking nothing.
//
// The chain is refused as the only module and behind a published one, so
// the free of its context returns a context that took pointer arrays and
// one that kept its module in itself.
func Test_UpdateFunctions_RefusesMissingModule(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modules []string
	}{
		{"the only module", []string{"absent"}},
		{"behind a published module", []string{"a", "absent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublishedFixture(t)
			before := sharedState(memory)

			err := updateFunctions(t, memory, cpconfig.FunctionConfig{
				Name:   "drop",
				Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 1, tc.modules...)},
			})

			require.ErrorIs(t, err, cpconfig.ErrMissingModule)
			requireLeftAsFound[*layout.CpModule](t, before, memory)
		})
	}
}

// Test_UpdateFunctions_RefusesWeightSumPastBound verifies that a function
// whose chains each weigh within the bound but sum past it is refused by
// the contexts' build as an invalid argument, publishing nothing and
// taking nothing.
func Test_UpdateFunctions_RefusesWeightSumPastBound(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)

	err := updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name:   "drop",
		Chains: []cpconfig.FunctionChainConfig{chainOf("heavy", 40000, "a"), chainOf("light", 40000, "b")},
	})

	require.ErrorIs(t, err, cpconfig.ErrInvalidWeight)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
}

// Test_UpdateFunctions_RefusesRepeatedFunction verifies that an update
// naming one function twice is refused, publishing nothing and taking
// nothing.
func Test_UpdateFunctions_RefusesRepeatedFunction(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	function := cpconfig.FunctionConfig{Name: "twice", Chains: []cpconfig.FunctionChainConfig{chainOf("chain", 1, "a")}}

	err := updateFunctions(t, memory, function, function)

	require.ErrorIs(t, err, cpconfig.ErrRepeated)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
}

// buildPlace classifies failure locations in a topology build.
//
// It distinguishes worker roots, individual workers' contexts, function,
// chain and pipeline construction, and registry updates.
var buildPlace = regexp.MustCompile(
	`allocate worker roots|worker \d+|(function|pipeline) "[^"]*": (chain "[^"]*": )?(allocate \w+|register)|` +
		`upsert (function|pipeline) "[^"]*"`,
)

// requireExhaustionLeavesAsFound runs an update on fresh fixtures whose
// zone keeps the blocks of the copy and those of each budget, and fails
// unless it stops at every one of the places.
//
// An update that runs out of memory must leave the shared state as it
// found it. A budget may also carry the update through: the budgets past
// the update's own requests overlap to stop it in each worker.
func requireExhaustionLeavesAsFound(
	t *testing.T,
	fixture func(t testing.TB) *publishedFixture,
	update func(t *testing.T, memory *publishedFixture) error,
	budgets []requestBudget,
	places []string,
) {
	t.Helper()
	stopped := map[string]bool{}
	for _, budget := range budgets {
		t.Run(budget.name, func(t *testing.T) {
			memory := fixture(t)
			cp := memory.Instance().Cp
			kept := append(copyRequests(cp.CpConfigGen.Get()), budget.requests...)
			nativetest.LeaveOnly(t, &cp.BlockAllocator, kept...)
			before := sharedState(memory)

			err := update(t, memory)

			if err == nil {
				return
			}
			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			requireLeftAsFound[*layout.CpModule](t, before, memory)
			place := buildPlace.FindString(err.Error())
			require.NotEmpty(t, place, "the update stopped at a known place: %v", err)
			stopped[place] = true
		})
	}
	want := map[string]bool{}
	for _, place := range places {
		want[place] = true
	}
	require.Equal(t, want, stopped)
}

// contextTails are the further requests that carry a build into the
// workers' contexts and stop it in each of them.
var contextTails = [][]uintptr{
	{32 * kilobyte},
	{64 * kilobyte},
	{64 * kilobyte, 4 * kilobyte},
	{64 * kilobyte, 8 * kilobyte},
	{64 * kilobyte, 32 * kilobyte},
	{32 * kilobyte, 32 * kilobyte, 4 * kilobyte},
	{32 * kilobyte, 32 * kilobyte, 8 * kilobyte},
}

// requestBudget is the requests the zone serves beyond the copy's.
type requestBudget struct {
	name     string
	requests []uintptr
}

// prefixBudgets returns every prefix of a build's request sequence, then
// the whole sequence with each tail of further requests.
//
// A prefix serves the steps of the build up to the first request it
// lacks, so the prefixes stop the build at each of its steps; the tails
// carry it into the workers' contexts.
func prefixBudgets(requests []uintptr, tails ...[]uintptr) []requestBudget {
	var budgets []requestBudget
	for end := range len(requests) + 1 {
		budgets = append(budgets, requestBudget{
			name:     fmt.Sprintf("first %d of %d build requests", end, len(requests)),
			requests: requests[:end:end],
		})
	}
	for _, tail := range tails {
		budgets = append(budgets, requestBudget{
			name:     fmt.Sprintf("build requests and %v", tail),
			requests: append(slices.Clip(requests), tail...),
		})
	}
	return budgets
}

// counterRequests returns what registering that many counters in a fresh
// registry asks for, in order.
//
// The count stays within one chunk of names: the first name takes the
// chunk and its one-slot directory, and the string index grows on the
// first, third and fifth name.
func counterRequests(count int) []uintptr {
	requests := []uintptr{
		uintptr(layout.CounterNameChunkLen) * unsafe.Sizeof(layout.Counter{}),
		shm.PtrSize,
	}
	growths := []struct {
		names int
		slots uintptr
	}{{1, 8}, {3, 16}, {5, 32}}
	for _, growth := range growths {
		if count >= growth.names {
			requests = append(requests, growth.slots*4)
		}
	}
	return requests
}

// functionRequests returns what building a function of chains of those
// lengths asks the zone for, in order.
func functionRequests(chainLengths ...int) []uintptr {
	requests := []uintptr{unsafe.Sizeof(layout.CpFunction{}) + uintptr(len(chainLengths))*unsafe.Sizeof(layout.CpFunctionChain{})}
	requests = append(requests, counterRequests(6)...)
	for _, length := range chainLengths {
		requests = append(requests, unsafe.Sizeof(layout.CpChain{})+uintptr(length)*unsafe.Sizeof(layout.CpChainModule{}))
		requests = append(requests, counterRequests(2)...)
	}
	return requests
}

// Test_UpdateFunctions_ExhaustedZoneFreesUpdate verifies that an update of
// functions the zone runs out of memory for at any step frees every block
// it took and drops every reference it took.
//
// The update replaces the published function and adds a new one, so a
// failure inside the second finds the first in the copy. On a full
// registry the upsert of a new function fails to grow it, and the
// function it refused goes back too.
func Test_UpdateFunctions_ExhaustedZoneFreesUpdate(t *testing.T) {
	t.Run("registry with room", func(t *testing.T) {
		requests := append(functionRequests(1), functionRequests(1, 1)...)
		budgets := prefixBudgets(requests, contextTails...)
		requireExhaustionLeavesAsFound(t, newPublishedFixture, func(t *testing.T, memory *publishedFixture) error {
			return updateFunctions(t, memory,
				cpconfig.FunctionConfig{Name: "drop", Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 1, "a")}},
				cpconfig.FunctionConfig{Name: "fresh", Chains: []cpconfig.FunctionChainConfig{
					chainOf("first", 1, "b"), chainOf("second", 1, "c"),
				}},
			)
		}, budgets, []string{
			`function "drop": allocate function`,
			`function "drop": register`,
			`function "drop": chain "drop_chain": allocate chain`,
			`function "drop": chain "drop_chain": register`,
			`function "fresh": allocate function`,
			`function "fresh": register`,
			`function "fresh": chain "first": allocate chain`,
			`function "fresh": chain "first": register`,
			`function "fresh": chain "second": allocate chain`,
			`function "fresh": chain "second": register`,
			"worker 0",
			"worker 1",
		})
	})
	t.Run("full registry", func(t *testing.T) {
		requests := functionRequests(1)
		budgets := []requestBudget{
			{"no room for grown slots", requests},
			{"no room for a grown index", append(slices.Clip(requests), 16*shm.PtrSize)},
		}
		requireExhaustionLeavesAsFound(t, newFullFunctionsFixture, func(t *testing.T, memory *publishedFixture) error {
			return updateFunctions(t, memory, cpconfig.FunctionConfig{
				Name:   "ninth",
				Chains: []cpconfig.FunctionChainConfig{chainOf("chain", 1, "a")},
			})
		}, budgets, []string{`upsert function "ninth"`})
	})
}

// newFullFunctionsFixture returns a published fixture whose function
// registry is full: drop and seven functions no pipeline runs fill its
// eight slots.
func newFullFunctionsFixture(t testing.TB) *publishedFixture {
	t.Helper()
	memory := newPublishedFixture(t)
	var functions []cpconfig.FunctionConfig
	for idx := range 7 {
		functions = append(functions, cpconfig.FunctionConfig{
			Name:   fmt.Sprintf("idle%d", idx),
			Chains: []cpconfig.FunctionChainConfig{chainOf("chain", 1, "a")},
		})
	}
	require.NoError(t, updateFunctions(t, memory, functions...))
	requireFull(t, &memory.Instance().Cp.CpConfigGen.Get().FunctionRegistry.Registry)
	return memory
}

// requireFull fails unless a registry holds eight items in its eight
// slots, so one more grows it.
func requireFull(t testing.TB, items *layout.Registry) {
	t.Helper()
	held := 0
	for range registry.Items(items) {
		held++
	}
	require.Equal(t, uint64(8), items.Capacity)
	require.Equal(t, 8, held)
}

// Test_DeleteFunction_InvalidNameBeforeInstance verifies that names the shared
// field cannot represent are refused before touching shared memory.
func Test_DeleteFunction_InvalidNameBeforeInstance(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"overlong name", strings.Repeat("x", len(layout.CpFunction{}.Name))},
		{"embedded NUL", "idle\x00suffix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, cpconfig.DeleteFunction(nil, tc.value), cpconfig.ErrInvalidName)
		})
	}
}

// Test_DeleteFunction_AbsentBeforeAllocation verifies that an absent delete
// reports not found even when the generation pool has no free blocks.
func Test_DeleteFunction_AbsentBeforeAllocation(t *testing.T) {
	memory := newPublishedFixture(t)
	restore := nativetest.LeaveOnly(t, &memory.Instance().Cp.BlockAllocator)
	defer restore()
	before := sharedState(memory)
	err := cpconfig.DeleteFunction(memory.Instance(), "absent", memory.deliver())
	require.ErrorIs(t, err, cpconfig.ErrNotFound)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
}

// Test_DeleteFunction_LiveRefusalPreservesGraph verifies that deleting a
// device-reachable function leaves its graph and packet processing intact.
func Test_DeleteFunction_LiveRefusalPreservesGraph(t *testing.T) {
	memory := newPublishedFixture(t)
	before := sharedState(memory)
	err := cpconfig.DeleteFunction(memory.Instance(), "drop", memory.deliver())
	require.ErrorIs(t, err, cpconfig.ErrMissingFunction)
	requireLeftAsFound[*layout.CpModule](t, before, memory)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 3)), 3)
}

// Test_DeleteFunction_PinnedReplacementDeleteRecreate verifies that pinned
// generations retain their definitions across replacement and deletion.
//
// Later readers see recreation, and releasing pins reclaims their memory.
func Test_DeleteFunction_PinnedReplacementDeleteRecreate(t *testing.T) {
	memory := newPublishedFixture(t)
	original := idleFunction()
	require.NoError(t, updateFunctions(t, memory, original))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "idle", Functions: []string{"idle"}}))
	old, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer old.Release()
	originalSnapshot := old.Functions()
	replacement := cpconfig.FunctionConfig{
		Name:   "idle",
		Chains: []cpconfig.FunctionChainConfig{chainOf("new", 7, "missing")},
	}
	require.NoError(t, updateFunctions(t, memory, replacement))
	middle, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer middle.Release()
	replacementSnapshot := middle.Functions()
	require.NotEqual(t, originalSnapshot, replacementSnapshot)
	require.NoError(t, cpconfig.DeleteFunction(memory.Instance(), "idle", memory.deliver()))
	current, err := memory.Instance().Pin()
	require.NoError(t, err)
	require.Nil(t, registry.LookupFunction(&current.Gen.FunctionRegistry, "idle"))
	current.Release()
	require.Equal(t, originalSnapshot, old.Functions())
	require.Equal(t, replacementSnapshot, middle.Functions())
	require.NoError(t, updateFunctions(t, memory, original))
	current, err = memory.Instance().Pin()
	require.NoError(t, err)
	require.Equal(t, originalSnapshot, current.Functions())
	current.Release()
	free := shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator)
	old.Release()
	middle.Release()
	require.Greater(t, shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator), free)
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 2)), 2)
}

// Test_DeleteFunction_CutKeepsTheRunningContexts verifies that deleting
// a function no device runs takes it out of the published generation as
// it is: no generation is built, the workers' contexts and the counter
// values they hold stay, the function leaves the registry and its memory
// goes back to the zone.
func Test_DeleteFunction_CutKeepsTheRunningContexts(t *testing.T) {
	memory := newIdleFunctionFixture(t)
	published := memory.Instance().Cp.CpConfigGen.Get()
	roots := registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount)
	countAll(memory)
	before := publishedCounterValues(memory)
	free := shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator)

	require.NoError(t, cpconfig.DeleteFunction(memory.Instance(), "idle", memory.deliver()))

	require.Same(t, published, memory.Instance().Cp.CpConfigGen.Get(), "no generation is built")
	require.Equal(t, roots, registry.Slice(published.ConfigGenEctxs.Get(), published.ConfigGenEctxCount), "the workers' contexts")
	require.Equal(t, before, publishedCounterValues(memory), "the counter values")
	require.Nil(t, registry.LookupFunction(&published.FunctionRegistry, "idle"))
	require.Greater(t, shmalloc.FreeSize(&memory.Instance().Cp.BlockAllocator), free, "the function's memory is freed")
	require.Len(t, handlePackets(t, memory, icmpPackets(t, 2)), 2)
}

// idleFunction returns a function no device runs, its one chain running
// a module the generation does not publish.
func idleFunction() cpconfig.FunctionConfig {
	return cpconfig.FunctionConfig{
		Name:   "idle",
		Chains: []cpconfig.FunctionChainConfig{chainOf("spare", 3, "absent")},
	}
}

// newIdleFunctionFixture returns a live topology plus a disconnected entry.
func newIdleFunctionFixture(t testing.TB) *publishedFixture {
	t.Helper()
	memory := newPublishedFixture(t)
	require.NoError(t, updateFunctions(t, memory, idleFunction()))
	return memory
}

// Test_DeleteFunction_ExhaustedZoneFreesCandidate verifies that deleting
// an unreached function takes nothing from the zone, and that exhaustion
// releases the candidate and retains the published graph and its
// references when a reader pins the generation and the delete builds.
//
// The pinned failures cover the generation copy and both workers'
// contexts.
func Test_DeleteFunction_ExhaustedZoneFreesCandidate(t *testing.T) {
	deleteIdle := func(t *testing.T, memory *publishedFixture) error {
		t.Helper()
		instance := memory.Instance()
		pinned, err := instance.Pin()
		require.NoError(t, err)
		defer pinned.Release()
		return cpconfig.DeleteFunction(instance, "idle", memory.deliver())
	}
	t.Run("copy allocation failures", func(t *testing.T) {
		for prefix := range 1 + 2*len(copiedRegistries) {
			t.Run(fmt.Sprintf("first %d copy allocations", prefix), func(t *testing.T) {
				memory := newIdleFunctionFixture(t)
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
		requireExhaustionLeavesAsFound(t, newIdleFunctionFixture, deleteIdle, prefixBudgets(nil, contextTails...), []string{"allocate worker roots", "worker 0", "worker 1"})
	})
	t.Run("unpinned", func(t *testing.T) {
		memory := newIdleFunctionFixture(t)
		instance := memory.Instance()
		published := instance.Cp.CpConfigGen.Get()
		t.Cleanup(nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator))

		require.NoError(t, cpconfig.DeleteFunction(instance, "idle", memory.deliver()))

		require.Same(t, published, instance.Cp.CpConfigGen.Get(), "no generation is built")
		require.Nil(t, registry.LookupFunction(&published.FunctionRegistry, "idle"))
	})
}

// requireStageDrops checks both stages' totals of the published generation,
// given the packets each worker dropped.
func requireStageDrops(t *testing.T, memory *publishedFixture, frameSize int, packets ...uint64) {
	t.Helper()
	generation, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	want := make([][]uint64, 0, len(packets))
	for _, count := range packets {
		want = append(want, []uint64{count, count * uint64(frameSize)})
	}
	for _, kind := range []string{"function", "pipeline"} {
		groups, err := generation.CountersByTags([]zone.CounterTag{
			{Key: "pipeline", Value: "drop"}, {Key: "kind", Value: kind},
		}, []string{"drop"})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		require.Len(t, groups[0].Counters, 1)
		require.Equal(t, want, groups[0].Counters[0].Values, kind)
	}
}

// Test_UpdateFunctions_RetainsStageDrops verifies that each worker keeps
// packet and byte totals across module removal, local drops and re-addition.
func Test_UpdateFunctions_RetainsStageDrops(t *testing.T) {
	memory := newPublishedFixture(t)
	frames := icmpPackets(t, 3)
	require.Len(t, handlePackets(t, memory, frames), 3)
	requireStageDrops(t, memory, len(frames[0]), 3, 0)
	for idx, chains := range [][]cpconfig.FunctionChainConfig{
		{chainOf("drop_chain", 1, "b")},
		{chainOf("drop_chain", 0, "b")},
		{chainOf("drop_chain", 1, "a")},
	} {
		require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{Name: "drop", Chains: chains}))
		require.Len(t, handlePackets(t, memory, frames), 3)
		requireStageDrops(t, memory, len(frames[0]), uint64(idx+2)*3, 0)
	}
}

// Test_UpdateFunctions_ReorderedModules verifies that the new first
// module contributes only traffic received after the reorder.
func Test_UpdateFunctions_ReorderedModules(t *testing.T) {
	memory := newPublishedFixture(t)
	frames := icmpPackets(t, 3)
	var packets uint64
	check := func() {
		t.Helper()
		for _, kind := range []string{"function", "pipeline"} {
			tags := []zone.CounterTag{{Key: "pipeline", Value: "drop"}, {Key: "kind", Value: kind}}
			require.Equal(t, packets, counterTotal(t, memory, "input", tags...), kind)
			require.Zero(t, counterTotal(t, memory, "output", tags...), kind)
		}
	}
	for _, modules := range [][]string{{"a", "b"}, {"b", "a"}, {"a", "b"}, {"b"}, {"a"}} {
		require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
			Name: "drop", Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 1, modules...)},
		}))
		check()
		require.Len(t, handlePackets(t, memory, frames), len(frames))
		packets += uint64(len(frames))
		check()
	}
}

// Test_UpdateFunctions_StageHandoff verifies that publication freezes each
// worker's subtotal until that worker's own switch, which adds its late old
// rounds exactly once, and that the replaced generation's counters are
// refused from the publication on.
//
// The new chain still runs the module the late rounds count into, so a
// subtotal that is not frozen follows them.
func Test_UpdateFunctions_StageHandoff(t *testing.T) {
	memory := newPublishedFixture(t)
	instance := memory.Instance()
	frames := icmpPackets(t, 3)
	receive := func(worker, count int) error {
		_, err := memory.Round(worker, 0, frames[:count]...)
		return err
	}
	require.NoError(t, receive(0, 3))
	require.NoError(t, receive(1, 1))
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name: "drop", Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 1, "b")},
	}))
	old, err := instance.Pin()
	require.NoError(t, err)
	defer old.Release()

	// Each worker switches in its own next round.
	instance.Dp.ExternalWorkerRounds = false
	t.Cleanup(func() { instance.Dp.ExternalWorkerRounds = true })
	var publication errgroup.Group
	done := make(chan struct{})
	publication.Go(func() error {
		defer close(done)
		return cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
			Name: "drop", Chains: []cpconfig.FunctionChainConfig{chainOf("drop_chain", 1, "a", "b")},
		}}, cpconfig.WithInstallCheck(func() error {
			// The generation is prepared and not yet published.
			return receive(0, 2)
		}))
	})
	// A failed assertion can leave the publisher waiting for a worker.
	defer func() {
		if t.Failed() {
			memory.Abandon()
		}
	}()
	proposal := awaitProposal(t, memory, done, &publication)
	require.NoError(t, memory.Deliver(instance.Dp, proposal))
	// The publisher proposes the generation again once it is published.
	require.Same(t, proposal, awaitProposal(t, memory, done, &publication))
	require.Same(t, proposal, instance.Cp.CpConfigGen.Load())

	_, err = old.CountersByTags(nil, []string{"drop"})
	require.ErrorIs(t, err, zone.ErrGenerationSuperseded)
	requireStageDrops(t, memory, len(frames[0]), 5, 1)
	require.NoError(t, receive(0, 1))
	require.NoError(t, receive(1, 2))
	requireStageDrops(t, memory, len(frames[0]), 5, 1)

	require.NoError(t, memory.Reassign())
	require.NoError(t, receive(0, 2))
	requireStageDrops(t, memory, len(frames[0]), 8, 1)
	require.NoError(t, receive(1, 3))
	requireStageDrops(t, memory, len(frames[0]), 8, 6)

	require.NoError(t, memory.Deliver(instance.Dp, proposal))
	require.NoError(t, publication.Wait())
	requireStageDrops(t, memory, len(frames[0]), 8, 6)
}
