//go:build linux && (amd64 || arm64)

package zone_test

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Generation_ModulesRegistryItemOpensModule verifies that a module's
// registry item sits at its very start, so the item a registry holds is
// the module itself.
func Test_Generation_ModulesRegistryItemOpensModule(t *testing.T) {
	require.Zero(t, unsafe.Offsetof(layout.CpModule{}.Entity))
	require.Zero(t, unsafe.Offsetof(layout.CpEntity{}.ConfigItem))
}

// publishedObjects returns the objects the pinned generation publishes and
// the capacity of its object registry.
func publishedObjects(t *testing.T, instance *zone.Instance) ([]zone.Object, uint64) {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.Objects(), generation.Gen.ObjectRegistry.EntityRegistry.Registry.Capacity
}

// Test_Generation_Objects_ReportsPublishedInRegistryOrder verifies that
// the published objects are reported in registry order with their owner,
// and that the registry's free slots report nothing.
func Test_Generation_Objects_ReportsPublishedInRegistryOrder(t *testing.T) {
	memory := newPublished(t)
	publishRing(t, memory, "first")
	publishRing(t, memory, "second")

	objects, capacity := publishedObjects(t, memory.Instance)

	require.Greater(t, capacity, uint64(len(objects)), "the registry has free slots")
	require.Equal(t, []zone.Object{
		{Type: "ring", Name: "first", Agent: "native-demo"},
		{Type: "ring", Name: "second", Agent: "native-demo"},
	}, objects)
}

// Test_Generation_Objects_SkipsDeleted verifies that an object deleted
// after its publication is not reported by a later generation, while the
// objects around its freed slot are.
func Test_Generation_Objects_SkipsDeleted(t *testing.T) {
	memory := newPublished(t)
	for _, name := range []string{"first", "gone", "last"} {
		publishRing(t, memory, name)
	}
	require.NoError(t, cpconfig.DeleteObject(memory.Instance, "ring", "gone", memory.Deliver()))

	objects, _ := publishedObjects(t, memory.Instance)

	require.Equal(t, []zone.Object{
		{Type: "ring", Name: "first", Agent: "native-demo"},
		{Type: "ring", Name: "last", Agent: "native-demo"},
	}, objects)
}

// Test_Generation_Objects_NamesSupersededOwner verifies that an object
// still published by an agent attached again under its name reports that
// name as its owner.
func Test_Generation_Objects_NamesSupersededOwner(t *testing.T) {
	memory := newPublished(t)
	publishRing(t, memory, "first")
	_, err := agent.Attach(memory.Instance, "native-demo", uint64(agentLimit))
	require.NoError(t, err)
	require.Equal(t, 1, superseded(t, memory.Instance, "native-demo"))

	objects, _ := publishedObjects(t, memory.Instance)

	require.Equal(t, []zone.Object{{Type: "ring", Name: "first", Agent: "native-demo"}}, objects)
}

// Test_Generation_Objects_ReleasedGenerationReportsNothing verifies that
// a released pin no longer reads the objects of the generation it held.
func Test_Generation_Objects_ReleasedGenerationReportsNothing(t *testing.T) {
	memory := newPublished(t)
	publishRing(t, memory, "first")
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)

	generation.Release()

	require.Empty(t, generation.Objects())
}

// Test_Instance_DataplaneObjects_ReportsLoadedTypes verifies that the
// object types the dataplane loaded are reported, and none for a
// dataplane that loaded none.
func Test_Instance_DataplaneObjects_ReportsLoadedTypes(t *testing.T) {
	cases := []struct {
		name     string
		instance func(t *testing.T) *zone.Instance
		want     []zone.DataplaneObject
	}{
		{"loaded ring type", func(t *testing.T) *zone.Instance {
			return newPublished(t).Instance
		}, []zone.DataplaneObject{{Name: "ring"}}},
		{"no loaded types", func(t *testing.T) *zone.Instance {
			return newGenerationDataplane(t).Instance()
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.instance(t).DataplaneObjects())
		})
	}
}

// publishedFunctions returns the functions the pinned generation
// publishes and the capacity of its function registry.
func publishedFunctions(t *testing.T, instance *zone.Instance) ([]zone.Function, uint64) {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.Functions(), generation.Gen.FunctionRegistry.Registry.Capacity
}

