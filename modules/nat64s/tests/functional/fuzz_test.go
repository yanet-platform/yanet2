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
// corpus carries the packets that open a session out and answer it back: a
// datagram, a SYN, an echo and the remote's reply to each, and an atomic
// fragment, which the parser flags as no fragment. The fuzzer mutates them
// blind to tables, into frames that miss sessions, open them and cut their
// headers short.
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
	)
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, frame []byte) {
		nat64s.harness.FuzzRound(t, 0, lanDevice, frame)
	})
}
