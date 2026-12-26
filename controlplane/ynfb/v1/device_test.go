package ynfb_test

import (
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_DeleteDeviceRequest_Validate verifies that a device name fits the
// native buffer and contains valid UTF-8 without embedded NULs.
func Test_DeleteDeviceRequest_Validate(t *testing.T) {
	require.EqualError(t, (*ynfb.DeleteDeviceRequest)(nil).Validate(), "name is required")
	cases := []struct {
		name    string
		device  string
		message string
	}{
		{name: "empty name", message: "name is required"},
		{name: "name contains NUL", device: "edge\x00backup", message: "name must not contain NUL"},
		{name: "invalid UTF-8", device: "\xff", message: "name must be valid UTF-8"},
		{name: "name at usable limit", device: strings.Repeat("d", commonfb.MaxDeviceNameLen-1)},
		{
			name:    "name reaches buffer limit",
			device:  strings.Repeat("d", commonfb.MaxDeviceNameLen),
			message: "name must be shorter than 80 bytes",
		},
		{name: "named device", device: "edge0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(128)
			builder.Finish((&ynfb.DeleteDeviceRequestT{Name: tc.device}).Pack(builder))
			err := ynfb.GetRootAsDeleteDeviceRequest(builder.FinishedBytes(), 0).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
