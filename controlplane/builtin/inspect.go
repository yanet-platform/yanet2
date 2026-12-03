package builtin

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// Inspect is an in-process gRPC service for inspecting the dataplane
// configuration.
type Inspect struct {
	ynpb.UnimplementedInspectServiceServer

	instanceID uint32
	shm        *ffi.SharedMemory
	// instance is the native view of the same dataplane instance, which
	// the devices are read from.
	instance *zone.Instance
}

// NewInspect creates a new Inspect service of the dataplane instance, read
// through the shared memory and the instance's native view.
func NewInspect(instanceID uint32, shm *ffi.SharedMemory, instance *zone.Instance) *Inspect {
	return &Inspect{
		instanceID: instanceID,
		shm:        shm,
		instance:   instance,
	}
}

// Name returns the service name.
func (m *Inspect) Name() string { return "inspect" }

// Endpoint returns empty string indicating in-process service.
func (m *Inspect) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Inspect) ServicesNames() []string {
	return []string{ynpb.InspectService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Inspect) RegisterService(server *grpc.Server) {
	ynpb.RegisterInspectServiceServer(server, m)
}

// Inspect returns inspection data for the dataplane instance.
func (m *Inspect) Inspect(
	ctx context.Context,
	request *ynpb.InspectRequest,
) (*ynpb.InspectResponse, error) {
	dpConfig := m.shm.DPConfig(m.instanceID)
	devices, err := m.devices()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	instanceInfo := &ynpb.InstanceInfo{
		InstanceIdx: m.instanceID,
		NumaIdx:     m.numaIdx(dpConfig),
		DpModules:   m.dpModules(dpConfig),
		CpConfigs:   m.cpConfigs(dpConfig),
		Pipelines:   m.pipelines(dpConfig),
		Functions:   m.functions(dpConfig),
		Agents:      m.agents(dpConfig),
		Devices:     devices,
		CpMemory:    m.cpMemory(dpConfig),
		CpAllocator: allocatorInfo(dpConfig.CPAllocatorStats()),
	}

	response := &ynpb.InspectResponse{
		InstanceInfo: instanceInfo,
	}

	return response, nil
}

func (m *Inspect) dpModules(dpConfig *ffi.DPConfig) []*ynpb.DPModuleInfo {
	modules := dpConfig.Modules()

	out := make([]*ynpb.DPModuleInfo, len(modules))
	for idx, module := range modules {
		out[idx] = &ynpb.DPModuleInfo{
			Name: module.Name(),
		}
	}

	return out
}

func (m *Inspect) cpConfigs(dpConfig *ffi.DPConfig) []*ynpb.CPConfigInfo {
	configs := dpConfig.CPConfigs()

	out := make([]*ynpb.CPConfigInfo, len(configs))
	for idx, config := range configs {
		out[idx] = &ynpb.CPConfigInfo{
			Type:       config.Type,
			Name:       config.Name,
			Generation: config.Gen,
		}
	}

	return out
}

func (m *Inspect) functions(dpConfig *ffi.DPConfig) []*ynpb.FunctionInfo {
	functions := dpConfig.Functions()
	if len(functions) == 0 {
		return nil
	}

	out := make([]*ynpb.FunctionInfo, len(functions))
	for idx, function := range functions {
		functionInfo := &ynpb.FunctionInfo{
			Name:   function.Name,
			Chains: make([]*ynpb.FunctionChainInfo, len(function.Chains)),
		}

		for chainIdx, chain := range function.Chains {
			modules := make([]*ynpb.ChainModuleInfo, len(chain.Modules))
			for modIdx, module := range chain.Modules {
				modules[modIdx] = &ynpb.ChainModuleInfo{
					Type: module.Type,
					Name: module.Name,
				}
			}
			functionInfo.Chains[chainIdx] = &ynpb.FunctionChainInfo{
				Name:    chain.Name,
				Weight:  chain.Weight,
				Modules: modules,
			}
		}

		out[idx] = functionInfo
	}

	return out
}

func (m *Inspect) pipelines(dpConfig *ffi.DPConfig) []*ynpb.PipelineInfo {
	pipelines := dpConfig.Pipelines()

	out := make([]*ynpb.PipelineInfo, len(pipelines))
	for idx, pipeline := range pipelines {
		pipelineInfo := &ynpb.PipelineInfo{
			Name: pipeline.Name,
		}

		pipelineInfo.Functions = append(pipelineInfo.Functions, pipeline.Functions...)

		out[idx] = pipelineInfo
	}

	return out
}

func (m *Inspect) agents(dpConfig *ffi.DPConfig) []*ynpb.AgentInfo {
	agents := dpConfig.Agents()

	out := make([]*ynpb.AgentInfo, len(agents))
	for idx, agent := range agents {
		agentInfo := &ynpb.AgentInfo{
			Name:      agent.Name,
			Instances: make([]*ynpb.AgentInstanceInfo, len(agent.Instances)),
		}

		for instanceIdx, instance := range agent.Instances {
			agentInfo.Instances[instanceIdx] = &ynpb.AgentInstanceInfo{
				Pid:         instance.PID,
				MemoryLimit: instance.MemoryLimit,
				FreeBytes:   instance.FreeBytes,
				Generation:  instance.Gen,
				MemoryTree:  memoryTree(instance.MemoryTree),
				Allocator:   allocatorInfo(instance.Allocator),
			}
		}

		out[idx] = agentInfo
	}

	return out
}

func (m *Inspect) cpMemory(dpConfig *ffi.DPConfig) *ynpb.CPMemoryInfo {
	cp := dpConfig.CPMemory()
	if cp == nil {
		return nil
	}
	return &ynpb.CPMemoryInfo{
		FreeBytes:  cp.FreeBytes,
		MemoryTree: memoryTree(cp.MemoryTree),
	}
}

func memoryTree(nodes []ffi.MemoryNode) []*ynpb.MemoryNode {
	out := make([]*ynpb.MemoryNode, len(nodes))
	for idx, node := range nodes {
		out[idx] = &ynpb.MemoryNode{
			Name:        node.Name,
			ParentIdx:   node.ParentIdx,
			BallocCount: node.BAllocCount,
			BfreeCount:  node.BFreeCount,
			BallocSize:  node.BAllocSize,
			BfreeSize:   node.BFreeSize,
		}
	}
	return out
}

func allocatorInfo(stats ffi.AllocatorStats) *ynpb.AllocatorInfo {
	pools := make([]*ynpb.AllocatorPoolInfo, len(stats.Pools))
	for idx, pool := range stats.Pools {
		pools[idx] = &ynpb.AllocatorPoolInfo{
			BlockSizeBytes: pool.BlockSizeBytes,
			FreeBlocks:     pool.FreeBlocks,
		}
	}
	return &ynpb.AllocatorInfo{
		FreeBytes:             stats.FreeBytes,
		LargestFreeBlockBytes: stats.LargestFreeBlockBytes,
		Pools:                 pools,
	}
}

// devices returns the devices one generation publishes, with their
// pipelines.
func (m *Inspect) devices() ([]*ynpb.DeviceInfo, error) {
	gen, err := m.instance.Pin()
	if err != nil {
		return nil, err
	}
	defer gen.Release()

	devices := gen.Devices()
	if len(devices) == 0 {
		return nil, nil
	}

	out := make([]*ynpb.DeviceInfo, len(devices))
	for idx, device := range devices {
		out[idx] = &ynpb.DeviceInfo{
			Type:            device.Type,
			Name:            device.Name,
			Index:           uint32(device.Index),
			InputPipelines:  devicePipelineInfos(device.Input),
			OutputPipelines: devicePipelineInfos(device.Output),
		}
	}

	return out, nil
}

// devicePipelineInfos renders the pipelines a device entry runs.
func devicePipelineInfos(pipelines []zone.DevicePipeline) []*ynpb.DevicePipelineInfo {
	out := make([]*ynpb.DevicePipelineInfo, len(pipelines))
	for idx, pipeline := range pipelines {
		out[idx] = &ynpb.DevicePipelineInfo{
			Name:   pipeline.Name,
			Weight: pipeline.Weight,
		}
	}
	return out
}

func (m *Inspect) numaIdx(dpConfig *ffi.DPConfig) uint32 {
	return dpConfig.NumaIdx()
}
