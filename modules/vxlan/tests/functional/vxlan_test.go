package vxlan_test

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	vxlan "github.com/yanet-platform/yanet2/modules/vxlan/controlplane"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
)

func setupVXLAN(t testing.TB, settings *vxlanfb.SettingsT) (*nativetest.Dataplane, *vxlan.VxlanService, *agent.Agent) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: 64 << 20,
		DPMemory: 4 << 20,
		Workers:  1,
		Devices:  []string{"port0"},
		Modules:  []string{"vxlan", "forward"},
	})
	owner, err := agent.Attach(harness.Instance(), "vxlan", 8<<20)
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(harness.Deliver)
	service := vxlan.NewVxlanService(vxlan.NewBackend(owner, deliver))
	publish(t, service, settings)
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "egress",
		Devices:    filter.Devices{{Name: "port0"}, {Name: "tenant0"}},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, deliver))
	harness.WireInput(t, owner, "port0", "input", []cpconfig.ChainModuleConfig{
		{Type: "vxlan", Name: "config"},
		{Type: "forward", Name: "sink"},
	})
	return harness, service, owner
}

func frames() [][]byte {
	return nativetest.FuzzSeeds(
		nativetest.FuzzFlow{Source: netip.MustParseAddr("192.0.2.1"), Destination: netip.MustParseAddr("192.0.2.2")},
		nativetest.FuzzFlow{Source: netip.MustParseAddr("2001:db8::1"), Destination: netip.MustParseAddr("2001:db8::2")},
	)
}

func publish(t testing.TB, service *vxlan.VxlanService, settings *vxlanfb.SettingsT) {
	t.Helper()
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(vxlanfb.NewUpdateConfigRequest("config", settings)))
	require.NoError(t, err)
}

// Test_VXLAN_RoundTrip verifies that live direction changes recover the whole
// inner frame and malformed or unrelated tunnels cannot reach the output.
func Test_VXLAN_RoundTrip(t *testing.T) {
	harness, service, _ := setupVXLAN(t, encapsulation())
	inner := frames()
	result, err := harness.Round(0, 0, inner...)
	require.NoError(t, err)
	require.Len(t, result.Output, len(inner))
	for idx, frame := range result.Output {
		require.Len(t, frame, len(inner[idx])+50)
		require.Equal(t, []byte{192, 0, 2, 1, 192, 0, 2, 2}, frame[26:34])
		require.Equal(t, uint16(4789), binary.BigEndian.Uint16(frame[36:38]))
		require.Equal(t, []byte{8, 0, 0, 0, 255, 255, 255, 0}, frame[42:50])
		require.Equal(t, inner[idx], frame[50:])
	}
	publish(t, service, &vxlanfb.SettingsT{Vni: 0xffffff, DstPort: 4789})
	_, err = service.UpdateConfig(t.Context(), fbtest.Receive(vxlanfb.NewUpdateConfigRequest("config", &vxlanfb.SettingsT{Vni: 1 << 24, DstPort: 4789})))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	decoded, err := harness.Round(0, 0, result.Output...)
	require.NoError(t, err)
	require.Equal(t, inner, decoded.Output)
	for _, offset := range []int{37, 42, 48} {
		invalid := bytes.Clone(result.Output[0])
		invalid[offset] = 0
		rejected, err := harness.Round(0, 0, invalid)
		require.NoError(t, err)
		require.Empty(t, rejected.Output)
		require.Len(t, rejected.Drop, 1)
	}
}

func encapsulation() *vxlanfb.SettingsT {
	return &vxlanfb.SettingsT{Encapsulate: true, Vni: 0xffffff, DstPort: 4789,
		SrcMac: "02:00:00:00:00:01", DstMac: "02:00:00:00:00:02",
		SrcIp: "192.0.2.1", DstIp: "192.0.2.2"}
}

// Test_VXLAN_Headroom verifies that encapsulation drops an unchanged frame
// one byte short of the required space and succeeds at the exact boundary.
func Test_VXLAN_Headroom(t *testing.T) {
	harness, _, _ := setupVXLAN(t, encapsulation())
	frame := frames()[0]
	segments := [][]byte{frame}
	result, err := harness.SegmentedRoundWithHeadroom(0, 0, []uint16{49, 50}, segments, segments)
	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Drop)
	require.Len(t, result.Output, 1)
	require.Len(t, result.Output[0], len(frame)+50)
	require.Equal(t, frame, result.Output[0][50:])
	require.Zero(t, result.OutputDescriptors[0].Headroom)
	require.EqualValues(t, 49, result.DropDescriptors[0].Headroom)
}

// Test_VXLAN_InnerHashSelection verifies that a single outer flow reaches
// the same two weighted destinations as the original inner frames.
func Test_VXLAN_InnerHashSelection(t *testing.T) {
	harness, service, owner := setupVXLAN(t, encapsulation())
	inner := frames()
	wrapped, err := harness.Round(0, 0, inner...)
	require.NoError(t, err)
	require.Len(t, wrapped.Output, len(inner))
	for _, frame := range wrapped.Output {
		// Outer UDP checksums are disabled. Fix the port to remove inner entropy.
		binary.BigEndian.PutUint16(frame[34:36], 50000)
	}
	harness.WireChain(t, "send", "send", []cpconfig.ChainModuleConfig{{Type: "forward", Name: "sink"}})
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "discard"}))
	device := cpconfig.DeviceConfig{Name: "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "send", Weight: 1}, {Name: "discard", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}}}
	harness.UpdatePlainDevices(t, owner, device)
	baseline, err := harness.Round(0, 0, inner...)
	require.NoError(t, err)
	require.NotEmpty(t, baseline.Output)
	require.NotEmpty(t, baseline.Drop)
	publish(t, service, &vxlanfb.SettingsT{Vni: 0xffffff, DstPort: 4789})
	harness.UpdatePlainDevices(t, owner, cpconfig.DeviceConfig{
		Name:  "tenant0",
		Input: device.Input,
	})
	redirect, err := forwardshm.NewConfig(owner, "redirect", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "tenant0",
		Mode:       forwardshm.ModeIn,
		Counter:    "decapsulated",
		Devices:    filter.Devices{{Name: "port0"}},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{redirect}, cpconfig.WithDelivery(harness.Deliver)))
	harness.WireChain(t, "terminate", "terminate", []cpconfig.ChainModuleConfig{
		{Type: "vxlan", Name: "config"},
		{Type: "forward", Name: "redirect"},
	})
	device.Input = []cpconfig.DevicePipelineConfig{{Name: "terminate", Weight: 1}}
	harness.UpdatePlainDevices(t, owner, device)
	actual, err := harness.Round(0, 0, wrapped.Output...)
	require.NoError(t, err)
	require.Equal(t, baseline.Output, actual.Output)
	require.Equal(t, baseline.Drop, actual.Drop)
}
