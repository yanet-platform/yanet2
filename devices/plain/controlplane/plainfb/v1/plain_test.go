package plainfb_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
)

// Test_DevicePlainRequests_Name verifies that both methods enforce the
// native byte limit and reject names that cannot round-trip.
func Test_DevicePlainRequests_Name(t *testing.T) {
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
			update := fbtest.Receive(plainfb.NewUpdateDevicePlainRequest(tc.device, nil))
			show := fbtest.Receive(plainfb.NewShowDevicePlainRequest(tc.device))
			for _, err := range []error{update.Validate(), show.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}

	require.EqualError(t, (*plainfb.UpdateDevicePlainRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*plainfb.ShowDevicePlainRequest)(nil).Validate(), "name is required")
}

// Test_UpdateDevicePlainRequest_Validate verifies that errors identify
// the direction and the offending binding.
func Test_UpdateDevicePlainRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output []*commonfb.DevicePipelineT
		message       string
	}{
		{
			name:   "independent budgets and disabled bindings",
			input:  []*commonfb.DevicePipelineT{{Name: "in", Weight: 65535}, {}},
			output: []*commonfb.DevicePipelineT{{Name: "out", Weight: 65535}},
		},
		{
			name:  "before selection with full weight budget",
			input: []*commonfb.DevicePipelineT{{Name: "decap", BeforeSelection: true}, {Name: "in", Weight: 65535}},
		},
		{
			name:    "weighted before selection",
			input:   []*commonfb.DevicePipelineT{{Name: "decap", BeforeSelection: true, Weight: 1}},
			message: "device: input[0] must be first with zero weight to run before selection",
		},
		{
			name:    "second before selection",
			output:  []*commonfb.DevicePipelineT{{Name: "out", Weight: 1}, {Name: "tag", BeforeSelection: true}},
			message: "device: output[1] must be first with zero weight to run before selection",
		},
		{
			name:    "weight beyond the range",
			input:   []*commonfb.DevicePipelineT{{Weight: 65536}},
			message: "device: input[0].weight 65536 must be in range 0..65535",
		},
		{
			name:    "sum beyond the range",
			output:  []*commonfb.DevicePipelineT{{Weight: 65535}, {Weight: 1}},
			message: "device: output weight sum 65536 must be in range 0..65535",
		},
		{
			name:    "weight that would wrap the sum",
			input:   []*commonfb.DevicePipelineT{{Weight: 1}, {Weight: math.MaxUint64}},
			message: "device: input[1].weight 18446744073709551615 must be in range 0..65535",
		},
		{
			name:    "invalid UTF-8 in the second binding",
			output:  []*commonfb.DevicePipelineT{{}, {Name: "\xff"}},
			message: "device: output[1].name must be valid UTF-8",
		},
		{
			name:    "embedded NUL",
			input:   []*commonfb.DevicePipelineT{{Name: "a\x00b"}},
			message: "device: input[0].name must not contain NUL",
		},
		{
			name:    "overlong pipeline name",
			input:   []*commonfb.DevicePipelineT{{Name: strings.Repeat("x", 80)}},
			message: "device: input[0].name must be shorter than 80 bytes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := &commonfb.DeviceT{Input: tc.input, Output: tc.output}
			request := fbtest.Receive(plainfb.NewUpdateDevicePlainRequest("port", device))
			if tc.message == "" {
				require.NoError(t, request.Validate())
			} else {
				require.EqualError(t, request.Validate(), tc.message)
			}
		})
	}
}
