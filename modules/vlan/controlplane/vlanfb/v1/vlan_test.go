package vlanfb_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
)

// Test_UpdateConfigRequest_InvalidDevices verifies that ambiguous device
// mappings are rejected before publication.
func Test_UpdateConfigRequest_InvalidDevices(t *testing.T) {
	for _, tc := range []struct{ name, device string }{
		{"empty name", ""},
		{"duplicate name", "blue"},
		{"embedded NUL", "red\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := vlanfb.UpdateConfigRequestT{Name: "tag", Devices: []*vlanfb.DeviceTagT{{Device: "blue"}, {Device: tc.device}}}
			builder := flatbuffers.NewBuilder(128)
			builder.Finish(settings.Pack(builder))
			require.Error(t, vlanfb.GetRootAsUpdateConfigRequest(builder.FinishedBytes(), 0).Validate())
		})
	}
}
