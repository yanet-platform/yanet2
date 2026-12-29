package vlan_test

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	vlan "github.com/yanet-platform/yanet2/modules/vlan/controlplane"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
)

func setupVLAN(t testing.TB) (*nativetest.Dataplane, *vlan.VlanService, *agent.Agent) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    64 << 20,
		DPMemory:    4 << 20,
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"vlan", "forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(harness.Instance(), "vlan-module", 8<<20)
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(harness.Deliver)
	service := vlan.NewVlanService(vlan.NewBackend(owner, deliver))
	publishTag(t, service, 0xa02a)
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{From: 42, To: 42}, {From: 0, To: 0}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "egress",
		Devices:    filter.Devices{{Name: "port0"}},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, deliver))
	harness.WireInput(t, owner, "port0", "rewrite", []cpconfig.ChainModuleConfig{
		{Type: "vlan", Name: "tag"},
		{Type: "forward", Name: "sink"},
	})
	return harness, service, owner
}

func publishTag(t testing.TB, service *vlan.VlanService, tci uint16) {
	t.Helper()
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(vlanfb.NewUpdateConfigRequest("tag", tci)))
	require.NoError(t, err)
}

func frames() [][]byte {
	return nativetest.FuzzSeeds(
		nativetest.FuzzFlow{Source: netip.MustParseAddr("192.0.2.1"), Destination: netip.MustParseAddr("192.0.2.2")},
		nativetest.FuzzFlow{Source: netip.MustParseAddr("2001:db8::1"), Destination: netip.MustParseAddr("2001:db8::2")},
	)
}

// Test_VLAN_LiveRewrite verifies that failed updates keep the previous tag and
// successful replacements preserve all frame bytes outside the outer tag.
func Test_VLAN_LiveRewrite(t *testing.T) {
	harness, service, owner := setupVLAN(t)
	restore := nativetest.LeaveOnly(t, &owner.Agent.BlockAllocator)
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(vlanfb.NewUpdateConfigRequest("tag", 77)))
	restore()
	require.Error(t, err)
	shown, err := service.ShowConfig(t.Context(), fbtest.Receive(vlanfb.NewShowConfigRequest("tag")))
	require.NoError(t, err)
	require.Equal(t, uint16(0xa02a), fbtest.Receive(shown).Tci())
	check := func(input, expected []byte) {
		t.Helper()
		result, err := harness.Round(0, 0, input)
		require.NoError(t, err)
		require.Equal(t, [][]byte{expected}, result.Output)
	}
	for _, frame := range frames() {
		require.GreaterOrEqual(t, len(frame), 14)
		tagged := bytes.Join([][]byte{frame[:12], {0x81, 0, 0xa0, 42}, frame[12:]}, nil)
		other := bytes.Clone(tagged)
		other[15] = 77
		check(frame, tagged)
		check(other, tagged)
		publishTag(t, service, 0)
		check(tagged, frame)
		check(frame, frame)
		publishTag(t, service, 0xa02a)
	}
}

// Test_VLAN_OutputBeforeSelection verifies that the output entry removes
// exactly one tag and drops the rewritten frame when no binding has weight.
func Test_VLAN_OutputBeforeSelection(t *testing.T) {
	harness, service, owner := setupVLAN(t)
	publishTag(t, service, 0)
	harness.WireChain(t, "send", "send", []cpconfig.ChainModuleConfig{{Type: "forward", Name: "sink"}})
	harness.WireChain(t, "strip", "strip", []cpconfig.ChainModuleConfig{{Type: "vlan", Name: "tag"}})
	device := cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "send", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "strip", BeforeSelection: true}, {Name: "dummy", Weight: 1}}}
	harness.UpdatePlainDevices(t, owner, device)
	frame := frames()[0]
	tagged := bytes.Join([][]byte{frame[:12], {0x81, 0, 0, 77}, frame[12:]}, nil)
	stacked := bytes.Join([][]byte{frame[:12], {0x81, 0, 0, 42}, tagged[12:]}, nil)
	sent, err := harness.Round(0, 0, stacked)
	require.NoError(t, err)
	require.Equal(t, [][]byte{tagged}, sent.Output)
	device.Output[1].Weight = 0
	harness.UpdatePlainDevices(t, owner, device)
	dropped, err := harness.Round(0, 0, stacked)
	require.NoError(t, err)
	require.Empty(t, dropped.Output)
	require.Equal(t, [][]byte{tagged}, dropped.Drop)
}
