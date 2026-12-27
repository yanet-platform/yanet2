package aclfb

import (
	"go.uber.org/zap/zapcore"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
)

func validateName(name []byte) error {
	return commonfb.ValidateTargetName("name", name, commonfb.MaxModuleNameLen)
}

func (m *ShowConfigRequest) Validate() error {
	return validateName(m.Name())
}

func (m *DeleteConfigRequest) Validate() error {
	return validateName(m.Name())
}

// Validate accepts an empty name to request counters for all configurations.
func (m *GetRulesCountersRequest) Validate() error {
	if len(m.Name()) == 0 {
		return nil
	}
	return validateName(m.Name())
}

// MarshalLogObject keeps the rule set out of access logs.
func (m *UpdateConfigRequest) MarshalLogObject(encoder zapcore.ObjectEncoder) error {
	encoder.AddString("name", string(m.Name()))
	encoder.AddString("rules", "<redacted>")
	encoder.AddInt("rules_count", m.RulesLength())
	return nil
}
