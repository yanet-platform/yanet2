package vlanfb

import (
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewListConfigsRequest() *xgrpc.FlatBuffer[ListConfigsRequest] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ListConfigsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListConfigsRequest](builder)
}

func NewShowConfigRequest(name string) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := ShowConfigRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewUpdateConfigRequest(name string, tci uint16) *xgrpc.FlatBuffer[UpdateConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := UpdateConfigRequestT{Name: name, Tci: &tci}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateConfigRequest](builder)
}

func NewDeleteConfigRequest(name string) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := DeleteConfigRequestT{Name: name}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteConfigRequest](builder)
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *UpdateConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	seen := map[string]bool{}
	for idx := range m.DevicesLength() {
		var tag DeviceTag
		m.Devices(&tag, idx)
		if err := commonfb.ValidateTargetName("device", tag.Device(), commonfb.MaxDeviceNameLen); err != nil {
			return fmt.Errorf("devices[%d]: %w", idx, err)
		}
		name := string(tag.Device())
		if seen[name] {
			return fmt.Errorf("devices[%d]: duplicate device %q", idx, name)
		}
		seen[name] = true
	}
	return nil
}

func (m *DeleteConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}
