package ynfb

import (
	"errors"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewListDevicesRequest() *xgrpc.FlatBuffer[ListDevicesRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ListDevicesRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListDevicesRequest](builder)
}

func (m *DeleteDeviceRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxDeviceNameLen)
}
