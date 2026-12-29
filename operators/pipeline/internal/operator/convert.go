package operator

import (
	"fmt"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
)

func deviceBindings(device DeviceConfig) *commonfb.DeviceT {
	bindings := func(references []PipelineRefConfig) []*commonfb.DevicePipelineT {
		pipelines := make([]*commonfb.DevicePipelineT, len(references))
		for idx, reference := range references {
			pipelines[idx] = &commonfb.DevicePipelineT{Name: reference.Name, Weight: reference.Weight, BeforeSelection: reference.BeforeSelection}
		}
		return pipelines
	}
	return &commonfb.DeviceT{Input: bindings(device.Input), Output: bindings(device.Output)}
}

// devicePipelineRefStrings renders pipeline refs as "name(weight=N)"
// strings for human-readable log output.
func devicePipelineRefStrings(refs []PipelineRefConfig) []string {
	out := make([]string, len(refs))
	for idx, r := range refs {
		if r.BeforeSelection {
			out[idx] = r.Name + "(before selection)"
		} else {
			out[idx] = fmt.Sprintf("%s(weight=%d)", r.Name, r.Weight)
		}
	}

	return out
}
