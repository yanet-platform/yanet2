//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"syscall"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// newStageHarness publishes a wire output entry on two real workers.
func newStageHarness(t *testing.T) (*nativetest.Dataplane, *agent.Agent) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		Workers: 2,
		Devices: []string{"port0"},
		Modules: []string{"forward"},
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
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0", Mode: forwardshm.ModeOut, Counter: "forwarded",
	}}})
	require.NoError(t, err)
	harness.RetainConfig(handle.Free)
	harness.WireChain(t, name, name, []cpconfig.ChainModuleConfig{{Type: "forward", Name: name}})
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

// Test_DataplaneStages_RefusesSurplusPacketLengths verifies that a stage with
// more packet lengths than frames is refused.
func Test_DataplaneStages_RefusesSurplusPacketLengths(t *testing.T) {
	harness, _ := newStageHarness(t)
	_, err := harness.RunStage(nativetest.Stage{PacketLengths: []uint32{100, 200}}, udpFrame(t))
	require.ErrorIs(t, err, nativetest.ErrRefused)
	require.ErrorIs(t, err, syscall.EINVAL)
}
