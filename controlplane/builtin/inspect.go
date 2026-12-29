package builtin

import (
	"context"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Inspect is an in-process gRPC service for inspecting the dataplane
// configuration.
type Inspect struct {
	instance *zone.Instance
}

// NewInspect creates an Inspect service for the native dataplane instance.
func NewInspect(instance *zone.Instance) *Inspect {
	return &Inspect{instance: instance}
}

// Name returns the service name.
func (m *Inspect) Name() string { return "inspect" }

// Endpoint returns empty string indicating in-process service.
func (m *Inspect) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Inspect) ServicesNames() []string {
	return []string{ynfb.InspectService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Inspect) RegisterService(server *grpc.Server) {
	ynfb.RegisterInspectServiceServer(server, m)
}

// Inspect returns inspection data for the dataplane instance.
func (m *Inspect) Inspect(
	ctx context.Context,
	request *ynfb.InspectRequest,
) (*xgrpc.FlatBuffer[ynfb.InspectResponse], error) {
	generation, err := m.instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	defer generation.Release()

	builder := flatbuffers.NewBuilder(4096)
	modules := packTables(builder, m.instance.DataplaneModules(), packModule)
	configs := packTables(builder, generation.Modules(), packConfig)
	functions := packTables(builder, generation.Functions(), packFunction)
	pipelines := packTables(builder, generation.Pipelines(), packPipeline)
	agents := packTables(builder, m.instance.AgentMemory(), packAgent)
	devices := packTables(builder, generation.Devices(), packDevice)
	memory := packCPMemory(builder, m.instance.CPMemory())
	allocator := packAllocator(builder, m.instance.CPAllocatorStats())

	ynfb.InstanceInfoStart(builder)
	ynfb.InstanceInfoAddInstanceIdx(builder, uint32(m.instance.Index))
	ynfb.InstanceInfoAddNumaIdx(builder, m.instance.Dp.NumaIdx)
	ynfb.InstanceInfoAddDpModules(builder, modules)
	ynfb.InstanceInfoAddCpConfigs(builder, configs)
	ynfb.InstanceInfoAddFunctions(builder, functions)
	ynfb.InstanceInfoAddPipelines(builder, pipelines)
	ynfb.InstanceInfoAddAgents(builder, agents)
	ynfb.InstanceInfoAddDevices(builder, devices)
	ynfb.InstanceInfoAddCpMemory(builder, memory)
	ynfb.InstanceInfoAddCpAllocator(builder, allocator)
	instance := ynfb.InstanceInfoEnd(builder)
	ynfb.InspectResponseStart(builder)
	ynfb.InspectResponseAddInstanceInfo(builder, instance)
	builder.Finish(ynfb.InspectResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.InspectResponse](builder), nil
}

// packTables writes each native entry directly into the response, keeping
// only its offset until the vector is complete.
func packTables[T any](
	builder *flatbuffers.Builder,
	entries []T,
	pack func(*flatbuffers.Builder, T) flatbuffers.UOffsetT,
) flatbuffers.UOffsetT {
	if len(entries) == 0 {
		return 0
	}
	offsets := make([]flatbuffers.UOffsetT, len(entries))
	for idx, entry := range entries {
		offsets[idx] = pack(builder, entry)
	}
	return builder.CreateVectorOfTables(offsets)
}

func packModule(builder *flatbuffers.Builder, module zone.DataplaneModule) flatbuffers.UOffsetT {
	info := ynfb.DPModuleInfoT{Name: module.Name}
	return info.Pack(builder)
}

func packConfig(builder *flatbuffers.Builder, config zone.Module) flatbuffers.UOffsetT {
	info := ynfb.CPConfigInfoT{Type: config.Type, Name: config.Name, Generation: config.Generation}
	return info.Pack(builder)
}

func packFunction(builder *flatbuffers.Builder, function zone.Function) flatbuffers.UOffsetT {
	name := builder.CreateString(function.Name)
	chains := packTables(builder, function.Chains, packChain)
	ynfb.FunctionInfoStart(builder)
	ynfb.FunctionInfoAddName(builder, name)
	ynfb.FunctionInfoAddChains(builder, chains)
	return ynfb.FunctionInfoEnd(builder)
}

func packChain(builder *flatbuffers.Builder, chain zone.FunctionChain) flatbuffers.UOffsetT {
	name := builder.CreateString(chain.Name)
	modules := packTables(builder, chain.Modules, packChainModule)
	ynfb.FunctionChainInfoStart(builder)
	ynfb.FunctionChainInfoAddName(builder, name)
	ynfb.FunctionChainInfoAddWeight(builder, chain.Weight)
	ynfb.FunctionChainInfoAddModules(builder, modules)
	return ynfb.FunctionChainInfoEnd(builder)
}

func packChainModule(builder *flatbuffers.Builder, module zone.ChainModule) flatbuffers.UOffsetT {
	info := commonfb.ModuleIdT{Type: module.Type, Name: module.Name}
	return info.Pack(builder)
}

func packPipeline(builder *flatbuffers.Builder, pipeline zone.Pipeline) flatbuffers.UOffsetT {
	info := ynfb.PipelineInfoT{Name: pipeline.Name, Functions: pipeline.Functions}
	return info.Pack(builder)
}

func packAgent(builder *flatbuffers.Builder, agent zone.AgentMemory) flatbuffers.UOffsetT {
	name := builder.CreateString(agent.Name)
	instances := packTables(builder, agent.Instances, packAgentInstance)
	ynfb.AgentInfoStart(builder)
	ynfb.AgentInfoAddName(builder, name)
	ynfb.AgentInfoAddInstances(builder, instances)
	return ynfb.AgentInfoEnd(builder)
}

func packAgentInstance(builder *flatbuffers.Builder, instance zone.AgentMemoryInstance) flatbuffers.UOffsetT {
	tree := packTables(builder, instance.MemoryTree, packMemoryNode)
	allocator := packAllocator(builder, instance.Allocator)
	ynfb.AgentInstanceInfoStart(builder)
	ynfb.AgentInstanceInfoAddPid(builder, uint32(instance.Pid))
	ynfb.AgentInstanceInfoAddMemoryLimit(builder, instance.MemoryLimit)
	ynfb.AgentInstanceInfoAddGeneration(builder, instance.Generation)
	ynfb.AgentInstanceInfoAddFreeBytes(builder, instance.FreeBytes)
	ynfb.AgentInstanceInfoAddMemoryTree(builder, tree)
	ynfb.AgentInstanceInfoAddAllocator(builder, allocator)
	return ynfb.AgentInstanceInfoEnd(builder)
}

func packCPMemory(builder *flatbuffers.Builder, memory zone.CPMemory) flatbuffers.UOffsetT {
	tree := packTables(builder, memory.MemoryTree, packMemoryNode)
	ynfb.CPMemoryInfoStart(builder)
	ynfb.CPMemoryInfoAddFreeBytes(builder, memory.FreeBytes)
	ynfb.CPMemoryInfoAddMemoryTree(builder, tree)
	return ynfb.CPMemoryInfoEnd(builder)
}

func packMemoryNode(builder *flatbuffers.Builder, node zone.MemoryNode) flatbuffers.UOffsetT {
	info := ynfb.MemoryNodeT{
		Name:        node.Name,
		ParentIdx:   node.ParentIdx,
		BallocCount: node.BAllocCount,
		BfreeCount:  node.BFreeCount,
		BallocSize:  node.BAllocSize,
		BfreeSize:   node.BFreeSize,
	}
	return info.Pack(builder)
}

func packAllocator(builder *flatbuffers.Builder, stats zone.AllocatorStats) flatbuffers.UOffsetT {
	ynfb.AllocatorInfoStartPoolsVector(builder, len(stats.Pools))
	for _, pool := range slices.Backward(stats.Pools) {
		ynfb.CreateAllocatorPoolInfo(builder, pool.BlockSizeBytes, pool.FreeBlocks)
	}
	pools := builder.EndVector(len(stats.Pools))
	ynfb.AllocatorInfoStart(builder)
	ynfb.AllocatorInfoAddFreeBytes(builder, stats.FreeBytes)
	ynfb.AllocatorInfoAddLargestFreeBlockBytes(builder, stats.LargestFreeBlockBytes)
	ynfb.AllocatorInfoAddPools(builder, pools)
	return ynfb.AllocatorInfoEnd(builder)
}

func packDevice(builder *flatbuffers.Builder, device zone.Device) flatbuffers.UOffsetT {
	deviceType := builder.CreateString(device.Type)
	name := builder.CreateString(device.Name)
	input := packTables(builder, device.Input, packDevicePipeline)
	output := packTables(builder, device.Output, packDevicePipeline)
	ynfb.DeviceInfoStart(builder)
	ynfb.DeviceInfoAddType(builder, deviceType)
	ynfb.DeviceInfoAddName(builder, name)
	ynfb.DeviceInfoAddInputPipelines(builder, input)
	ynfb.DeviceInfoAddOutputPipelines(builder, output)
	ynfb.DeviceInfoAddIndex(builder, uint32(device.Index))
	ynfb.DeviceInfoAddLogical(builder, device.Logical)
	return ynfb.DeviceInfoEnd(builder)
}

func packDevicePipeline(builder *flatbuffers.Builder, pipeline zone.DevicePipeline) flatbuffers.UOffsetT {
	info := commonfb.DevicePipelineT{Name: pipeline.Name, Weight: pipeline.Weight}
	return info.Pack(builder)
}
