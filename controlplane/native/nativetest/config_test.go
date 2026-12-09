//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// failureRecorder is a test that records a failure in place of failing the
// real one, which it embeds for what the checks do not call.
//
// A fatal failure stops the goroutine, as it stops a test.
type failureRecorder struct {
	testing.TB
	failed bool
}

func (m *failureRecorder) Helper() {}

func (m *failureRecorder) Errorf(string, ...any) { m.failed = true }

func (m *failureRecorder) FailNow() {
	m.failed = true
	runtime.Goexit()
}

// recordFailure runs the body in a goroutine of its own, as a test runs,
// and reports whether it failed.
func recordFailure(t *testing.T, body func(tb testing.TB)) bool {
	recorder := &failureRecorder{TB: t}
	var group errgroup.Group
	group.Go(func() error {
		body(recorder)
		return nil
	})
	require.NoError(t, group.Wait())
	return recorder.failed
}

// Test_WireInput_InvalidTopologyPreservesGeneration verifies that a reserved
// pipeline name or a foreign owner is refused before publication.
func Test_WireInput_InvalidTopologyPreservesGeneration(t *testing.T) {
	dataplane, owner := newDataplane(t)
	_, other := newDataplane(t)
	before, err := dataplane.Instance().PublishedGeneration()
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		input string
		owner *agent.Agent
	}{
		{"reserved output name", "dummy", owner},
		{"owner from another dataplane", "input", other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := recordFailure(t, func(tb testing.TB) {
				dataplane.WireInput(tb, tc.owner, "port0", tc.input, nil)
			})
			require.True(t, failed)
			after, err := dataplane.Instance().PublishedGeneration()
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// Test_RetainConfig_SubtestReplacement verifies that the first config can be
// freed after the subtest that published it ends and another replaces it.
func Test_RetainConfig_SubtestReplacement(t *testing.T) {
	var released bool
	t.Run("dataplane owner", func(t *testing.T) {
		dataplane, owner := newDataplane(t)
		publish := func(t *testing.T) *layout.CpModule {
			t.Helper()
			module, err := cpconfig.NewBlackhole(owner, "sink")
			require.NoError(t, err)
			require.NoError(t, cpconfig.UpdateModules(
				dataplane.Instance(), []*layout.CpModule{module}, cpconfig.WithDelivery(dataplane.Deliver),
			))
			return module
		}
		t.Run("first publisher", func(t *testing.T) {
			first := publish(t)
			dataplane.RetainConfig(func() error {
				err := cpconfig.FreeBlackhole(first)
				released = err == nil
				return err
			})
		})
		current := publish(t)
		dataplane.RetainConfig(func() error { return cpconfig.FreeBlackhole(current) })
	})
	require.True(t, released)
}

// Test_Dataplane_UpdatePlainDevices_PublishesDevices verifies that the plain
// devices the harness builds for an attached agent are published to its
// workers with their pipelines, returned in the order given.
func Test_Dataplane_UpdatePlainDevices_PublishesDevices(t *testing.T) {
	harness, owner := newDataplane(t)
	instance := harness.Instance()
	err := cpconfig.UpdatePipelines(
		instance,
		[]cpconfig.PipelineConfig{{Name: "in"}, {Name: "out"}},
		cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)

	devices := harness.UpdatePlainDevices(t, owner,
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
	workers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
	contexts := unsafe.Slice(pinned.Gen.ConfigGenEctxs.Get(), pinned.Gen.ConfigGenEctxCount)
	require.Len(t, workers, 2)
	require.Len(t, contexts, len(workers))
	for idx := range workers {
		published := contexts[idx].Get()
		require.NotNil(t, published)
		require.Same(t, published, workers[idx].Get().ConfigGenEctx.Load(), "worker %d", idx)
	}
}
