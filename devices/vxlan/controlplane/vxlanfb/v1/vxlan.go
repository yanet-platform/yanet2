package vxlanfb

import (
	"errors"
	"fmt"
	"math"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewUpdateDeviceVxlanRequest(request *UpdateDeviceVxlanRequestT) *xgrpc.FlatBuffer[UpdateDeviceVxlanRequest] {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateDeviceVxlanRequest](builder)
}

func NewGetDeviceVxlanRequest(name string) *xgrpc.FlatBuffer[GetDeviceVxlanRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := GetDeviceVxlanRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[GetDeviceVxlanRequest](builder)
}

// Validate checks the full wire values before the destination port is narrowed.
func (m *UpdateDeviceVxlanRequest) Validate() error {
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
	return m.ValidateVNIAndPort()
}

// ValidateVNIAndPort guards the conversion to native tunnel fields for
// direct callers as well as requests received over gRPC.
func (m *UpdateDeviceVxlanRequest) ValidateVNIAndPort() error {
	if vni := m.Vni(); vni > 0xFFFFFF {
		return fmt.Errorf("vni %d must be in range 0..16777215", vni)
	}
	if port := m.DstPort(); port == 0 || port > math.MaxUint16 {
		return fmt.Errorf("dst_port %d must be in range 1..65535", port)
	}
	return nil
}

func (m *GetDeviceVxlanRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}
