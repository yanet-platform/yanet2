//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"slices"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// newStageHarness publishes a wire output entry on two real workers.
func newStageHarness(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain", "vlan"},
		Modules:     []string{"forward"},
	})
	owner := harness.AttachAgent(t, "stages", uint64(16*datasize.MB))
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "wire"}))
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "wire-out"}))
	harness.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "wire", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "wire-out", Weight: 1}},
	})
	return harness, owner
}

// wireRedirect publishes an input chain that schedules the physical output.
func wireRedirect(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, name string) {
	t.Helper()
	backend := forward.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	handle, err := backend.Update(name, forward.RuleSet{Compiled: []forwardshm.ForwardRule{{
		Target: "port0", Mode: forwardshm.ModeOut, Counter: "forwarded",
	}}})
	require.NoError(t, err)
	harness.RetainConfig(handle.Free)
	harness.WireChain(t, name, name, []cpconfig.ChainModuleConfig{{Type: "forward", Name: name}})
}

// Test_DataplaneStages_RoundAndGenerationValidation verifies that only the opened
// worker and current generation can execute or resume a stage.
func Test_DataplaneStages_RoundAndGenerationValidation(t *testing.T) {
	harness, _ := newStageHarness(t)
	frame := udpFrame(t)
	stage := nativetest.Stage{Output: true}
	_, err := harness.RunOpenStage(stage, frame)
	require.Error(t, err)
	for _, worker := range []int{-1, 2} {
		require.Error(t, harness.BeginRound(worker))
		_, err = harness.RunOpenStage(nativetest.Stage{Worker: worker}, frame)
		require.Error(t, err)
	}
	require.NoError(t, harness.BeginRound(0))
	_, err = harness.RunOpenStage(nativetest.Stage{Worker: 1, Output: true}, frame)
	require.Error(t, err)
	_, err = harness.RunOpenStage(nativetest.Stage{Device: 1}, frame)
	require.Error(t, err)
	for range 2 {
		result, err := harness.RunOpenStage(stage, frame)
		require.NoError(t, err)
		require.Equal(t, [][]byte{frame}, result.Output)
		require.Equal(t, []uint16{0}, result.OutputFlags)
		require.Empty(t, result.Drop)
	}
	_, err = harness.Round(0, 0, frame)
	require.NoError(t, err)
	_, err = harness.RunOpenStage(stage, frame)
	require.Error(t, err)
	require.NoError(t, harness.BeginRound(0))
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "next"}))
	_, err = harness.RunOpenStage(stage, frame)
	require.Error(t, err)
	require.NoError(t, harness.BeginRound(0))
	_, err = harness.RunOpenStage(stage, frame)
	require.NoError(t, err)
	count, err := harness.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)
}

// Test_DataplaneStages_AllocationBudgetBounds verifies that pool limits reject
// values outside their native capacity and can be restored after exhaustion.
func Test_DataplaneStages_AllocationBudgetBounds(t *testing.T) {
	harness, _ := newStageHarness(t)
	for _, budget := range []int{-2, 1025, int(^uint(0) >> 1)} {
		require.Error(t, harness.SetAllocationBudget(budget))
	}
	require.NoError(t, harness.SetAllocationBudget(0))
	require.NoError(t, harness.SetAllocationBudget(-1))
}

// Test_DataplaneStages_InvalidPacketsLeaveRoundUsable verifies that failed raw
// construction frees all preceding inputs without consuming the opened round.
func Test_DataplaneStages_InvalidPacketsLeaveRoundUsable(t *testing.T) {
	harness, _ := newStageHarness(t)
	require.NoError(t, harness.BeginRound(0))
	frame := udpFrame(t)
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{name: "empty raw payload"},
		{name: "truncated ethernet after valid input", payload: []byte{1}},
		{name: "oversized raw payload", payload: make([]byte, 65536)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := harness.RunOpenStage(nativetest.Stage{Output: true}, frame, tc.payload)
			require.Error(t, err)
			require.Nil(t, result)
			count, err := harness.PoolCount()
			require.NoError(t, err)
			require.Zero(t, count)
			result, err = harness.RunOpenStage(nativetest.Stage{Output: true}, frame)
			require.NoError(t, err)
			require.Equal(t, [][]byte{frame}, result.Output)
		})
	}
}

// Test_DataplaneStages_RedirectMatchesOrdinaryRound verifies that a staged input
// runs its scheduled output through the same production dispatch and counters.
func Test_DataplaneStages_RedirectMatchesOrdinaryRound(t *testing.T) {
	harness, owner := newStageHarness(t)
	wireRedirect(t, harness, owner, "redirect")
	harness.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "redirect", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "wire-out", Weight: 1}},
	})
	frame := udpFrame(t)
	ordinary, err := harness.Round(0, 0, frame)
	require.NoError(t, err)
	require.Len(t, ordinary.Output, 1)
	require.Empty(t, ordinary.Drop)
	require.NoError(t, harness.BeginRound(0))
	staged, err := harness.RunOpenStage(nativetest.Stage{}, frame)
	require.NoError(t, err)
	require.Equal(t, [][]byte{ordinary.Output[0]}, staged.Output)
	require.Empty(t, staged.Drop)
	_, err = harness.RunOpenStage(nativetest.Stage{})
	require.NoError(t, err)
	count, err := harness.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)
	harness.RequireModuleCounter(t, zone.ModulePosition{
		Device: "port0", Pipeline: "redirect", Function: "redirect", Chain: "redirect_chain",
		ModuleType: "forward", ModuleName: "redirect",
	}, "rx", 2, uint64(2*len(frame)))
}

// Test_DataplaneStages_LogicalDeviceBeyondPhysicalTopology verifies that a
// published logical entry can run even when its index exceeds the wire ports.
func Test_DataplaneStages_LogicalDeviceBeyondPhysicalTopology(t *testing.T) {
	harness, owner := newStageHarness(t)
	wireRedirect(t, harness, owner, "logical-route")
	logical, err := vlanshm.NewDevice(owner, cpconfig.DeviceConfig{
		Name:   "logical",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "logical-route", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "wire-out", Weight: 1}},
	}, 42)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{logical}, cpconfig.WithDelivery(harness.Deliver)))
	device := publishedDevice(t, harness, "vlan", "logical")
	require.GreaterOrEqual(t, device.Index, uint64(1))
	require.NoError(t, harness.BeginRound(0))
	frame := udpFrame(t)
	result, err := harness.RunOpenStage(nativetest.Stage{Device: uint16(device.Index)}, frame)
	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Output)
	require.Empty(t, result.Drop)
	count, err := harness.PoolCount()
	require.NoError(t, err)
	require.Zero(t, count)
}

// publishedDevice returns the device of the type and name the harness's
// dataplane publishes now, failing the test when there is none.
func publishedDevice(t *testing.T, harness *nativetest.Dataplane, deviceType, name string) zone.Device {
	t.Helper()

	gen, err := harness.Instance().Pin()
	require.NoError(t, err)
	defer gen.Release()
	devices := gen.Devices()
	idx := slices.IndexFunc(devices, func(device zone.Device) bool {
		return device.Type == deviceType && device.Name == name
	})
	require.GreaterOrEqual(t, idx, 0, "%s device %q is not published", deviceType, name)
	return devices[idx]
}
