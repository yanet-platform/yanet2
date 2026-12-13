package yanetsnap_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Test_Restore_LeavesADeviceWithoutACapturedConfiguration verifies that a
// device the instance description names and the capture holds no
// configuration for is reported as not replayed and is not written: a
// device bound to nothing is another configuration than the one captured.
func Test_Restore_LeavesADeviceWithoutACapturedConfiguration(t *testing.T) {
	// The port is captured as binding a pipeline, but its configuration
	// was missed, so nothing says which one.
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		Devices: []*ynpb.DeviceInfo{{
			Type: "plain", Name: "port0", Index: 0,
			InputPipelines: []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 1}},
		}},
	}}
	snapshot := writeSnapshot(t, instance, nil)

	report, err := snapshot.Restore(t.Context(), dialFake(t, instance), yanetsnap.RestoreOptions{})

	require.NoError(t, err)
	require.Equal(t, []string{"device plain/port0: the capture holds no configuration"}, report.Unsupported)
	// The fake gateway writes nothing: a write would have failed.
	require.Empty(t, report.Failures)
	require.Zero(t, report.Applied)
}

// Test_Restore_LeavesAGeneratorWithoutCapturedFrames verifies that a
// traffic generator whose frames the capture missed is reported as not
// replayed with the reason and is not written: bound without its frames,
// it would run another traffic than the one captured.
func Test_Restore_LeavesAGeneratorWithoutCapturedFrames(t *testing.T) {
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		Devices: []*ynpb.DeviceInfo{{Type: "trafgen", Name: "tg0", Index: 0}},
	}}
	reason := "the gateway returns only the first frames of the generator"
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindDevice, Type: "trafgen", Name: "tg0", Path: "devices/trafgen/tg0.json",
		}, &trafgenpb.ShowConfigResponse{RatePps: 1000}))
		writer.Fail(yanetsnap.Entry{
			Kind: yanetsnap.KindFrames, Type: "trafgen", Name: "tg0", Path: "frames/trafgen/tg0.json",
		}, errors.New(reason))
	})

	report, err := snapshot.Restore(t.Context(), dialFake(t, instance), yanetsnap.RestoreOptions{})

	require.NoError(t, err)
	require.Equal(t, []string{"device trafgen/tg0: the capture holds no frames: " + reason}, report.Unsupported)
	require.Empty(t, report.Failures)
	require.Zero(t, report.Applied)
}

// Test_Restore_ReplaysAGeneratorHoldingNoFrame verifies that a generator
// the capture read as holding no frame is written with its rate: an empty
// read is a captured state, where a missed one leaves the generator out.
func Test_Restore_ReplaysAGeneratorHoldingNoFrame(t *testing.T) {
	instance := &ynpb.InspectResponse{InstanceInfo: &ynpb.InstanceInfo{
		Devices: []*ynpb.DeviceInfo{{Type: "trafgen", Name: "tg0", Index: 0}},
	}}
	snapshot := writeSnapshot(t, instance, func(writer *yanetsnap.Writer) {
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindDevice, Type: "trafgen", Name: "tg0", Path: "devices/trafgen/tg0.json",
		}, &trafgenpb.ShowConfigResponse{RatePps: 1000}))
		require.NoError(t, writer.Capture(yanetsnap.Entry{
			Kind: yanetsnap.KindFrames, Type: "trafgen", Name: "tg0", Path: "frames/trafgen/tg0.json",
		}, &trafgenpb.ShowPacketsResponse{}))
	})

	report, err := snapshot.Restore(t.Context(), dialFake(t, instance), yanetsnap.RestoreOptions{})

	// The generator is written, and the fake gateway serves no service to
	// write it with.
	require.Error(t, err)
	require.Empty(t, report.Unsupported)
	require.Len(t, report.Failures, 1)
	require.Equal(t, "devices", report.Failures[0].Section)
	require.Equal(t, "trafgen/tg0", report.Failures[0].Object)
}

// writeSnapshot writes the snapshot of an instance description into a
// fresh directory, lets the test add messages and misses, finishes the
// manifest and loads the snapshot.
func writeSnapshot(
	t *testing.T,
	instance *ynpb.InspectResponse,
	add func(*yanetsnap.Writer),
) *yanetsnap.Snapshot {
	t.Helper()

	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "test")
	require.NoError(t, err)
	instanceEntry := yanetsnap.Entry{Kind: yanetsnap.KindInstance, Path: "instance.json"}
	require.NoError(t, writer.Capture(instanceEntry, instance))
	if add != nil {
		add(writer)
	}
	_, err = writer.Finish()
	require.NoError(t, err)
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	return snapshot
}
