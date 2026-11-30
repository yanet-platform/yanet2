package crud

import (
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// DeviceProto renders a device a generation publishes as the device
// message a read serves back.
func DeviceProto(device zone.Device) *commonpb.Device {
	out := &commonpb.Device{
		Input:  make([]*commonpb.DevicePipeline, len(device.Input)),
		Output: make([]*commonpb.DevicePipeline, len(device.Output)),
	}
	for idx, pipeline := range device.Input {
		out.Input[idx] = &commonpb.DevicePipeline{Name: pipeline.Name, Weight: pipeline.Weight}
	}
	for idx, pipeline := range device.Output {
		out.Output[idx] = &commonpb.DevicePipeline{Name: pipeline.Name, Weight: pipeline.Weight}
	}
	return out
}
