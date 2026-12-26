package commonpb

import (
	"fmt"
	"strings"
)

// MaxWeightSum bounds each chain or pipeline selection table to 512 KiB per
// worker and occurrence in the execution graph.
const MaxWeightSum = 65535

// MaxDeviceNameLen mirrors the C device name buffer size, including the
// terminating NUL.
const MaxDeviceNameLen = 80

// ValidateDeviceName checks that a device name is present and fits the C name
// buffer.
func ValidateDeviceName(field, name string) error {
	if name == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.IndexByte(name, 0) != -1 {
		return fmt.Errorf("%s must not contain NUL", field)
	}
	if len(name) >= MaxDeviceNameLen {
		return fmt.Errorf("%s must be shorter than %d bytes", field, MaxDeviceNameLen)
	}

	return nil
}
