//go:build linux && (amd64 || arm64)

package nativetest_test

import (
	"fmt"
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// benchBatchSizes lists the packet-batch sizes swept by each sub-benchmark.
var benchBatchSizes = []int{1, 2, 4, 8, 16, 32}

// BenchmarkPipelineRound measures how per-round overhead amortizes with batch
// size through an empty chain (no module processing).
//
// Sub-benchmarks are named batch=N for each N in benchBatchSizes.
func BenchmarkPipelineRound(b *testing.B) {
	harness := nativetest.NewDataplane(b, nativetest.Config{Devices: []string{"port0"}, DeviceTypes: []string{"plain"}})
	owner := harness.AttachAgent(b, "bench", uint64(2*datasize.MB))
	harness.WireInput(b, owner, "port0", "bench", nil)

	eth := layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 80}
	_ = udp.SetNetworkLayerForChecksum(&ip4)

	for _, n := range benchBatchSizes {
		b.Run(fmt.Sprintf("batch=%d", n), func(b *testing.B) {
			pkts := make([]gopacket.Packet, n)
			for idx := range n {
				pkt, err := xpacket.LayersToPacketChecked(&eth, &ip4, &udp)
				require.NoError(b, err)
				pkts[idx] = pkt
			}
			harness.Bench(b, pkts, nativetest.BenchConfig{})
		})
	}
}
