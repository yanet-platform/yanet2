package ynfb

import "fmt"

func (m *UpdateLevelRequest) Validate() error {
	switch level := m.Level(); level {
	case LogLevelDEBUG, LogLevelINFO, LogLevelWARN, LogLevelERROR:
		return nil
	default:
		return fmt.Errorf("level unknown value %d", level)
	}
}
