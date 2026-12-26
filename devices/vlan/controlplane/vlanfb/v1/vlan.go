package vlanfb

import (
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewUpdateDeviceVlanRequest(
	name string,
	device *commonfb.DeviceT,
	vlan uint32,
) *xgrpc.FlatBuffer[UpdateDeviceVlanRequest] {
	builder := flatbuffers.NewBuilder(256)
	request := UpdateDeviceVlanRequestT{Name: name, Device: device, Vlan: vlan}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateDeviceVlanRequest](builder)
}

func NewUpdateDeviceVlanResponse() *xgrpc.FlatBuffer[UpdateDeviceVlanResponse] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&UpdateDeviceVlanResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateDeviceVlanResponse](builder)
}

func NewShowDeviceVlanRequest(name string) *xgrpc.FlatBuffer[ShowDeviceVlanRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ShowDeviceVlanRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowDeviceVlanRequest](builder)
}

func (m *UpdateDeviceVlanRequest) Validate() error {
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
	return ValidateVLAN(m.Vlan())
}

// ValidateVLAN checks the wire value before conversion to the native VLAN ID.
func ValidateVLAN(id uint32) error {
	if id > 4094 {
		return fmt.Errorf("vlan %d must be in range 0..4094", id)
	}
	return nil
}

func (m *ShowDeviceVlanRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}
