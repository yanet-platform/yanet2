package nat64s_test

import (
	"net/netip"
	"testing"

	"github.com/gopacket/gopacket/layers"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
)

// FuzzNAT64s verifies that the nat64s module puts out or drops every frame
// it receives and gives back every mbuf.
//
// The configuration translates under the 2001:db8:64::/96 prefix from the
// pool address 198.51.100.1. Beside the seeds of a flow each way, the
// corpus carries what opens a session out and answers it back: a datagram,
// a SYN and an echo, each way; an atomic fragment, which the parser flags
// as no fragment; an ICMP error each way quoting a datagram, a segment or
// an echo; and a datagram and an error to a pool address, hairpinned. The
// fuzzer mutates them blind to tables, into frames that miss sessions,
// open them, cut their headers short and quote what no session sent.
func FuzzNAT64s(f *testing.F) {
	nat64s := setupNAT64s(f, sessionConfig())
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	seeds := nativetest.FuzzSeeds(
		nativetest.FuzzFlow{Source: client, Destination: remoteUnderPrefix},
		nativetest.FuzzFlow{Source: remote, Destination: pool},
	)
	seeds = append(seeds,
		udpFrame(f, client, remoteUnderPrefix, clientPort, remotePort, []byte("query")),
		tcpFrame(f, client, remoteUnderPrefix, clientPort, remotePort, tcpFlags{syn: true}),
		echoFrame(f, client, remoteUnderPrefix, echoID, false),
		ipPacketOf(f, client, remoteUnderPrefix, layers.IPProtocolIPv6Fragment,
			&layers.IPv6Fragment{NextHeader: layers.IPProtocolUDP},
			&layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)}),
		udpFrame(f, remote, pool, remotePort, clientPort, []byte("answer")),
		tcpFrame(f, remote, pool, remotePort, clientPort, tcpFlags{syn: true, ack: true}),
		echoFrame(f, remote, pool, echoID, true),
		// An error from each side about the datagram the other sent.
		v6ErrorFrame(f, client, remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{},
			quotedPacket(f, remoteUnderPrefix, client, layers.IPProtocolUDP, &layers.UDP{SrcPort: layers.UDPPort(remotePort), DstPort: layers.UDPPort(clientPort)})),
		v4ErrorFrame(f, remote, pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{},
			quotedPacket(f, pool, remote, layers.IPProtocolUDP, &layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)})),
		// A datagram to a pool address, which the lan side hairpins.
		udpFrame(f, client, synthesized(nat64Prefix, poolAddress), clientPort, remotePort, []byte("peer")),
		// Errors quoting a segment and an echo, and one addressed to a
		// pool address, which the hairpin carries.
		v4ErrorFrame(f, remote, pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{},
			tcpFlow.quoted(f, pool, remote, clientPort, remotePort, false, nil)),
		v6ErrorFrame(f, client, remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{},
			echoFlow.quoted(f, remoteUnderPrefix, client, echoID, echoID, true, nil)),
		v6ErrorFrame(f, client, synthesized(nat64Prefix, poolAddress), uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{},
			udpFlow.quoted(f, synthesized(nat64Prefix, poolAddress), client, remotePort, clientPort, true, nil)),
	)
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		nat64s.harness.FuzzRound(t, 0, lanDevice, frame)
	})
}
