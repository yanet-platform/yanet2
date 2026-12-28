package builtin_test

import (
	"math"
	"sync/atomic"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_Inspect_Inspect_ReportsDevicesWithPipelines verifies that device
// indices and weighted input/output pipelines follow registry order.
func Test_Inspect_Inspect_ReportsDevicesWithPipelines(t *testing.T) {
	dataplane := newInspectDataplane(t)
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "plain", uint64(4*datasize.MB))
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}}, deliver))
	var devicesToPublish []*layout.CpDevice
	for _, config := range []cpconfig.DeviceConfig{
		{Name: "d0"},
		{
			Name:   "extra",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 3}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
		},
	} {
		device, err := cpconfig.NewPlainDevice(owner, config)
		require.NoError(t, err)
		devicesToPublish = append(devicesToPublish, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(instance, devicesToPublish, deliver))
	client := ynfb.NewInspectServiceClient(topologyClient(t, dataplane))

	response, err := client.Inspect(t.Context(), ynfb.NewInspectRequest())
	require.NoError(t, err)

	want := []*ynfb.DeviceInfoT{
		{
			Type:            "plain",
			Name:            "d0",
			Index:           0,
			InputPipelines:  []*commonfb.DevicePipelineT{},
			OutputPipelines: []*commonfb.DevicePipelineT{},
		},
		{
			Type:            "plain",
			Name:            "extra",
			Index:           1,
			InputPipelines:  []*commonfb.DevicePipelineT{{Name: "in", Weight: 3}},
			OutputPipelines: []*commonfb.DevicePipelineT{{Name: "out", Weight: 1}},
		},
	}
	require.Equal(t, want, response.InstanceInfo(nil).UnPack().Devices)
}

// newInspectDataplane returns one plain device with blackhole loaded.
func newInspectDataplane(t *testing.T) *nativetest.Dataplane {
	t.Helper()
	return nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"d0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"blackhole"},
	})
}

// Test_Inspect_EmptyReleasesPin verifies that an empty inspection reports zone
// metadata and allocator classes, and leaves no generation reference behind.
func Test_Inspect_EmptyReleasesPin(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	client := ynfb.NewInspectServiceClient(topologyClient(t, dataplane))
	response, err := requireReadReleasesPin(t, dataplane, func() (*ynfb.InspectResponse, error) {
		return client.Inspect(t.Context(), ynfb.NewInspectRequest())
	})
	require.NoError(t, err)
	info := response.InstanceInfo(nil).UnPack()
	require.Zero(t, info.InstanceIdx)
	require.Zero(t, info.NumaIdx)
	require.Len(t, info.DpModules, 1)
	require.Equal(t, "blackhole", info.DpModules[0].Name)
	require.Empty(t, info.CpConfigs)
	require.Empty(t, info.Functions)
	require.Empty(t, info.Pipelines)
	require.Empty(t, info.Devices)
	require.Empty(t, info.Agents)
	require.NotEmpty(t, info.CpMemory.MemoryTree)
	require.Equal(t, uint32(math.MaxUint32), info.CpMemory.MemoryTree[0].ParentIdx)
	require.Equal(t, info.CpAllocator.FreeBytes, info.CpMemory.FreeBytes)
	requireAllocatorInfo(t, dataplane.Instance().CPAllocatorStats(), info.CpAllocator)
}

