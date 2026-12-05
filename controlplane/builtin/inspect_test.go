package builtin_test

import (
	"math"
	"sync/atomic"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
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
	service := builtin.NewInspect(instance)

	response, err := service.Inspect(t.Context(), &ynpb.InspectRequest{})
	require.NoError(t, err)

	want := []*ynpb.DeviceInfo{
		{
			Type:            "plain",
			Name:            "d0",
			Index:           0,
			InputPipelines:  []*ynpb.DevicePipelineInfo{},
			OutputPipelines: []*ynpb.DevicePipelineInfo{},
		},
		{
			Type:            "plain",
			Name:            "extra",
			Index:           1,
			InputPipelines:  []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 3}},
			OutputPipelines: []*ynpb.DevicePipelineInfo{{Name: "out", Weight: 1}},
		},
	}
	devices := response.GetInstanceInfo().GetDevices()
	require.Len(t, devices, len(want))
	for idx := range want {
		require.True(t, proto.Equal(want[idx], devices[idx]), "device %d: %v", idx, devices[idx])
	}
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
	service := builtin.NewInspect(dataplane.Instance())
	response, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.InspectResponse, error) {
		return service.Inspect(t.Context(), &ynpb.InspectRequest{})
	})
	require.NoError(t, err)
	info := response.GetInstanceInfo()
	require.Zero(t, info.GetInstanceIdx())
	require.Zero(t, info.GetNumaIdx())
	require.Len(t, info.GetDpModules(), 1)
	require.Equal(t, "blackhole", info.GetDpModules()[0].GetName())
	require.Empty(t, info.GetCpConfigs())
	require.Empty(t, info.GetFunctions())
	require.Empty(t, info.GetPipelines())
	require.Empty(t, info.GetDevices())
	require.Empty(t, info.GetAgents())
	require.NotEmpty(t, info.GetCpMemory().GetMemoryTree())
	require.Equal(t, uint32(math.MaxUint32), info.GetCpMemory().GetMemoryTree()[0].GetParentIdx())
	require.Equal(t, info.GetCpAllocator().GetFreeBytes(), info.GetCpMemory().GetFreeBytes())
	requireAllocatorInfo(t, dataplane.Instance().CPAllocatorStats(), info.GetCpAllocator())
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
	module.Gen = 7
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))
	functions := []cpconfig.FunctionConfig{{
		Name: "function",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 3, Chain: cpconfig.ChainConfig{
			Name: "chain", Modules: []cpconfig.ChainModuleConfig{{Type: "blackhole", Name: "drop"}},
		}}},
	}}
	require.NoError(t, cpconfig.UpdateFunctions(instance, functions, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "pipeline", Functions: []string{"function"}}}, deliver))
	service := builtin.NewInspect(instance)
	response, err := requireReadReleasesPin(t, dataplane, func() (*ynpb.InspectResponse, error) {
		return service.Inspect(t.Context(), &ynpb.InspectRequest{})
	})
	require.NoError(t, err)
	info := response.GetInstanceInfo()
	require.Len(t, info.GetCpConfigs(), 1)
	require.True(t, proto.Equal(&ynpb.CPConfigInfo{Type: "blackhole", Name: "drop", Generation: module.Gen}, info.GetCpConfigs()[0]))
	require.Len(t, info.GetFunctions(), 1)
	expectedFunction := &ynpb.FunctionInfo{Name: "function", Chains: []*ynpb.FunctionChainInfo{{
		Name: "chain", Weight: 3, Modules: []*ynpb.ChainModuleInfo{{Type: "blackhole", Name: "drop"}},
	}}}
	require.True(t, proto.Equal(expectedFunction, info.GetFunctions()[0]))
	require.Len(t, info.GetPipelines(), 1)
	require.True(t, proto.Equal(&ynpb.PipelineInfo{Name: "pipeline", Functions: []string{"function"}}, info.GetPipelines()[0]))
	require.Len(t, info.GetAgents(), 1)
	require.Equal(t, "inspect", info.GetAgents()[0].GetName())
	require.Len(t, info.GetAgents()[0].GetInstances(), 1)
	attachment := info.GetAgents()[0].GetInstances()[0]
	require.Equal(t, uint32(owner.Agent.Pid), attachment.GetPid())
	require.Equal(t, owner.Agent.MemoryLimit, attachment.GetMemoryLimit())
	require.Equal(t, owner.Agent.Gen, attachment.GetGeneration())
	require.Equal(t, attachment.GetAllocator().GetFreeBytes(), attachment.GetFreeBytes())
	requireAllocatorInfo(t, instance.AgentMemory()[0].Instances[0].Allocator, attachment.GetAllocator())
	root := attachment.GetMemoryTree()[0]
	require.NotZero(t, root.GetBfreeCount())
	require.NotZero(t, root.GetBfreeSize())
	require.Equal(t, "inspect", root.GetName())
	require.Equal(t, uint32(math.MaxUint32), root.GetParentIdx())
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BallocCount), root.GetBallocCount())
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BfreeCount), root.GetBfreeCount())
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BallocSize), root.GetBallocSize())
	require.Equal(t, atomic.LoadUint64(&owner.Agent.MemoryContext.BfreeSize), root.GetBfreeSize())
	copied := proto.Clone(response)
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "pipeline"}}, deliver))
	require.True(t, proto.Equal(copied, response))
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
	service := builtin.NewInspect(instance)
	for range 2 {
		response, err := service.Inspect(t.Context(), &ynpb.InspectRequest{})
		require.Nil(t, response)
		require.Equal(t, codes.Internal, status.Code(err))
		require.Equal(t, references, atomic.LoadUint64(&outside.Refcnt))
	}
	instance.Cp.CpConfigGen.Set(original)
	_, err := service.Inspect(t.Context(), &ynpb.InspectRequest{})
	require.NoError(t, err)
}

// requireAllocatorInfo checks every field crossing the protobuf boundary.
func requireAllocatorInfo(t *testing.T, expected zone.AllocatorStats, actual *ynpb.AllocatorInfo) {
	t.Helper()
	require.Equal(t, expected.FreeBytes, actual.GetFreeBytes())
	require.Equal(t, expected.LargestFreeBlockBytes, actual.GetLargestFreeBlockBytes())
	require.Len(t, actual.GetPools(), len(expected.Pools))
	for idx, pool := range expected.Pools {
		require.Equal(t, pool.BlockSizeBytes, actual.GetPools()[idx].GetBlockSizeBytes())
		require.Equal(t, pool.FreeBlocks, actual.GetPools()[idx].GetFreeBlocks())
	}
}
