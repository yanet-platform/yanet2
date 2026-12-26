package snaptest

import (
	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
)

// Plain returns the binary read response for a port with the given bindings.
func Plain(device *commonfb.DeviceT) []byte {
	builder := flatbuffers.NewBuilder(128)
	response := plainfb.ShowDevicePlainResponseT{Device: device}
	builder.Finish(response.Pack(builder))
	return builder.FinishedBytes()
}
