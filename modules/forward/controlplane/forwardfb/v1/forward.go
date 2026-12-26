package forwardfb

import (
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	filterfb "github.com/yanet-platform/yanet2/common/filterfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// MaxCounterNameLen includes the terminating NUL in the native counter.
const MaxCounterNameLen = 128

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

func NewUpdateConfigRequest(name string, rules []*RuleT) *xgrpc.FlatBuffer[UpdateConfigRequest] {
	builder := flatbuffers.NewBuilder(64 + 128*len(rules))
	builder.Finish((&UpdateConfigRequestT{Name: name, Rules: rules}).Pack(builder))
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
	var rule Rule
	for idx := range m.RulesLength() {
		m.Rules(&rule, idx)
		if err := rule.Validate(); err != nil {
			return fmt.Errorf("rules[%d]: %w", idx, err)
		}
	}
	return nil
}

func (m *Rule) Validate() error {
	var action Action
	if m.Action(&action) == nil {
		return errors.New("action is required")
	}
	if err := action.Validate(); err != nil {
		return fmt.Errorf("action: %w", err)
	}
	var device filterfb.Device
	for idx := range m.DevicesLength() {
		m.Devices(&device, idx)
		if name := device.Name(); len(name) != 0 {
			if err := commonfb.ValidateTargetName("name", name, commonfb.MaxDeviceNameLen); err != nil {
				return fmt.Errorf("devices[%d]: %w", idx, err)
			}
		}
	}
	return nil
}

func (m *Action) Validate() error {
	if target := m.Target(); len(target) != 0 {
		if err := commonfb.ValidateTargetName("target", target, commonfb.MaxDeviceNameLen); err != nil {
			return err
		}
	}
	if mode := m.Mode(); mode < ForwardModeNONE || mode > ForwardModeOUT {
		return fmt.Errorf("mode unknown value %d", mode)
	}
	if counter := m.Counter(); len(counter) != 0 {
		return commonfb.ValidateTargetName("counter", counter, MaxCounterNameLen)
	}
	return nil
}
