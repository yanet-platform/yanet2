package vlanfb_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
)

// Test_DeviceVlanRequests_Name verifies that both methods enforce the
// native byte limit and reject names that cannot round-trip.
func Test_DeviceVlanRequests_Name(t *testing.T) {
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
			update := fbtest.Receive(vlanfb.NewUpdateDeviceVlanRequest(tc.device, nil, 0))
			show := fbtest.Receive(vlanfb.NewShowDeviceVlanRequest(tc.device))
			for _, err := range []error{update.Validate(), show.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}

	require.EqualError(t, (*vlanfb.UpdateDeviceVlanRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*vlanfb.ShowDeviceVlanRequest)(nil).Validate(), "name is required")
}

// Test_UpdateDeviceVlanRequest_Validate verifies that out-of-range VLAN IDs
// and pipeline weights are rejected before conversion to uint16.
func Test_UpdateDeviceVlanRequest_Validate(t *testing.T) {
	for _, id := range []uint32{0, 100, 4094} {
		request := fbtest.Receive(vlanfb.NewUpdateDeviceVlanRequest("port", nil, id))
		require.Equal(t, id, request.Vlan())
		require.NoError(t, request.Validate())
	}
	for _, id := range []uint32{4095, 65536, 65536 + 100} {
		request := fbtest.Receive(vlanfb.NewUpdateDeviceVlanRequest("port", nil, id))
		require.ErrorContains(t, request.Validate(), "must be in range 0..4094")
	}
	device := &commonfb.DeviceT{Input: []*commonfb.DevicePipelineT{{Weight: 65536}}}
	request := fbtest.Receive(vlanfb.NewUpdateDeviceVlanRequest("port", device, 100))
	require.EqualError(t, request.Validate(), "device: input[0].weight 65536 must be in range 0..65535")
}
