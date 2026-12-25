package aclpb

import (
	"fmt"
	"strings"

	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

func (m *GetMetricsRulesRequest) Validate() error {
	selectors := [][2]string{
		{"config", m.GetConfig()},
		{"device", m.GetDevice()},
		{"pipeline", m.GetPipeline()},
		{"function", m.GetFunction()},
		{"chain", m.GetChain()},
	}

	for _, selector := range selectors {
		field, value := selector[0], selector[1]
		if value == "" || value == "*" {
			continue
		}
		if strings.IndexByte(value, 0) != -1 {
			return fmt.Errorf("%s must not contain NUL", field)
		}
		if len(value) >= ynpb.MaxCounterTagValueLen {
			return fmt.Errorf(
				"%s must be shorter than %d bytes",
				field,
				ynpb.MaxCounterTagValueLen,
			)
		}
	}

	return nil
}
