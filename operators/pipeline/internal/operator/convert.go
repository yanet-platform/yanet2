package operator

import (
	"fmt"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
)

func deviceBindings(device DeviceConfig) *commonfb.DeviceT {
	bindings := func(references []PipelineRefConfig) []*commonfb.DevicePipelineT {
		pipelines := make([]*commonfb.DevicePipelineT, len(references))
		for idx, reference := range references {
			pipelines[idx] = &commonfb.DevicePipelineT{Name: reference.Name, Weight: reference.Weight}
		}
		return pipelines
	}
	return &commonfb.DeviceT{Input: bindings(device.Input), Output: bindings(device.Output)}
}

func vlanDeviceToProto(d DeviceConfig) *vlanpb.UpdateDeviceVlanRequest {
	return &vlanpb.UpdateDeviceVlanRequest{
		Name: d.Name,
		Vlan: d.VLAN,
		Device: &commonpb.Device{
			Input:  devicePipelineToProto(d.Input),
			Output: devicePipelineToProto(d.Output),
		},
	}
}

func devicePipelineToProto(refs []PipelineRefConfig) []*commonpb.DevicePipeline {
	out := make([]*commonpb.DevicePipeline, len(refs))
	for idx, r := range refs {
		out[idx] = &commonpb.DevicePipeline{
			Name:   r.Name,
			Weight: r.Weight,
		}
	}

	return out
}

// devicePipelineRefStrings renders pipeline refs as "name(weight=N)"
// strings for human-readable log output.
func devicePipelineRefStrings(refs []PipelineRefConfig) []string {
	out := make([]string, len(refs))
	for idx, r := range refs {
		out[idx] = fmt.Sprintf("%s(weight=%d)", r.Name, r.Weight)
	}

	return out
}
