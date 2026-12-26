package yanetsnap_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	vlanpb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	pdumppb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumppb/v1"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	ringpb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringpb/v1"
	"github.com/yanet-platform/yanet2/tools/internal/snaptest"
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
		Instance: snaptest.Instance(&ynfb.InstanceInfoT{
			DpModules: []*ynfb.DPModuleInfoT{{Name: "forward"}},
			Devices: []*ynfb.DeviceInfoT{
				{
					Type: "vlan", Name: "vlan100", Index: 0,
					InputPipelines: []*ynfb.DevicePipelineInfoT{{Name: "in", Weight: 1}},
				},
				{
					Type: "trafgen", Name: "tg0", Index: 1,
					InputPipelines: []*ynfb.DevicePipelineInfoT{{Name: "gen", Weight: 1}},
				},
			},
		}),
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
	instance := actual.Instance.UnPack()
	instance.Devices = instance.Devices[1:]
	actual.Instance = snaptest.Instance(instance)
	actual.Devices = actual.Devices[1:]

	require.Equal(t, []string{"device vlan/vlan100 is missing"}, compare(expected, actual, true))
	require.Equal(t, []string{"device vlan/vlan100 is not in the snapshot"}, compare(actual, expected, true))

	// A generator goes the same way, its frames included.
	expected, actual = capturedSnapshot(), capturedSnapshot()
	instance = actual.Instance.UnPack()
	instance.Devices = instance.Devices[:1]
	actual.Instance = snaptest.Instance(instance)
	actual.Devices = actual.Devices[:1]
	actual.Frames = nil
	require.Equal(t, []string{"device trafgen/tg0 is missing"}, compare(expected, actual, true))
}

// Test_Compare_NamesWhatTheRegistriesHold verifies that an object the
// registry of one snapshot names takes part in the comparison whether its
// read succeeded or not: a config, a function or a pipeline the other
// snapshot lacks is reported, and so is one nothing vouches for because a
// read failed.
func Test_Compare_NamesWhatTheRegistriesHold(t *testing.T) {
	lacks := func() *yanetsnap.Snapshot {
		return &yanetsnap.Snapshot{Instance: snaptest.Instance(&ynfb.InstanceInfoT{})}
	}
	cases := []struct {
		name   string
		object string
		holds  func() *yanetsnap.Snapshot
		unread func() *yanetsnap.Snapshot
	}{
		{
			name:   "config",
			object: "config forward/forward0",
			holds: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{CpConfigs: []*ynfb.CPConfigInfoT{{Type: "forward", Name: "forward0"}}}),
					Configs:  []yanetsnap.Config{{Type: "forward", Name: "forward0", Response: &forwardpb.ShowConfigResponse{}}},
				}
			},
			unread: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{CpConfigs: []*ynfb.CPConfigInfoT{{Type: "forward", Name: "forward0"}}}),
				}
			},
		},
		{
			name:   "function",
			object: "function fn:route",
			holds: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{Functions: []*ynfb.FunctionInfoT{{Name: "fn:route"}}}),
					Functions: []*ynfb.UpdateFunctionRequest{
						ynfb.NewFunctionUpdate(&ynfb.FunctionT{Id: &commonfb.FunctionIdT{Name: "fn:route"}}),
					},
				}
			},
			unread: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{Functions: []*ynfb.FunctionInfoT{{Name: "fn:route"}}}),
				}
			},
		},
		{
			name:   "pipeline",
			object: "pipeline in",
			holds: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance:  snaptest.Instance(&ynfb.InstanceInfoT{Pipelines: []*ynfb.PipelineInfoT{{Name: "in"}}}),
					Pipelines: []*ynpb.Pipeline{{Id: &commonpb.PipelineId{Name: "in"}}},
				}
			},
			unread: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{Pipelines: []*ynfb.PipelineInfoT{{Name: "in"}}}),
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, messages := range []bool{false, true} {
				require.Equal(t, []string{tc.object + " is missing"}, compare(tc.holds(), lacks(), messages))
				require.Equal(t, []string{tc.object + " is not in the snapshot"}, compare(lacks(), tc.holds(), messages))
			}
			require.Empty(t, compare(tc.unread(), tc.holds(), false), "by names alone both hold the object")
			require.Equal(t, []string{tc.object + " was not captured"}, compare(tc.unread(), tc.holds(), true))
			require.Equal(t, []string{tc.object + " could not be read from the target"}, compare(tc.holds(), tc.unread(), true))
		})
	}
}

