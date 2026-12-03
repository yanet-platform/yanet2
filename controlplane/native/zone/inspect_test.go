//go:build linux && (amd64 || arm64)

package zone_test

import (
	"fmt"
	"sync/atomic"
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

// publishPlainDevice publishes a plain device of the name whose input
// runs the pipelines drop at weight 2 and dummy at weight 3, and whose
// output runs none.
func publishPlainDevice(t *testing.T, memory *published, name string) *layout.CpDevice {
	t.Helper()
	device, err := cpconfig.NewPlainDevice(memory.Owner, cpconfig.DeviceConfig{
		Name:  name,
		Input: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: 2}, {Name: "dummy", Weight: 3}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(memory.Instance, []*layout.CpDevice{device}, memory.Deliver()))
	return device
}

// publishedDevices returns the devices the pinned generation publishes.
func publishedDevices(t *testing.T, instance *zone.Instance) []zone.Device {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.Devices()
}

// Test_Generation_Devices_ReportsPublishedInRegistryOrder verifies that
// the published devices are reported in registry order with their type,
// slot and weighted pipelines.
func Test_Generation_Devices_ReportsPublishedInRegistryOrder(t *testing.T) {
	memory := newPublished(t)
	publishPlainDevice(t, memory, "virt")

	devices := publishedDevices(t, memory.Instance)

	require.Equal(t, []zone.Device{
		{
			Type:   "plain",
			Name:   "port0",
			Index:  0,
			Input:  []zone.DevicePipeline{{Name: "drop", Weight: 1}},
			Output: []zone.DevicePipeline{{Name: "dummy", Weight: 1}},
		},
		{
			Type:   "plain",
			Name:   "virt",
			Index:  1,
			Input:  []zone.DevicePipeline{{Name: "drop", Weight: 2}, {Name: "dummy", Weight: 3}},
			Output: []zone.DevicePipeline{},
		},
	}, devices)
}

// Test_Generation_Devices_SkipsDeleted verifies that a device deleted
// after its publication is not reported by a later generation, while the
// device past its freed slot keeps its slot.
func Test_Generation_Devices_SkipsDeleted(t *testing.T) {
	memory := newPublished(t)
	publishPlainDevice(t, memory, "gone")
	publishPlainDevice(t, memory, "last")
	require.NoError(t, cpconfig.DeleteDevice(memory.Instance, "gone", memory.Deliver()))

	devices := publishedDevices(t, memory.Instance)

	require.Len(t, devices, 2)
	require.Equal(t, "port0", devices[0].Name)
	require.Equal(t, "last", devices[1].Name)
	require.Equal(t, uint64(2), devices[1].Index)
}

// Test_Generation_Devices_ReleasedGenerationReportsNothing verifies that
// a released pin no longer reads the devices of the generation it held.
func Test_Generation_Devices_ReleasedGenerationReportsNothing(t *testing.T) {
	memory := newPublished(t)
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)

	generation.Release()

	require.Empty(t, generation.Devices())
}

// snapshotPair names the two configurations of a kind a snapshot reads,
// so a read mixing two generations cannot look whole.
var snapshotPair = []string{"snapshot", "snapshot-peer"}

// The weights the snapshot configurations are published at first and
// after their replacement.
const (
	snapshotOldWeight = 17
	snapshotNewWeight = 29
)

// publishSnapshotDevices publishes the plain devices of the snapshot pair,
// each taking input through the pipeline drop at the weight, and returns
// them.
func publishSnapshotDevices(t *testing.T, memory *published, weight uint64) []*layout.CpDevice {
	t.Helper()
	var devices []*layout.CpDevice
	for _, name := range snapshotPair {
		device, err := cpconfig.NewPlainDevice(memory.Owner, cpconfig.DeviceConfig{
			Name:  name,
			Input: []cpconfig.DevicePipelineConfig{{Name: "drop", Weight: weight}},
		})
		require.NoError(t, err)
		devices = append(devices, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(memory.Instance, devices, memory.Deliver()))
	return devices
}

// publishSnapshotFunctions publishes the functions of the snapshot pair,
// each of one chain running blackhole first at the weight.
func publishSnapshotFunctions(t *testing.T, memory *published, weight uint64) {
	t.Helper()
	var functions []cpconfig.FunctionConfig
	for _, name := range snapshotPair {
		functions = append(functions, cpconfig.FunctionConfig{
			Name:   name,
			Chains: []cpconfig.FunctionChainConfig{blackholeChain("snapshot-chain", weight, "first")},
		})
	}
	require.NoError(t, cpconfig.UpdateFunctions(memory.Instance, functions, memory.Deliver()))
}

// publishSnapshotPipelines publishes the pipelines of the snapshot pair,
// each running the function.
func publishSnapshotPipelines(t *testing.T, memory *published, function string) {
	t.Helper()
	var pipelines []cpconfig.PipelineConfig
	for _, name := range snapshotPair {
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: name, Functions: []string{function}})
	}
	require.NoError(t, cpconfig.UpdatePipelines(memory.Instance, pipelines, memory.Deliver()))
}

