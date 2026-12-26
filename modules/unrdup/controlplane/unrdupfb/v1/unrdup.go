package unrdupfb

import (
	"errors"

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
	builder.Finish((&ShowConfigRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewDeleteConfigRequest(name string) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&DeleteConfigRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteConfigRequest](builder)
}

func NewUpdateConfigRequest(name string, config *ConfigT) *xgrpc.FlatBuffer[UpdateConfigRequest] {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&UpdateConfigRequestT{Name: name, Config: config}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateConfigRequest](builder)
}

func (m *ShowConfigRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen)
}

func (m *DeleteConfigRequest) Validate() error {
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
	if m.Config(nil) == nil {
		return errors.New("config is required")
	}
	return nil
}
