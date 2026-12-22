// Package forwardtest wires forwarding sinks for module dataplane tests.
package forwardtest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// IPRules send either IP family to the device's output stage.
func IPRules(device string) []forwardshm.ForwardRule {
	return []forwardshm.ForwardRule{
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     device, Mode: forwardshm.ModeOut, Counter: "sink4",
			Src4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     device, Mode: forwardshm.ModeOut, Counter: "sink6",
			Src6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
	}
}

// AllRules also forward non-IP traffic received on the device.
func AllRules(device string) []forwardshm.ForwardRule {
	return append(IPRules(device), forwardshm.ForwardRule{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     device, Mode: forwardshm.ModeOut, Counter: "sink_l2",
		Devices: filter.Devices{{Name: device}},
	})
}

// PublishSink owns the configuration until cleanup. A replaced sink can then
// be freed; a still-published sink lives until the harness unmaps its arena.
func PublishSink(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent, name string, rules []forwardshm.ForwardRule) {
	t.Helper()
	require.Same(t, harness.Instance().Dp, owner.Instance.Dp)
	backend := forward.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	handle, err := backend.Update(name, forward.RuleSet{Compiled: rules})
	require.NoError(t, err)
	harness.RetainConfig(handle.Free)
}

// WireRedirects runs the module on the primary input. A sink on each input
// forwards surviving or redirected packets to that device's distinct output.
func WireRedirects(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent, primary, moduleType, configName string, extraDevices ...string) {
	t.Helper()
	require.NotEqual(t, "dummy", configName, "input and output pipelines must differ")
	sink := configName + "-sink"
	PublishSink(t, harness, owner, sink, AllRules(primary))
	modules := []cpconfig.ChainModuleConfig{
		{Type: moduleType, Name: configName},
		{Type: "forward", Name: sink},
	}
	if len(extraDevices) == 0 {
		harness.WireInput(t, owner, primary, configName, modules)
		return
	}
	devices := []cpconfig.DeviceConfig{{
		Name:   primary,
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	}}
	for _, device := range extraDevices {
		name := sink + "-" + device
		PublishSink(t, harness, owner, name, AllRules(device))
		input := "sink_in_" + device
		harness.WireChain(t, input, name, []cpconfig.ChainModuleConfig{{Type: "forward", Name: name}})
		devices = append(devices, cpconfig.DeviceConfig{
			Name:   device,
			Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy_extra_out_" + device, Weight: 1}},
		})
	}
	harness.WireChain(t, configName, configName, modules)
	for _, device := range devices {
		require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{Name: device.Output[0].Name}))
	}
	harness.UpdatePlainDevices(t, owner, devices...)
}