// blackholeChain returns a chain of that name and weight running the
// blackhole configurations of the names, in order.
func blackholeChain(name string, weight uint64, modules ...string) cpconfig.FunctionChainConfig {
	chain := cpconfig.FunctionChainConfig{Weight: weight, Chain: cpconfig.ChainConfig{Name: name}}
	for _, module := range modules {
		chain.Chain.Modules = append(chain.Chain.Modules, cpconfig.ChainModuleConfig{Type: "blackhole", Name: module})
	}
	return chain
}

// Test_Generation_Functions_ReportsPublishedInRegistryOrder verifies that
// the published functions are reported in registry order with their
// chains, weights and chain modules in order, and that the registry's
// free slots report nothing.
func Test_Generation_Functions_ReportsPublishedInRegistryOrder(t *testing.T) {
	memory := newPublished(t)
	require.NoError(t, cpconfig.UpdateFunctions(memory.Instance, []cpconfig.FunctionConfig{{
		Name: "spread",
		Chains: []cpconfig.FunctionChainConfig{
			blackholeChain("a", 3, "second", "first"),
			blackholeChain("b", 7, "first"),
			blackholeChain("idle", 0),
		},
	}}, memory.Deliver()))

	functions, capacity := publishedFunctions(t, memory.Instance)

	require.Greater(t, capacity, uint64(len(functions)), "the registry has free slots")
	require.Equal(t, []zone.Function{
		{Name: "drop", Chains: []zone.FunctionChain{{
			Name:    "drop_chain",
			Weight:  1,
			Modules: []zone.ChainModule{{Type: "blackhole", Name: "first"}},
		}}},
		{Name: "spread", Chains: []zone.FunctionChain{
			{Name: "a", Weight: 3, Modules: []zone.ChainModule{
				{Type: "blackhole", Name: "second"},
				{Type: "blackhole", Name: "first"},
			}},
			{Name: "b", Weight: 7, Modules: []zone.ChainModule{{Type: "blackhole", Name: "first"}}},
			{Name: "idle", Weight: 0, Modules: []zone.ChainModule{}},
		}},
	}, functions)
}

// Test_Generation_Functions_ReportsDormant verifies that a function no
// pipeline runs, so no device reaches, is reported with the module its
// chain runs, which the device-reached module positions miss.
func Test_Generation_Functions_ReportsDormant(t *testing.T) {
	memory := newPublished(t)
	require.NoError(t, cpconfig.UpdateFunctions(memory.Instance, []cpconfig.FunctionConfig{{
		Name:   "dormant",
		Chains: []cpconfig.FunctionChainConfig{blackholeChain("spare", 1, "second")},
	}}, memory.Deliver()))
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()

	functions := generation.Functions()

	require.Contains(t, functions, zone.Function{Name: "dormant", Chains: []zone.FunctionChain{{
		Name:    "spare",
		Weight:  1,
		Modules: []zone.ChainModule{{Type: "blackhole", Name: "second"}},
	}}})
	for position := range generation.ModulePositions("blackhole") {
		require.NotEqual(t, "second", position.ModuleName, "no device reaches the dormant function")
	}
}

// Test_Generation_Functions_ReportsReplacement verifies that a function
// published again under its name is reported with its new chains only.
func Test_Generation_Functions_ReportsReplacement(t *testing.T) {
	memory := newPublished(t)
	require.NoError(t, cpconfig.UpdateFunctions(memory.Instance, []cpconfig.FunctionConfig{
		{Name: "drop", Chains: []cpconfig.FunctionChainConfig{blackholeChain("fresh", 5, "second")}},
		{Name: "last", Chains: []cpconfig.FunctionChainConfig{blackholeChain("tail", 1, "first")}},
	}, memory.Deliver()))

	functions, _ := publishedFunctions(t, memory.Instance)

	require.Equal(t, []zone.Function{
		{Name: "drop", Chains: []zone.FunctionChain{{
			Name:    "fresh",
			Weight:  5,
			Modules: []zone.ChainModule{{Type: "blackhole", Name: "second"}},
		}}},
		{Name: "last", Chains: []zone.FunctionChain{{
			Name:    "tail",
			Weight:  1,
			Modules: []zone.ChainModule{{Type: "blackhole", Name: "first"}},
		}}},
	}, functions)
}

// Test_Generation_Functions_ReleasedGenerationReportsNothing verifies
// that a released pin no longer reads the functions of the generation it
// held.
func Test_Generation_Functions_ReleasedGenerationReportsNothing(t *testing.T) {
	memory := newPublished(t)
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)

	generation.Release()

	require.Nil(t, generation.Functions())
}
