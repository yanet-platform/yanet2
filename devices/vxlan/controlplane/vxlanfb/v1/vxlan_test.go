package vxlanfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	vxlanfb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanfb/v1"
)

// Test_DeviceVxlanRequests_Name verifies that both methods accept only
// names that round-trip through the native device registry.
func Test_DeviceVxlanRequests_Name(t *testing.T) {
	for _, tc := range []struct {
		name, device, message string
	}{
		{"empty name", "", "name is required"},
		{"embedded NUL", "a\x00b", "name must not contain NUL"},
		{"invalid UTF-8", "\xff", "name must be valid UTF-8"},
		{"last usable byte", strings.Repeat("a", 79), ""},
		{"no room for NUL", strings.Repeat("é", 40), "name must be shorter than 80 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &vxlanfb.UpdateDeviceVxlanRequestT{Name: tc.device, DstPort: 4789}
			update := fbtest.Receive(vxlanfb.NewUpdateDeviceVxlanRequest(request))
			get := fbtest.Receive(vxlanfb.NewGetDeviceVxlanRequest(tc.device))
			for _, err := range []error{update.Validate(), get.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}

	require.EqualError(t, (*vxlanfb.UpdateDeviceVxlanRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*vxlanfb.GetDeviceVxlanRequest)(nil).Validate(), "name is required")
}

// Test_UpdateDeviceVxlanRequest_Validate verifies that full-width tunnel
// values and nested weights are checked before conversion.
func Test_UpdateDeviceVxlanRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		vni, port uint32
		message   string
	}{
		{"minimum values", 0, 1, ""},
		{"maximum values", 0xFFFFFF, 65535, ""},
		{"VNI exceeds 24 bits", 1 << 24, 4789, "vni 16777216 must be in range 0..16777215"},
		{"zero port", 1, 0, "dst_port 0 must be in range 1..65535"},
		{"port exceeds 16 bits", 1, 65536, "dst_port 65536 must be in range 1..65535"},
		{"port wraps to one", 1, 65537, "dst_port 65537 must be in range 1..65535"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &vxlanfb.UpdateDeviceVxlanRequestT{Name: "tun", Vni: tc.vni, DstPort: tc.port}
			err := fbtest.Receive(vxlanfb.NewUpdateDeviceVxlanRequest(request)).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
	request := &vxlanfb.UpdateDeviceVxlanRequestT{
		Name:    "tun",
		Device:  &commonfb.DeviceT{Input: []*commonfb.DevicePipelineT{{Weight: 65536}}},
		DstPort: 4789,
	}
	err := fbtest.Receive(vxlanfb.NewUpdateDeviceVxlanRequest(request)).Validate()
	require.EqualError(t, err, "device: input[0].weight 65536 must be in range 0..65535")
}
