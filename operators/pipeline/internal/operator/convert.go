package operator

import (
	"fmt"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
)

func plainDeviceToProto(d DeviceConfig) *plainpb.UpdateDevicePlainRequest {
	return &plainpb.UpdateDevicePlainRequest{
		Name: d.Name,
		Device: &commonpb.Device{
			Input:  devicePipelineToProto(d.Input),
			Output: devicePipelineToProto(d.Output),
		},
	}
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