// Test_Compare_ReportsAnObjectOneSideCouldNotRead verifies that a map or
// a ring whose read failed takes part in the comparison by its name
// alone: the target holds one the snapshot does not name, it lacks one
// the snapshot could not read, and one both name is reported as unread
// on the side that could not read it. A capture that could not list a
// class says nothing of what the other side holds.
func Test_Compare_ReportsAnObjectOneSideCouldNotRead(t *testing.T) {
	cases := []struct {
		name   string
		object string
		class  string
		read   func() *yanetsnap.Snapshot
		unread func() *yanetsnap.Snapshot
	}{
		{
			name:   "a map",
			object: "fwstate map fw9",
			class:  yanetsnap.ClassMaps,
			read: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{}),
					Maps: []yanetsnap.Map{{
						Name: "fw9", Kind: fwstatemappb.Kind_V4,
						Stats: &fwstatemappb.GetMapStatsResponse{Stats: &fwstatemappb.MapStats{IndexSize: 1024}},
					}},
				}
			},
			unread: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{}),
					Manifest: yanetsnap.Manifest{Files: []yanetsnap.Entry{{
						Kind: yanetsnap.KindMap, Name: "fw9", Path: "objects/fwstatemap/fw9.json",
						Error: "fwstate map fw9: away",
					}}},
				}
			},
		},
		{
			name:   "a ring",
			object: "ring r9",
			class:  yanetsnap.ClassRings,
			read: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{}),
					Rings:    []*ringpb.RingInfo{{Name: "r9", Capacity: 4096}},
				}
			},
			unread: func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance: snaptest.Instance(&ynfb.InstanceInfoT{}),
					Manifest: yanetsnap.Manifest{Files: []yanetsnap.Entry{{
						Kind: yanetsnap.KindRing, Name: "r9", Path: "objects/ring/r9.json",
						Error: "ring r9: away",
					}}},
				}
			},
		},
	}
	namesNone := func() *yanetsnap.Snapshot {
		return &yanetsnap.Snapshot{Instance: snaptest.Instance(&ynfb.InstanceInfoT{})}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, []string{tc.object + " is not in the snapshot"}, compare(namesNone(), tc.unread(), true))
			require.Equal(t, []string{tc.object + " is missing"}, compare(tc.unread(), namesNone(), true))
			require.Equal(t, []string{tc.object + " was not captured"}, compare(tc.unread(), tc.read(), true))
			require.Equal(t, []string{tc.object + " was not captured"}, compare(tc.unread(), tc.unread(), true))
			require.Equal(t, []string{tc.object + " could not be read from the target"}, compare(tc.read(), tc.unread(), true))

			// A capture that could not list the class says nothing of what
			// the other side holds: the listing alone is reported.
			unlisted := func() *yanetsnap.Snapshot {
				return &yanetsnap.Snapshot{
					Instance:      snaptest.Instance(&ynfb.InstanceInfoT{}),
					ListingMisses: []yanetsnap.ListingMiss{{Class: tc.class, Reason: "away"}},
				}
			}
			require.Equal(t, []string{tc.class + " were not captured: away"}, compare(unlisted(), tc.unread(), true))
			require.Equal(t, []string{tc.class + " could not be listed on the target: away"}, compare(tc.unread(), unlisted(), true))
		})
	}
}

