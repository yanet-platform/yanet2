package crud

import (
	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// DevicePipelines copies both directions out of a verified request.
// A missing table clears all bindings.
func DevicePipelines(device *commonfb.Device) (input, output []cpconfig.DevicePipelineConfig) {
	if device == nil {
		return nil, nil
	}
	return devicePipelines(device.InputLength(), device.Input), devicePipelines(device.OutputLength(), device.Output)
}

// DeviceBindings returns the ordered pipeline bindings of a published device.
func DeviceBindings(device zone.Device) *commonfb.DeviceT {
	return &commonfb.DeviceT{Input: bindings(device.Input), Output: bindings(device.Output)}
}

func devicePipelines(count int, at func(*commonfb.DevicePipeline, int) bool) []cpconfig.DevicePipelineConfig {
	pipelines := make([]cpconfig.DevicePipelineConfig, count)
	var binding commonfb.DevicePipeline
	for idx := range pipelines {
		at(&binding, idx)
		pipelines[idx] = cpconfig.DevicePipelineConfig{Name: string(binding.Name()), Weight: binding.Weight(), BeforeSelection: binding.BeforeSelection()}
	}
	return pipelines
}

func bindings(pipelines []zone.DevicePipeline) []*commonfb.DevicePipelineT {
	bindings := make([]*commonfb.DevicePipelineT, len(pipelines))
	for idx, pipeline := range pipelines {
		bindings[idx] = &commonfb.DevicePipelineT{Name: pipeline.Name, Weight: pipeline.Weight, BeforeSelection: pipeline.BeforeSelection}
	}
	return bindings
}
