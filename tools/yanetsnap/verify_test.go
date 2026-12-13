package yanetsnap_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	vlanpb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	pdumppb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumppb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// capturedSnapshot is a snapshot of a small configuration as a capture
// holds it: a device of a VLAN, a generator with its frames and a state
// table, each beside the message its read returned.
//
// Every call builds its own messages, so a test may change one side of a
// comparison without touching the other.
func capturedSnapshot() *yanetsnap.Snapshot {
	return &yanetsnap.Snapshot{
		Instance: &ynpb.InstanceInfo{
			DpModules: []*ynpb.DPModuleInfo{{Name: "acl"}},
			Devices: []*ynpb.DeviceInfo{
				{
					Type: "vlan", Name: "vlan100", Index: 0,
					InputPipelines: []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 1}},
				},
				{
					Type: "trafgen", Name: "tg0", Index: 1,
					InputPipelines: []*ynpb.DevicePipelineInfo{{Name: "gen", Weight: 1}},
				},
			},
		},
		Devices: []yanetsnap.Device{
			{
				Type: "vlan", Name: "vlan100",
				Response: &vlanpb.ShowDeviceVlanResponse{
					Vlan: 100,
					Device: &commonpb.Device{
						Input: []*commonpb.DevicePipeline{{Name: "in", Weight: 1}},
					},
				},
			},
			{
				Type: "trafgen", Name: "tg0",
				Response: &trafgenpb.ShowConfigResponse{RatePps: 1000, FrameCount: 2, TotalBytes: 2},
			},
		},
		Frames: []yanetsnap.Frames{{
			Type: "trafgen", Name: "tg0",
			Response: &trafgenpb.ShowPacketsResponse{Packets: [][]byte{{1}, {2}}},
		}},
		Maps: []yanetsnap.Map{{
			Name: "fw4",
			Kind: fwstatemappb.Kind_V4,
			Stats: &fwstatemappb.GetMapStatsResponse{
				Stats: &fwstatemappb.MapStats{IndexSize: 1024, ExtraBucketCount: 64},
			},
		}},
	}
}

// vlanOf returns the message the capture holds for the device of the
// VLAN, which the test may then change.
func vlanOf(snapshot *yanetsnap.Snapshot) *vlanpb.ShowDeviceVlanResponse {
	return snapshot.DeviceResponse("vlan", "vlan100").(*vlanpb.ShowDeviceVlanResponse)
}

// generatorOf returns the message the capture holds for the configuration
// of the generator, which the test may then change.
func generatorOf(snapshot *yanetsnap.Snapshot) *trafgenpb.ShowConfigResponse {
	return snapshot.DeviceResponse("trafgen", "tg0").(*trafgenpb.ShowConfigResponse)
}

// compare reports how two snapshots differ with the messages on or off.
func compare(expected, actual *yanetsnap.Snapshot, messages bool) []string {
	return yanetsnap.Compare(expected, actual, yanetsnap.CompareOptions{Messages: messages})
}

// Test_Compare_ReportsWhatDiffers verifies that the comparison of whole
// messages reports every difference a read can show, where names and
// bindings show none of them: another VLAN of a device, another rate or
// other frames of a generator, and another sizing of a table. A message
// one side does not hold is a difference of its own.
func Test_Compare_ReportsWhatDiffers(t *testing.T) {
	cases := []struct {
		name     string
		messages bool
		change   func(expected, actual *yanetsnap.Snapshot)
		want     []string
	}{
		{
			name:     "another VLAN of the device",
			messages: true,
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				vlanOf(actual).Vlan = 999
			},
			want: []string{"device vlan/vlan100 differs"},
		},
		{
			name: "another VLAN of the device, names and bindings alone",
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				vlanOf(actual).Vlan = 999
			},
			want: []string{},
		},
		{
			name:     "another rate of the generator",
			messages: true,
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				generatorOf(actual).RatePps = 0
			},
			want: []string{"device trafgen/tg0 differs"},
		},
		{
			name:     "other frames of the generator",
			messages: true,
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				actual.Frames[0].Response.(*trafgenpb.ShowPacketsResponse).Packets = [][]byte{{1}}
			},
			want: []string{"frames trafgen/tg0 differs"},
		},
		{
			name:     "another sizing of the table",
			messages: true,
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				actual.Maps[0].Stats.Stats.IndexSize = 2048
			},
			want: []string{"fwstate map fw4 differs: snapshot V4/1024/64, target V4/2048/64"},
		},
		{
			name: "another sizing of the table, kind alone",
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				actual.Maps[0].Stats.Stats.IndexSize = 2048
			},
			want: []string{},
		},
		{
			name:     "a read the capture missed",
			messages: true,
			change: func(expected, _ *yanetsnap.Snapshot) {
				expected.Devices[0].Response = nil
			},
			want: []string{"device vlan/vlan100 was not captured"},
		},
		{
			name:     "a read the target refused",
			messages: true,
			change: func(_ *yanetsnap.Snapshot, actual *yanetsnap.Snapshot) {
				actual.Devices[0].Response = nil
			},
			want: []string{"device vlan/vlan100 could not be read from the target"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expected, actual := capturedSnapshot(), capturedSnapshot()
			tc.change(expected, actual)

			require.Equal(t, tc.want, compare(expected, actual, tc.messages))
		})
	}
}

