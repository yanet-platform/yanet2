package trafgenfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
)

// Test_Validate_DeviceName verifies that every named operation requires a
// valid UTF-8 name that fits the native buffer with a terminating NUL.
func Test_Validate_DeviceName(t *testing.T) {
	for _, tc := range []struct {
		name, value, message string
	}{
		{"empty", "", "name is required"},
		{"embedded NUL", "edge\x00backup", "name must not contain NUL"},
		{"invalid UTF-8", "edge\xff", "name must be valid UTF-8"},
		{"no room for NUL", strings.Repeat("x", commonfb.MaxDeviceNameLen), "name must be shorter than 80 bytes"},
		{"maximum name", strings.Repeat("x", commonfb.MaxDeviceNameLen-1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, request := range []interface{ Validate() error }{
				fbtest.Receive(trafgenfb.NewUpdateDeviceRequest(tc.value, nil)),
				fbtest.Receive(trafgenfb.NewShowConfigRequest(tc.value)),
				fbtest.Receive(trafgenfb.NewShowPacketsRequest(tc.value)),
				fbtest.Receive(trafgenfb.NewSetRateRequest(tc.value, 0)),
				fbtest.Receive(trafgenfb.NewUploadPcapRequest(tc.value, nil)),
			} {
				if tc.message == "" {
					require.NoError(t, request.Validate(), "%T", request)
				} else {
					require.EqualError(t, request.Validate(), tc.message, "%T", request)
				}
			}
		})
	}
	require.EqualError(t, (*trafgenfb.UpdateDeviceRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*trafgenfb.ShowConfigRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*trafgenfb.ShowPacketsRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*trafgenfb.SetRateRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*trafgenfb.UploadPcapRequest)(nil).Validate(), "name is required")
}

// Test_UpdateDeviceRequest_ValidateWeights verifies that each direction
// can use the entire weight budget but cannot exceed it.
func Test_UpdateDeviceRequest_ValidateWeights(t *testing.T) {
	device := &commonfb.DeviceT{
		Input:  []*commonfb.DevicePipelineT{{Name: "in", Weight: 65535}},
		Output: []*commonfb.DevicePipelineT{{Name: "out", Weight: 65535}},
	}
	request := fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("gen", device))
	require.NoError(t, request.Validate())
	device.Output = append(device.Output, &commonfb.DevicePipelineT{Name: "extra", Weight: 1})
	request = fbtest.Receive(trafgenfb.NewUpdateDeviceRequest("gen", device))
	require.ErrorContains(t, request.Validate(), "output weight sum")
}
