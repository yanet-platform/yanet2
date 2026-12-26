package plainfb

import (
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewUpdateDevicePlainRequest(name string, device *commonfb.DeviceT) *xgrpc.FlatBuffer[UpdateDevicePlainRequest] {
	builder := flatbuffers.NewBuilder(256)
	request := UpdateDevicePlainRequestT{Name: name, Device: device}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateDevicePlainRequest](builder)
}

func NewUpdateDevicePlainResponse() *xgrpc.FlatBuffer[UpdateDevicePlainResponse] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&UpdateDevicePlainResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateDevicePlainResponse](builder)
}

func NewShowDevicePlainRequest(name string) *xgrpc.FlatBuffer[ShowDevicePlainRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ShowDevicePlainRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowDevicePlainRequest](builder)
}

func (m *UpdateDevicePlainRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen); err != nil {
		return err
	}
	var device commonfb.Device
	if err := m.Device(&device).Validate(); err != nil {
		return fmt.Errorf("device: %w", err)
	}
	return nil
}

func (m *ShowDevicePlainRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}
