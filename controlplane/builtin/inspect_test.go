package builtin_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// newInspectHarness builds a one-instance in-process dataplane with a
// predefined plain device and registers its teardown.
func newInspectHarness(t *testing.T) *dataplaneut.Harness {
	t.Helper()
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(datasize.MB * 32),
		DPMemory:      uint64(datasize.MB * 4),
		WorkerCount:   1,
		Devices:       []string{"d0"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	return harness
}

// Test_Inspect_Inspect_ReportsDevicesWithPipelines verifies that the
// inspection lists every device the dataplane publishes in registry order,
// each with its index and the weighted pipelines of its input and output.
func Test_Inspect_Inspect_ReportsDevicesWithPipelines(t *testing.T) {
	harness := newInspectHarness(t)
	shm := harness.SharedMemory()
	agent, err := shm.AgentAttach("plain", 0, datasize.MB*4)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "in"}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "out"}))
	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "extra",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 3}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	svc := builtin.NewInspect(0, shm, harness.NativeInstance(t))

	response, err := svc.Inspect(t.Context(), &ynpb.InspectRequest{})
	require.NoError(t, err)

	want := []*ynpb.DeviceInfo{
		{
			Type:            "plain",
			Name:            "d0",
			Index:           0,
			InputPipelines:  []*ynpb.DevicePipelineInfo{},
			OutputPipelines: []*ynpb.DevicePipelineInfo{},
		},
		{
			Type:            "plain",
			Name:            "extra",
			Index:           1,
			InputPipelines:  []*ynpb.DevicePipelineInfo{{Name: "in", Weight: 3}},
			OutputPipelines: []*ynpb.DevicePipelineInfo{{Name: "out", Weight: 1}},
		},
	}
	devices := response.GetInstanceInfo().GetDevices()
	require.Len(t, devices, len(want))
	for idx := range want {
		require.True(t, proto.Equal(want[idx], devices[idx]), "device %d: %v", idx, devices[idx])
	}
}
