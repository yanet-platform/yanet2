package commonfb

import (
	"bytes"
	"fmt"
	"unicode/utf8"
)

// Native names include the terminating NUL.
const (
	MaxCounterNameLen  = 128
	MaxDeviceNameLen   = 80
	MaxFunctionNameLen = 80
	MaxPipelineNameLen = 80
	MaxModuleTypeLen   = 80
	MaxModuleNameLen   = 80
)

func (m *FunctionId) Validate() error {
	return ValidateTargetName("name", m.Name(), MaxFunctionNameLen)
}

func (m *ModuleId) Validate() error {
	if err := ValidateTargetName("type", m.Type(), MaxModuleTypeLen); err != nil {
		return err
	}
	return ValidateTargetName("name", m.Name(), MaxModuleNameLen)
}

// ValidateTargetName checks that a nonempty UTF-8 name fits its native buffer.
func ValidateTargetName(field string, name []byte, limit int) error {
	if len(name) == 0 {
		return fmt.Errorf("%s is required", field)
	}
	if bytes.IndexByte(name, 0) != -1 {
		return fmt.Errorf("%s must not contain NUL", field)
	}
	if len(name) >= limit {
		return fmt.Errorf("%s must be shorter than %d bytes", field, limit)
	}
	if !utf8.Valid(name) {
		return fmt.Errorf("%s must be valid UTF-8", field)
	}
	return nil
}