// Test_Inspect_ConfigurationAndMemory verifies that published values and memory
// counters reach the response, which remains owned after another publication.
func Test_Inspect_ConfigurationAndMemory(t *testing.T) {
	dataplane := newInspectDataplane(t)
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, deliver))
	owner, err := agent.Attach(instance, "inspect", uint64(4*datasize.MB))
	require.NoError(t, err)
	require.NotZero(t, owner.Agent.Gen)
	block := shmalloc.ContextAlloc(&owner.Agent.MemoryContext, 37)
	require.NotNil(t, block)
	shmalloc.ContextFree(&owner.Agent.MemoryContext, block, 37)
	module, err := cpconfig.NewBlackhole(owner, "drop")
	require.NoError(t, err)
	module.Gen = 1<<54 + 7
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))
	functions := []cpconfig.FunctionConfig{{
		Name: "function",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 3, Chain: cpconfig.ChainConfig{
			Name: "chain", Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "drop"}},
		}}},
	}}
	require.NoError(t, cpconfig.UpdateFunctions(instance, functions, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "pipeline", Functions: []string{"function"}}}, deliver))
	client := ynfb.NewInspectServiceClient(topologyClient(t, dataplane))
	response, err := requireReadReleasesPin(t, dataplane, func() (*ynfb.InspectResponse, error) {
		return client.Inspect(t.Context(), ynfb.NewInspectRequest())
	})
	require.NoError(t, err)
	info := response.InstanceInfo(nil).UnPack()
	require.Len(t, info.CpConfigs, 1)
	require.Equal(t, &ynfb.CPConfigInfoT{Type: "blackhole", Name: "drop", Generation: module.Gen}, info.CpConfigs[0])
	require.Len(t, info.Functions, 1)
	expectedFunction := &ynfb.FunctionInfoT{Name: "function", Chains: []*ynfb.FunctionChainInfoT{{
		Name: "chain", Weight: 3, Modules: []*commonfb.ModuleIdT{{Type: "blackhole", Name: "drop"}},
	}}}
	require.Equal(t, expectedFunction, info.Functions[0])
	require.Len(t, info.Pipelines, 1)
	require.Equal(t, &ynfb.PipelineInfoT{Name: "pipeline", Functions: []string{"function"}}, info.Pipelines[0])
	require.Len(t, info.Agents, 1)
	require.Equal(t, "inspect", info.Agents[0].Name)
	require.Len(t, info.Agents[0].Instances, 1)
	attachment := info.Agents[0].Instances[0]
	require.Equal(t, uint32(owner.Agent.Pid), attachment.Pid)
	require.Equal(t, owner.Agent.MemoryLimit, attachment.MemoryLimit)
	require.Equal(t, owner.Agent.Gen, attachment.Generation)
	require.Equal(t, attachment.Allocator.FreeBytes, attachment.FreeBytes)
	requireAllocatorInfo(t, instance.AgentMemory()[0].Instances[0].Allocator, attachment.Allocator)
	root := attachment.MemoryTree[0]
	require.NotZero(t, root.BfreeCount)
	require.NotZero(t, root.BfreeSize)
	require.Equal(t, "inspect", root.Name)
	require.Equal(t, uint32(math.MaxUint32), root.ParentIdx)
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BallocCount), root.BallocCount)
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BfreeCount), root.BfreeCount)
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BallocSize), root.BallocSize)
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BfreeSize), root.BfreeSize)
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "pipeline"}}, deliver))
	require.Equal(t, info, response.InstanceInfo(nil).UnPack())
}

// Test_Inspect_PinRefusalIsInternal verifies that an invalid generation is
// refused without acquiring a reference or leaving the generation lock held.
func Test_Inspect_PinRefusalIsInternal(t *testing.T) {
	dataplane := newInspectDataplane(t)
	instance := dataplane.Instance()
	original := instance.Cp.CpConfigGen.Get()
	other := nativetest.NewDataplane(t, nativetest.Config{})
	outside := other.Instance().Cp.CpConfigGen.Get()
	references := atomic.LoadUint64(&outside.Refcnt)
	instance.Cp.CpConfigGen.Set(outside)
	defer instance.Cp.CpConfigGen.Set(original)
	client := ynfb.NewInspectServiceClient(topologyClient(t, dataplane))
	for range 2 {
		response, err := client.Inspect(t.Context(), ynfb.NewInspectRequest())
		require.Nil(t, response)
		require.Equal(t, codes.Internal, status.Code(err))
		require.Equal(t, references, atomic.LoadUint64(&outside.Refcnt))
	}
	instance.Cp.CpConfigGen.Set(original)
	_, err := client.Inspect(t.Context(), ynfb.NewInspectRequest())
	require.NoError(t, err)
}

// requireAllocatorInfo checks every field crossing the wire.
func requireAllocatorInfo(t *testing.T, expected zone.AllocatorStats, actual *ynfb.AllocatorInfoT) {
	t.Helper()
	require.Equal(t, expected.FreeBytes, actual.FreeBytes)
	require.Equal(t, expected.LargestFreeBlockBytes, actual.LargestFreeBlockBytes)
	require.Len(t, actual.Pools, len(expected.Pools))
	for idx, pool := range expected.Pools {
		require.Equal(t, pool.BlockSizeBytes, actual.Pools[idx].BlockSizeBytes)
		require.Equal(t, pool.FreeBlocks, actual.Pools[idx].FreeBlocks)
	}
}
