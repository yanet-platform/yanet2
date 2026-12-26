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

func NewShowConfigRequest(name string, configOnly bool) *xgrpc.FlatBuffer[ShowConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ShowConfigRequestT{Name: name, ConfigOnly: configOnly}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowConfigRequest](builder)
}

func NewDeleteConfigRequest(name string, revision []byte) *xgrpc.FlatBuffer[DeleteConfigRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&DeleteConfigRequestT{Name: name, ExpectedRevision: revision}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteConfigRequest](builder)
}

func NewUpdateConfigRequest(name string, config *ConfigT, revision []byte) *xgrpc.FlatBuffer[UpdateConfigRequest] {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&UpdateConfigRequestT{Name: name, Config: config, ExpectedRevision: revision}).Pack(builder))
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
	if err := commonfb.ValidateTargetName("name", m.Name(), commonfb.MaxModuleNameLen); err != nil {
		return err
	}
	return validateRevision(m.ExpectedRevisionBytes(), false)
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
	return validateRevision(m.ExpectedRevisionBytes(), true)
}

func validIdentity(value []byte) bool {
	return len(value) == 32 && [32]byte(value) != [32]byte{}
}

func validateRevision(revision []byte, create bool) error {
	if create && len(revision) == 0 {
		return nil
	}
	if !validIdentity(revision) {
		return errors.New("expected_revision must be a nonzero 32-byte value")
	}
	return nil
}
