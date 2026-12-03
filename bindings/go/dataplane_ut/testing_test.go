package dataplaneut_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Harness_UpdatePlainDevices_PublishesDevices verifies that the plain
// devices the harness builds for an attached agent are published to its
// workers with their pipelines, returned in the order given.
func Test_Harness_UpdatePlainDevices_PublishesDevices(t *testing.T) {
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(32 * datasize.MB),
		DPMemory:      uint64(datasize.MB),
		WorkerCount:   1,
		Devices:       []string{"port0"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	attached, err := harness.SharedMemory().AgentAttach("devices", 0, 2*datasize.MB)
	require.NoError(t, err)
	instance := harness.NativeInstance(t)
	err = cpconfig.UpdatePipelines(
		instance,
		[]cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}},
		cpconfig.WithDelivery(harness.NativeDelivery(t)),
	)
	require.NoError(t, err)

	devices := harness.UpdatePlainDevices(t, attached,
		cpconfig.DeviceConfig{
			Name:   "port0",
			Input:  []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 2}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
		},
		cpconfig.DeviceConfig{Name: "virt", Input: []cpconfig.DevicePipelineConfig{{Name: "in", Weight: 1}}},
	)

	require.Len(t, devices, 2)
	require.Equal(t, "port0", shm.String(devices[0].Name[:]))
	require.Equal(t, "virt", shm.String(devices[1].Name[:]))
	pinned, err := instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()
	require.Equal(t, []zone.Device{
		{
			Type:   "plain",
			Name:   "port0",
			Input:  []zone.DevicePipeline{{Name: "in", Weight: 2}},
			Output: []zone.DevicePipeline{{Name: "out", Weight: 1}},
		},
		{
			Type:   "plain",
			Name:   "virt",
			Index:  1,
			Input:  []zone.DevicePipeline{{Name: "in", Weight: 1}},
			Output: []zone.DevicePipeline{},
		},
	}, pinned.Devices())
	published, err := harness.PublishedExecutionContext(0)
	require.NoError(t, err)
	assigned, err := harness.WorkerExecutionContext(0)
	require.NoError(t, err)
	require.Equal(t, published, assigned, "the worker runs the published generation")
}