// Test_Generation_PinnedReadKeepsReplacedConfigurations verifies that a
// read of a pinned generation reports the snapshot pair as that
// generation published it, whole, after a publication replaced both, and
// that a read pinning the generation published since reports the
// replacements.
//
// The publication goes on while the pin is held. Every case replaces the
// snapshot devices along, so the retired generation shows it stays only
// through the pin: a replaced device is refused to free until the pin is
// released.
func Test_Generation_PinnedReadKeepsReplacedConfigurations(t *testing.T) {
	cases := []struct {
		name string
		// publish publishes the pair and the snapshot devices, replaced
		// when asked, and returns the devices it built.
		publish func(t *testing.T, memory *published, replaced bool) []*layout.CpDevice
		// read describes the pair a generation publishes.
		read func(t *testing.T, generation *zone.Generation) []string
		old  []string
		new  []string
	}{
		{
			name: "devices",
			publish: func(t *testing.T, memory *published, replaced bool) []*layout.CpDevice {
				if replaced {
					return publishSnapshotDevices(t, memory, snapshotNewWeight)
				}
				return publishSnapshotDevices(t, memory, snapshotOldWeight)
			},
			read: func(t *testing.T, generation *zone.Generation) []string {
				var pair []string
				for _, device := range generation.Devices() {
					if device.Name == snapshotPair[0] || device.Name == snapshotPair[1] {
						require.Len(t, device.Input, 1)
						require.Empty(t, device.Output)
						pair = append(pair, fmt.Sprintf("%s:%s@%d", device.Name, device.Input[0].Name, device.Input[0].Weight))
					}
				}
				return pair
			},
			old: []string{"snapshot:drop@17", "snapshot-peer:drop@17"},
			new: []string{"snapshot:drop@29", "snapshot-peer:drop@29"},
		},
		{
			name: "functions",
			publish: func(t *testing.T, memory *published, replaced bool) []*layout.CpDevice {
				if replaced {
					publishSnapshotFunctions(t, memory, snapshotNewWeight)
					return publishSnapshotDevices(t, memory, snapshotNewWeight)
				}
				publishSnapshotFunctions(t, memory, snapshotOldWeight)
				return publishSnapshotDevices(t, memory, snapshotOldWeight)
			},
			read: func(t *testing.T, generation *zone.Generation) []string {
				var pair []string
				for _, function := range generation.Functions() {
					if function.Name == snapshotPair[0] || function.Name == snapshotPair[1] {
						require.Len(t, function.Chains, 1)
						chain := function.Chains[0]
						pair = append(pair, fmt.Sprintf("%s:%s@%d", function.Name, chain.Name, chain.Weight))
					}
				}
				return pair
			},
			old: []string{"snapshot:snapshot-chain@17", "snapshot-peer:snapshot-chain@17"},
			new: []string{"snapshot:snapshot-chain@29", "snapshot-peer:snapshot-chain@29"},
		},
		{
			name: "pipelines",
			publish: func(t *testing.T, memory *published, replaced bool) []*layout.CpDevice {
				publishSnapshotFunctions(t, memory, snapshotOldWeight)
				if replaced {
					publishSnapshotPipelines(t, memory, snapshotPair[1])
					return publishSnapshotDevices(t, memory, snapshotNewWeight)
				}
				publishSnapshotPipelines(t, memory, snapshotPair[0])
				return publishSnapshotDevices(t, memory, snapshotOldWeight)
			},
			read: func(t *testing.T, generation *zone.Generation) []string {
				var pair []string
				for _, pipeline := range generation.Pipelines() {
					if pipeline.Name == snapshotPair[0] || pipeline.Name == snapshotPair[1] {
						require.Len(t, pipeline.Functions, 1)
						pair = append(pair, pipeline.Name+":"+pipeline.Functions[0])
					}
				}
				return pair
			},
			old: []string{"snapshot:snapshot", "snapshot-peer:snapshot"},
			new: []string{"snapshot:snapshot-peer", "snapshot-peer:snapshot-peer"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newPublished(t)
			replaced := tc.publish(t, memory, false)
			require.Len(t, replaced, len(snapshotPair))
			pinned, err := memory.Instance.Pin()
			require.NoError(t, err)

			tc.publish(t, memory, true)

			require.NotSame(t, pinned.Gen, memory.Instance.Cp.CpConfigGen.Get(), "the pinned generation is retired")
			require.Equal(t, uint64(1), atomic.LoadUint64(&pinned.Gen.Refcnt), "the pin holds the last reference")
			for _, device := range replaced {
				require.ErrorIs(t, cpconfig.FreePlainDevice(device), cpconfig.ErrStillReferenced, "the pin holds the retired generation")
			}
			require.Equal(t, tc.old, tc.read(t, pinned), "the pinned read")
			pinned.Release()
			current, err := memory.Instance.Pin()
			require.NoError(t, err)
			defer current.Release()
			require.Equal(t, tc.new, tc.read(t, current), "the read of the current generation")
			for _, device := range replaced {
				require.NoError(t, cpconfig.FreePlainDevice(device), "the release drops the retired generation")
			}
		})
	}
}

