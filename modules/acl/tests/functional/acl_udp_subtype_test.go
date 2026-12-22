package acl_test

import (
	"net"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// TestACL_UDPHeader verifies that UDP requires an accessible header.
func TestACL_UDPHeader(t *testing.T) {
	deny := allow4Rule(
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		udpProto,
	)
	deny.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionDeny}}
	rules := []aclshm.ACLRule{
		deny,
		ip4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, allProtos, aclshm.ActionAllow),
	}

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("10.0.0.1"),
	}

	t.Run("udp_denied", func(t *testing.T) {
		udp := layers.UDP{SrcPort: 12345, DstPort: 300}
		udp.SetNetworkLayerForChecksum(&ip4)
		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &udp)

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		assert.Empty(t, result.Output, "the UDP header condition must deny the packet")
		require.Len(t, result.Drop, 1)
	})

	t.Run("udp_fragment_allowed", func(t *testing.T) {
		frag := rawIPv4Frame(false, true, 1, layers.IPProtocolUDP, make([]byte, 8))

		h, agent, backend := setupACLHarness(t, []string{"port0"})
		applyACLRules(t, backend, "test", rules)
		wireACLPipeline(t, h, agent, "port0", "test")

		result, err := h.SegmentedRound(0, 0, [][]byte{frag})
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "a UDP fragment never matches a UDP header condition")
		assert.Empty(t, result.Drop)
	})
}

// Test_ACL_TypedUDPHeaderOrGRE verifies that requiring a UDP header still
// allows late GRE fragments through an adjacent L3 rule.
func Test_ACL_TypedUDPHeaderOrGRE(t *testing.T) {
	networks := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	rule := allow4Rule(networks, networks, udpProto)
	gre := ip4Rule(networks, networks, greProto, aclshm.ActionAllow)
	harness, agent, backend := setupACLHarness(t, []string{"port0"})
	applyACLRules(t, backend, "test", []aclshm.ACLRule{rule, gre})
	wireACLPipeline(t, harness, agent, "port0", "test")

	udpHeader := []byte{0, 1, 0, 2, 0, 16, 0, 0}
	firstUDP := rawIPv4Frame(false, true, 0, layers.IPProtocolUDP, udpHeader)
	laterUDP := rawIPv4Frame(false, false, 1, layers.IPProtocolUDP, make([]byte, 8))
	laterGRE := rawIPv4Frame(false, false, 1, layers.IPProtocolGRE, make([]byte, 8))
	result, err := harness.SegmentedRound(0, 0, [][]byte{firstUDP}, [][]byte{laterUDP}, [][]byte{laterGRE})
	require.NoError(t, err)
	require.ElementsMatch(t, [][]byte{firstUDP, laterGRE}, result.Output)
	require.Equal(t, [][]byte{laterUDP}, result.Drop)
}

// TestACL_UDPAndTCP verifies that a rule accepts either transport header.
func TestACL_UDPAndTCP(t *testing.T) {
	deny := allow4Rule(
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		[]*aclpb.Transport{udpProto[0], tcpProto[0]},
	)
	deny.Actions = []aclshm.ACLAction{{Kind: aclshm.ActionDeny}}
	rules := []aclshm.ACLRule{
		deny,
		ip4Rule(
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			[]xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, allProtos, aclshm.ActionAllow),
	}

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version: 4,
		TTL:     64,
		SrcIP:   net.ParseIP("192.0.2.1"),
		DstIP:   net.ParseIP("10.0.0.1"),
	}

	for _, tc := range []struct {
		name     string
		protocol layers.IPProtocol
	}{
		{"udp_denied", layers.IPProtocolUDP},
		{"tcp_denied", layers.IPProtocolTCP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ip4.Protocol = tc.protocol
			var transport gopacket.SerializableLayer
			switch tc.protocol {
			case layers.IPProtocolUDP:
				udp := layers.UDP{SrcPort: 12345, DstPort: 300}
				udp.SetNetworkLayerForChecksum(&ip4)
				transport = &udp
			case layers.IPProtocolTCP:
				tcp := layers.TCP{SrcPort: 12345, DstPort: 300}
				tcp.SetNetworkLayerForChecksum(&ip4)
				transport = &tcp
			}
			pkt := xpacket.LayersToPacket(t, &eth, &ip4, transport)

			h, agent, backend := setupACLHarness(t, []string{"port0"})
			applyACLRules(t, backend, "test", rules)
			wireACLPipeline(t, h, agent, "port0", "test")

			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			assert.Empty(t, result.Output, "the rule must deny the packet")
			require.Len(t, result.Drop, 1)
		})
	}
}
