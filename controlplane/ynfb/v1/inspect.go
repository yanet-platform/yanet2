package ynfb

import (
	"iter"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewInspectRequest() *xgrpc.FlatBuffer[InspectRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&InspectRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[InspectRequest](builder)
}

// Each view shares the response buffer and stays valid after iteration.
func tables[T any](length int, read func(*T, int) bool) iter.Seq[T] {
	return func(yield func(T) bool) {
		var table T
		for idx := range length {
			read(&table, idx)
			if !yield(table) {
				return
			}
		}
	}
}

func (m *InstanceInfo) AllDpModules() iter.Seq[DPModuleInfo] {
	return tables(m.DpModulesLength(), m.DpModules)
}

func (m *InstanceInfo) AllCpConfigs() iter.Seq[CPConfigInfo] {
	return tables(m.CpConfigsLength(), m.CpConfigs)
}

func (m *InstanceInfo) AllFunctions() iter.Seq[FunctionInfo] {
	return tables(m.FunctionsLength(), m.Functions)
}

func (m *InstanceInfo) AllPipelines() iter.Seq[PipelineInfo] {
	return tables(m.PipelinesLength(), m.Pipelines)
}

func (m *InstanceInfo) AllDevices() iter.Seq[DeviceInfo] {
	return tables(m.DevicesLength(), m.Devices)
}

func (m *InstanceInfo) AllAgents() iter.Seq[AgentInfo] {
	return tables(m.AgentsLength(), m.Agents)
}

func (m *AgentInfo) AllInstances() iter.Seq[AgentInstanceInfo] {
	return tables(m.InstancesLength(), m.Instances)
}

func (m *FunctionInfo) AllChains() iter.Seq[FunctionChainInfo] {
	return tables(m.ChainsLength(), m.Chains)
}

func (m *FunctionChainInfo) AllModules() iter.Seq[commonfb.ModuleId] {
	return tables(m.ModulesLength(), m.Modules)
}

func (m *DeviceInfo) AllInputPipelines() iter.Seq[commonfb.DevicePipeline] {
	return tables(m.InputPipelinesLength(), m.InputPipelines)
}

func (m *DeviceInfo) AllOutputPipelines() iter.Seq[commonfb.DevicePipeline] {
	return tables(m.OutputPipelinesLength(), m.OutputPipelines)
}