// Test_Compare_ReportsADeviceOneInstanceLacksOnce verifies that a device
// the target lacks, or holds beyond the snapshot, is reported once, by its
// bindings, and not again as a message there is nothing to compare with.
func Test_Compare_ReportsADeviceOneInstanceLacksOnce(t *testing.T) {
	expected, actual := capturedSnapshot(), capturedSnapshot()

	// The target holds neither the device of the VLAN nor its messages.
	actual.Instance.Devices = actual.Instance.Devices[1:]
	actual.Devices = actual.Devices[1:]

	require.Equal(t, []string{"device vlan/vlan100 is missing"}, compare(expected, actual, true))
	require.Equal(t, []string{"device vlan/vlan100 is not in the snapshot"}, compare(actual, expected, true))
}

// Test_Compare_ReportsNothingForTheSameCapture verifies that a capture of
// a configuration equals another capture of it, by messages or by names.
func Test_Compare_ReportsNothingForTheSameCapture(t *testing.T) {
	for _, messages := range []bool{false, true} {
		require.Empty(t, compare(capturedSnapshot(), capturedSnapshot(), messages))
	}
}

// Test_Compare_Except_LeavesObjectsOut verifies that an object named in
// the exception is left out on both sides, by the registries and by the
// messages: what a replay reports as not replayed is not reported again,
// whether the target lacks it or holds it beyond the snapshot.
func Test_Compare_Except_LeavesObjectsOut(t *testing.T) {
	// The object is a config the registries name and the capture holds.
	withConfig := &yanetsnap.Snapshot{
		Instance: &ynpb.InstanceInfo{
			CpConfigs: []*ynpb.CPConfigInfo{{Type: "pdump", Name: "capture0"}},
		},
		Configs: []yanetsnap.Config{{
			Type: "pdump", Name: "capture0", Response: &pdumppb.ShowConfigResponse{},
		}},
	}
	withoutConfig := &yanetsnap.Snapshot{Instance: &ynpb.InstanceInfo{}}
	except := map[string]bool{"config pdump/capture0": true}

	missing := []string{"config pdump/capture0 is missing"}
	beyond := []string{"config pdump/capture0 is not in the snapshot"}
	for _, messages := range []bool{false, true} {
		require.Equal(t, missing, compare(withConfig, withoutConfig, messages))
		require.Equal(t, beyond, compare(withoutConfig, withConfig, messages))

		options := yanetsnap.CompareOptions{Messages: messages, Except: except}
		require.Empty(t, yanetsnap.Compare(withConfig, withoutConfig, options))
		require.Empty(t, yanetsnap.Compare(withoutConfig, withConfig, options))
	}

	require.Equal(t, missing, yanetsnap.CompareRegistries(withConfig.Instance, withoutConfig.Instance, nil))
	require.Empty(t, yanetsnap.CompareRegistries(withConfig.Instance, withoutConfig.Instance, except))
	require.Empty(t, yanetsnap.CompareRegistries(withoutConfig.Instance, withConfig.Instance, except))
}

// Test_CompareRegistries_ReportsDeviceDifferences verifies that the
// registries of two instances are compared by the devices a side misses
// and by the type and the bindings of those both hold.
func Test_CompareRegistries_ReportsDeviceDifferences(t *testing.T) {
	bound := &ynpb.DeviceInfo{
		Type: "vlan", Name: "vlan100",
		InputPipelines: []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 1}},
	}
	expected := &ynpb.InstanceInfo{Devices: []*ynpb.DeviceInfo{bound, {Type: "plain", Name: "port0"}}}
	cases := []struct {
		name   string
		device *ynpb.DeviceInfo
		want   []string
	}{
		{
			name:   "same type and bindings",
			device: proto.Clone(bound).(*ynpb.DeviceInfo),
			want:   []string{},
		},
		{
			name: "other weight",
			device: &ynpb.DeviceInfo{
				Type: "vlan", Name: "vlan100",
				InputPipelines: []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 2}},
			},
			want: []string{"device vlan/vlan100 differs: snapshot vlan in [in:1] out [], target vlan in [in:2] out []"},
		},
		{
			name:   "other type",
			device: &ynpb.DeviceInfo{Type: "vxlan", Name: "vlan100"},
			want:   []string{"device vlan/vlan100 differs: snapshot vlan in [in:1] out [], target vxlan in [] out []"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := &ynpb.InstanceInfo{Devices: []*ynpb.DeviceInfo{tc.device, {Type: "plain", Name: "port0"}}}
			require.Equal(t, tc.want, yanetsnap.CompareRegistries(expected, actual, nil))
		})
	}

	// A device one instance lacks is reported by the instance that holds
	// it, whichever side that is.
	onlyBound := &ynpb.InstanceInfo{Devices: []*ynpb.DeviceInfo{bound}}
	require.Equal(t, []string{"device plain/port0 is missing"},
		yanetsnap.CompareRegistries(expected, onlyBound, nil))
	require.Equal(t, []string{"device plain/port0 is not in the snapshot"},
		yanetsnap.CompareRegistries(onlyBound, expected, nil))
}
