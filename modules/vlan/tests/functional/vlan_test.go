package vlan_test

import (
	"bytes"
	"net/netip"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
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
		CPMemory: 64 << 20,
		DPMemory: 4 << 20,
		Workers:  1,
		Devices:  []string{"port0", "port1", "port2"},
		Modules:  []string{"vlan", "forward"},
	})
	owner, err := agent.Attach(harness.Instance(), "vlan", 8<<20)
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(harness.Deliver)
	service := vlan.NewVlanService(vlan.NewBackend(owner, deliver))
	publishTag(t, service, 0xa02a)
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{From: 42, To: 42}, {From: 0, To: 0}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "egress",
		Devices:    filter.Devices{{Name: "port0"}, {Name: "port1"}, {Name: "port2"}},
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
	require.Equal(t, uint16(0xa02a), *fbtest.Receive(shown).Tci())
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

// Test_VLAN_SharedPipeline verifies that each device selects its own action
// and that replacing the default changes only unmatched traffic.
func Test_VLAN_SharedPipeline(t *testing.T) {
	harness, service, owner := setupVLAN(t)
	for _, name := range []string{"port1", "port2"} {
		harness.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: "rewrite", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
		})
	}
	frame := frames()[0]
	tagged := bytes.Join([][]byte{frame[:12], {0x81, 0, 0xa0, 42}, frame[12:]}, nil)
	other := bytes.Clone(tagged)
	other[14] = 0
	for _, tc := range []struct {
		name     string
		fallback *uint16
		expected []byte
	}{
		{"pass unmatched", nil, other},
		{"strip unmatched", new(uint16), frame},
		{"rewrite unmatched", new(uint16(0xa02a)), tagged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := vlanfb.UpdateConfigRequestT{Name: "tag", Tci: tc.fallback, Devices: []*vlanfb.DeviceTagT{
				{Device: "port1", Tci: 0xa02a}, {Device: "port0", Tci: 0},
			}}
			builder := flatbuffers.NewBuilder(128)
			builder.Finish(settings.Pack(builder))
			request := vlanfb.GetRootAsUpdateConfigRequest(builder.FinishedBytes(), 0)
			require.NoError(t, request.Validate())
			_, err := service.UpdateConfig(t.Context(), request)
			require.NoError(t, err)
			shown, err := service.ShowConfig(t.Context(), fbtest.Receive(vlanfb.NewShowConfigRequest("tag")))
			require.NoError(t, err)
			require.Equal(t, settings.Devices, fbtest.Receive(shown).UnPack().Devices)
			require.Equal(t, tc.fallback, fbtest.Receive(shown).Tci())
			for idx, expected := range [][]byte{frame, tagged, tc.expected} {
				result, err := harness.Round(0, uint16(idx), other)
				require.NoError(t, err)
				require.Equal(t, [][]byte{expected}, result.Output, "port%d", idx)
			}
		})
	}
}
