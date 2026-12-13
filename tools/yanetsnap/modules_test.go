package yanetsnap_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	vlanpb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	fwstatepb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Test_WriteRequest_CopiesWhatTheReadHolds verifies that a write carries
// every member its read returned and the name of the object, so what the
// dataplane compiles is what the gateway was captured holding.
func Test_WriteRequest_CopiesWhatTheReadHolds(t *testing.T) {
	bindings := &commonpb.Device{Input: []*commonpb.DevicePipeline{{Name: "in", Weight: 1}}}
	response := &vlanpb.ShowDeviceVlanResponse{Device: bindings, Vlan: 100}

	request, err := yanetsnap.WriteRequest(response, &vlanpb.UpdateDeviceVlanRequest{}, "name", "vlan100")
	require.NoError(t, err)
	written, ok := request.(*vlanpb.UpdateDeviceVlanRequest)
	require.True(t, ok)
	expected := &vlanpb.UpdateDeviceVlanRequest{Name: "vlan100", Device: bindings, Vlan: 100}
	require.Equal(t, expected.String(), written.String())
}

// Test_WriteRequest_SetsALinkTheReadLeavesOut verifies that a field the
// write takes with a presence is written whatever the read holds: a
// stateful firewall captured with no table of one family is replayed with
// that family unlinked, not with the link the target came with.
func Test_WriteRequest_SetsALinkTheReadLeavesOut(t *testing.T) {
	response := &fwstatepb.ShowConfigResponse{Name: "fw0", MapNameV6: "fw6"}

	request, err := yanetsnap.WriteRequest(response, &fwstatepb.UpdateConfigRequest{}, "name", "fw0")
	require.NoError(t, err)
	written, ok := request.(*fwstatepb.UpdateConfigRequest)
	require.True(t, ok)
	require.Equal(t, new(""), written.MapNameV4)
	require.Equal(t, new("fw6"), written.MapNameV6)
}

// Test_WriteRequest_RefusesAFieldOfAnotherShape verifies that a field the
// read and the write shape differently refuses the replay: copied, it
// would publish something else than what was captured, and left out, the
// target would keep its own value of it.
func Test_WriteRequest_RefusesAFieldOfAnotherShape(t *testing.T) {
	cases := []struct {
		name      string
		response  proto.Message
		request   proto.Message
		wantError string
	}{
		{
			name:     "message of another type",
			response: &commonpb.IPv4Network{},
			request:  &commonpb.IPv6Network{},
			wantError: "the read returns addr as message common.commonpb.v1.IPv4Address " +
				"and the write takes message common.commonpb.v1.IPv6Address",
		},
		{
			name:     "enum of another type",
			response: &aclpb.Action{},
			request:  &fwstatemappb.CreateMapRequest{},
			wantError: "the read returns kind as enum modules.acl.controlplane.aclpb.v1.ActionKind " +
				"and the write takes enum objects.fwstate.controlplane.fwstatemappb.v1.Kind",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := yanetsnap.WriteRequest(tc.response, tc.request, "", "")
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

// Test_WriteRequest_RefusesANameFieldTheWriteLacks verifies that a write
// with no field to bind the name of the object to is refused, instead of
// being sent unnamed.
func Test_WriteRequest_RefusesANameFieldTheWriteLacks(t *testing.T) {
	_, err := yanetsnap.WriteRequest(
		&vlanpb.ShowDeviceVlanResponse{},
		&plainpb.ShowDevicePlainResponse{},
		"name",
		"vlan100",
	)
	require.ErrorContains(t, err, `the write has no "name" field to bind the name to`)
}
