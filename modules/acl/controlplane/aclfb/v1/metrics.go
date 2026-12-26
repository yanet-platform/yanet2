package aclfb

import (
	"bytes"
	"fmt"
	"unicode/utf8"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

func (m *GetMetricsRulesRequest) Validate() error {
	if m == nil {
		return nil
	}
	selectors := []struct {
		Name  string
		Value []byte
	}{
		{"config", m.Config()},
		{"device", m.Device()},
		{"pipeline", m.Pipeline()},
		{"function", m.Function()},
		{"chain", m.Chain()},
	}

	for _, selector := range selectors {
		field, value := selector.Name, selector.Value
		if len(value) == 0 {
			continue
		}
		if !utf8.Valid(value) {
			return fmt.Errorf("%s must be valid UTF-8", field)
		}
		if bytes.IndexByte(value, 0) != -1 {
			return fmt.Errorf("%s must not contain NUL", field)
		}
		if len(value) >= ynfb.MaxCounterTagValueLen {
			return fmt.Errorf(
				"%s must be shorter than %d bytes",
				field,
				ynfb.MaxCounterTagValueLen,
			)
		}
	}

	return nil
}