// Test_Compare_IgnoresTheOrderOfRulesThatHaveNone verifies that the
// prefixes of a config of multipoint labels are compared whatever their
// order, as the module expands them out of a map, that the nexthops of one
// prefix keep theirs, as the dataplane selects among them by it, and that a
// rule that differs is still reported.
func Test_Compare_IgnoresTheOrderOfRulesThatHaveNone(t *testing.T) {
	rule := func(network string, label uint32) *routemplspb.Rule {
		prefix, err := commonpb.NewIPPrefixFromPrefix(netip.MustParsePrefix(network))
		require.NoError(t, err)
		return &routemplspb.Rule{Prefix: prefix, Nexthop: &routemplspb.NextHop{Label: label}}
	}
	config := func(rules ...*routemplspb.Rule) *yanetsnap.Snapshot {
		return &yanetsnap.Snapshot{
			Instance: snaptest.Instance(&ynfb.InstanceInfoT{CpConfigs: []*ynfb.CPConfigInfoT{{Type: "route-mpls", Name: "m0"}}}),
			Configs: []yanetsnap.Config{{
				Type: "route-mpls", Name: "m0",
				Response: &routemplspb.ShowConfigResponse{Name: "m0", Rules: rules},
			}},
		}
	}
	first, second := rule("10.0.0.0/24", 100), rule("10.0.1.0/24", 200)

	require.Empty(t, compare(config(first, second), config(second, first), true))
	require.Equal(t, []string{"config route-mpls/m0 differs"},
		compare(config(first, second), config(second, rule("10.0.0.0/24", 300)), true))

	// The prefixes may change places around their nexthops; the nexthops of
	// one prefix may not, as two reads that spell one through another
	// nexthop first hold another configuration.
	third, fourth := rule("10.0.2.0/24", 300), rule("10.0.2.0/24", 400)
	require.Empty(t, compare(config(first, third, fourth), config(third, fourth, first), true),
		"the prefixes change places, their nexthops with them")
	require.Equal(t, []string{"config route-mpls/m0 differs"},
		compare(config(first, third, fourth), config(first, fourth, third), true))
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
		Instance: snaptest.Instance(&ynfb.InstanceInfoT{
			CpConfigs: []*ynfb.CPConfigInfoT{{Type: "pdump", Name: "capture0"}},
		}),
		Configs: []yanetsnap.Config{{
			Type: "pdump", Name: "capture0", Response: &pdumppb.ShowConfigResponse{},
		}},
	}
	withoutConfig := &yanetsnap.Snapshot{Instance: snaptest.Instance(&ynfb.InstanceInfoT{})}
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
	bound := &ynfb.DeviceInfoT{
		Type: "vlan", Name: "vlan100",
		InputPipelines: []*ynfb.DevicePipelineInfoT{{Name: "in", Weight: 1}},
	}
	expected := snaptest.Instance(&ynfb.InstanceInfoT{Devices: []*ynfb.DeviceInfoT{bound, {Type: "plain", Name: "port0"}}})
	cases := []struct {
		name   string
		device *ynfb.DeviceInfoT
		want   []string
	}{
		{
			name:   "same type and bindings",
			device: bound,
			want:   []string{},
		},
		{
			name: "other weight",
			device: &ynfb.DeviceInfoT{
				Type: "vlan", Name: "vlan100",
				InputPipelines: []*ynfb.DevicePipelineInfoT{{Name: "in", Weight: 2}},
			},
			want: []string{"device vlan/vlan100 differs: snapshot vlan in [in:1] out [], target vlan in [in:2] out []"},
		},
		{
			name:   "other type",
			device: &ynfb.DeviceInfoT{Type: "vxlan", Name: "vlan100"},
			want:   []string{"device vlan/vlan100 differs: snapshot vlan in [in:1] out [], target vxlan in [] out []"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := snaptest.Instance(&ynfb.InstanceInfoT{Devices: []*ynfb.DeviceInfoT{tc.device, {Type: "plain", Name: "port0"}}})
			require.Equal(t, tc.want, yanetsnap.CompareRegistries(expected, actual, nil))
		})
	}

	// A device one instance lacks is reported by the instance that holds
	// it, whichever side that is.
	onlyBound := snaptest.Instance(&ynfb.InstanceInfoT{Devices: []*ynfb.DeviceInfoT{bound}})
	require.Equal(t, []string{"device plain/port0 is missing"},
		yanetsnap.CompareRegistries(expected, onlyBound, nil))
	require.Equal(t, []string{"device plain/port0 is not in the snapshot"},
		yanetsnap.CompareRegistries(onlyBound, expected, nil))
}
