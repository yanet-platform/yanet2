package decap_test

import (
	"net"
	"net/netip"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// FuzzDecap verifies that the decap module puts out or drops every frame
// it receives and gives back every mbuf.
//
// The configuration decapsulates tunnels to 127.0.0.0/24 and fe80::/96,
// and the seeds add a tunnel of each family to those prefixes.
func FuzzDecap(f *testing.F) {
	harness, owner, backend := setupDecapHarness(f)
	applyDecapConfig(f, harness, backend, owner, "fuzz", []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/24"),
		netip.MustParsePrefix("fe80::/96"),
	})
	flow4 := nativetest.FuzzFlow{
		Source:      netip.MustParseAddr("10.0.0.1"),
		Destination: netip.MustParseAddr("127.0.0.1"),
	}
	flow6 := nativetest.FuzzFlow{
		Source:      netip.MustParseAddr("2001:db8::1"),
		Destination: netip.MustParseAddr("fe80::1"),
	}
	for _, seed := range append(nativetest.FuzzSeeds(flow4, flow6), tunnelSeeds(f, flow4, flow6)...) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		harness.FuzzRound(t, 0, 0, frame)
	})
}

// tunnelSeeds returns a TCP segment of each family in a tunnel of the
// same family along the flow of that family.
func tunnelSeeds(t testing.TB, flow4, flow6 nativetest.FuzzFlow) [][]byte {
	t.Helper()
	ethernet := func(etherType layers.EthernetType) *layers.Ethernet {
		return &layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			EthernetType: etherType,
		}
	}
	segment := func(network gopacket.NetworkLayer) *layers.TCP {
		tcp := &layers.TCP{SrcPort: 12345, DstPort: 80, SYN: true, Window: 1024}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(network))
		return tcp
	}

	inner4 := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("192.0.2.2"),
	}
	packet4, err := xpacket.LayersToPacketChecked(
		ethernet(layers.EthernetTypeIPv4),
		&layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolIPv4,
			SrcIP:    flow4.Source.AsSlice(),
			DstIP:    flow4.Destination.AsSlice(),
		},
		inner4,
		segment(inner4),
	)
	require.NoError(t, err)

	inner6 := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolTCP,
		SrcIP:      net.ParseIP("2001:db8:1::1"),
		DstIP:      net.ParseIP("2001:db8:1::2"),
	}
	packet6, err := xpacket.LayersToPacketChecked(
		ethernet(layers.EthernetTypeIPv6),
		&layers.IPv6{
			Version:    6,
			HopLimit:   64,
			NextHeader: layers.IPProtocolIPv6,
			SrcIP:      flow6.Source.AsSlice(),
			DstIP:      flow6.Destination.AsSlice(),
		},
		inner6,
		segment(inner6),
	)
	require.NoError(t, err)
	return [][]byte{packet4.Data(), packet6.Data()}
}