// publishedPipelines copies the current pipeline registry under a pin.
func publishedPipelines(t *testing.T, instance *zone.Instance) []zone.Pipeline {
	t.Helper()
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.Pipelines()
}

// Test_Generation_Pipelines_RegistryOrderAndIdleEntries verifies that listing
// preserves registry and function order, including disconnected references.
//
// Deleted slots disappear and show their reused positions after recreation.
func Test_Generation_Pipelines_RegistryOrderAndIdleEntries(t *testing.T) {
	memory := newPublished(t)
	require.NoError(t, cpconfig.UpdatePipelines(memory.Instance, []cpconfig.PipelineConfig{
		{Name: "idle", Functions: []string{"missing", "drop"}},
		{Name: "gone"},
		{Name: "last", Functions: []string{"drop", "drop"}},
	}, memory.Deliver()))
	require.Equal(t, []zone.Pipeline{
		{Name: "drop", Functions: []string{"drop"}},
		{Name: "dummy", Functions: []string{}},
		{Name: "idle", Functions: []string{"missing", "drop"}},
		{Name: "gone", Functions: []string{}},
		{Name: "last", Functions: []string{"drop", "drop"}},
	}, publishedPipelines(t, memory.Instance))
	require.NoError(t, cpconfig.DeletePipeline(memory.Instance, "gone", memory.Deliver()))
	require.Equal(t, []zone.Pipeline{
		{Name: "drop", Functions: []string{"drop"}},
		{Name: "dummy", Functions: []string{}},
		{Name: "idle", Functions: []string{"missing", "drop"}},
		{Name: "last", Functions: []string{"drop", "drop"}},
	}, publishedPipelines(t, memory.Instance))
	require.NoError(t, cpconfig.UpdatePipelines(memory.Instance, []cpconfig.PipelineConfig{
		{Name: "recreated", Functions: []string{"other"}},
	}, memory.Deliver()))
	require.Equal(t, []zone.Pipeline{
		{Name: "drop", Functions: []string{"drop"}},
		{Name: "dummy", Functions: []string{}},
		{Name: "idle", Functions: []string{"missing", "drop"}},
		{Name: "recreated", Functions: []string{"other"}},
		{Name: "last", Functions: []string{"drop", "drop"}},
	}, publishedPipelines(t, memory.Instance))
}

// Test_Generation_Pipelines_CopySurvivesRelease verifies that copied names
// and function lists stay independent after replacement, deletion and release.
func Test_Generation_Pipelines_CopySurvivesRelease(t *testing.T) {
	memory := newPublished(t)
	require.NoError(t, cpconfig.UpdatePipelines(memory.Instance, []cpconfig.PipelineConfig{
		{Name: "idle", Functions: []string{"old", "drop"}},
	}, memory.Deliver()))
	generation, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	copied := generation.Pipelines()
	require.NoError(t, cpconfig.UpdatePipelines(memory.Instance, []cpconfig.PipelineConfig{
		{Name: "idle", Functions: []string{"new"}},
	}, memory.Deliver()))
	require.NoError(t, cpconfig.DeletePipeline(memory.Instance, "idle", memory.Deliver()))
	require.Equal(t, copied, generation.Pipelines())
	generation.Release()
	require.Nil(t, generation.Pipelines())
	require.Equal(t, []zone.Pipeline{
		{Name: "drop", Functions: []string{"drop"}},
		{Name: "dummy", Functions: []string{}},
		{Name: "idle", Functions: []string{"old", "drop"}},
	}, copied)
	copied[0].Functions[0] = "caller-change"
	require.Equal(t, "drop", publishedPipelines(t, memory.Instance)[0].Functions[0])
}

// Test_Generation_Pipelines_EmptyRegistry verifies that empty and absent
// generations enumerate no pipelines.
func Test_Generation_Pipelines_EmptyRegistry(t *testing.T) {
	memory := newGenerationDataplane(t)
	require.Empty(t, publishedPipelines(t, memory.Instance()))
	generation := &zone.Generation{}
	require.Nil(t, generation.Pipelines())
}
