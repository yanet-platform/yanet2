package forward_test

import (
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
)

// BenchmarkPlainForward compares direct egress with an additional redirect
// through the input pipelines of a second plain device.
func BenchmarkPlainForward(b *testing.B) {
	for _, path := range []string{"Direct", "Redirect"} {
		b.Run(path, func(b *testing.B) {
			harness, owner, backend := setupForwardHarness(b, []string{"port0", "port1"})
			rules := forwardtest.IPRules("port0")[:1]
			applyRules(b, backend, "sink", rules)
			harness.WireInput(b, owner, "port0", "output", []cpconfig.ChainModuleConfig{{Type: "forward", Name: "sink"}})
			if path == "Redirect" {
				ingress := forwardtest.IPRules("port1")[:1]
				ingress[0].Mode = forwardshm.ModeIn
				applyRules(b, backend, "redirect", ingress)
				harness.WireChain(b, "redirect", "redirect", []cpconfig.ChainModuleConfig{{Type: "forward", Name: "redirect"}})
				harness.UpdatePlainDevices(b, owner,
					cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "redirect", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}}},
					cpconfig.DeviceConfig{Name: "port1", Input: []cpconfig.DevicePipelineConfig{{Name: "output", Weight: 1}}},
				)
			}
			ethernet, ipv4, _, icmp := fwdEtherLayers()
			packet, err := xpacket.LayersToPacketChecked(&ethernet, &ipv4, &icmp)
			require.NoError(b, err)
			packets := make([]gopacket.Packet, 32)
			for idx := range packets {
				packets[idx] = packet
			}
			result, err := harness.HandlePackets(packets...)
			require.NoError(b, err)
			require.Len(b, result.Output, len(packets))
			harness.Bench(b, packets, nativetest.BenchConfig{BurstSize: 32})
		})
	}
}
