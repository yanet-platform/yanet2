package nat64s_test

import (
	"net/netip"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
)

// clientDatagram returns the client's datagram to the remote under the
// scenarios' prefix, on the port the default window leaves it.
func clientDatagram(t testing.TB) []byte {
	t.Helper()
	return udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, nil)
}

// Test_NAT64s_Config_OutdatedSessionDrops verifies that a session whose
// public address or prefix an update takes away serves no further packet.
//
// The client's and the remote's next packets are each dropped on the counter
// that says why, while an update keeping both leaves the session served.
func Test_NAT64s_Config_OutdatedSessionDrops(t *testing.T) {
	cases := []struct {
		name   string
		update func(config *nat64shm.Config)
		// The counters the client's and the remote's next packets drop
		// on, none where the packet passes.
		client, remote string
	}{
		{
			name:   "the pool address taken away",
			update: func(config *nat64shm.Config) { config.Pool = []netip.Addr{netip.MustParseAddr(otherPoolAddress)} },
			client: "nat64s_session_gone", remote: "nat64s_session_gone",
		},
		{
			name: "the prefix taken away",
			update: func(config *nat64shm.Config) {
				config.Prefixes = [][]byte{prefixNetwork(otherNat64Prefix)}
			},
			client: "nat64s_no_prefix", remote: "nat64s_session_gone",
		},
		{name: "both kept", update: func(*nat64shm.Config) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := sessionConfig()
			nat64s := setupNAT64s(t, config)
			oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))

			tc.update(&config)
			nat64s.republish(t, config)

			if tc.client == "" {
				oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))
				oneOutput(t, nat64s.wanRound(t, remoteDatagram(t)))
				return
			}
			allDropped(t, nat64s.lanRound(t, clientDatagram(t)), 1)
			require.Equal(t, uint64(1), nat64s.moduleCounter(t, tc.client))

			allDropped(t, nat64s.wanRound(t, remoteDatagram(t)), 1)
			wantRemote := uint64(1)
			if tc.remote == tc.client {
				wantRemote = 2
			}
			require.Equal(t, wantRemote, nat64s.moduleCounter(t, tc.remote))
		})
	}
}

// Test_NAT64s_Config_WithoutStateLinkDropsEveryPacket verifies that a
// configuration linking no session map serves no packet from either side.
//
// Both sides are dropped on the counter of a missing state link, and nothing
// is recorded.
func Test_NAT64s_Config_WithoutStateLinkDropsEveryPacket(t *testing.T) {
	nat64s := setupNAT64sPrepared(t, sessionConfig(), func(module *layout.CpModule) {
		(*layout.Nat64sModuleConfig)(unsafe.Pointer(module)).MapObjectLinkIdx = layout.Nat64sObjectLinkNone
	})

	allDropped(t, nat64s.lanRound(t, clientDatagram(t)), 1)
	allDropped(t, nat64s.wanRound(t, remoteDatagram(t)), 1)

	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_no_state_link"))
	require.Zero(t, entries(nat64s.sessions.Tables()[0]))
	require.Zero(t, entries(nat64s.sessions.Tables()[1]))
}

// Test_NAT64s_Translation_UsesThePrefixOfTheDestination verifies that a
// session translates under the prefix its destination sits under.
//
// Its lan entry records that prefix, and the remote's answer and an error
// about the flow return to the client under it.
func Test_NAT64s_Translation_UsesThePrefixOfTheDestination(t *testing.T) {
	config := sessionConfig()
	config.Prefixes = append(config.Prefixes, prefixNetwork(otherNat64Prefix))
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remoteUnderOther := synthesized(otherNat64Prefix, remoteAddress)

	oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderOther, clientPort, remotePort, nil)))

	entry := lanSession(t, nat64s.sessions.Tables()[0], lanKeyOf(client, clientPort, remoteUnderOther, remotePort, protocolUDP))
	require.NotNil(t, entry, "the lan entry under the second prefix")
	require.Equal(t, netip.MustParsePrefix(otherNat64Prefix), entry.prefix)

	back := oneOutput(t, nat64s.wanRound(t, remoteDatagram(t)))
	source, destination, _, destinationPort := endpoints(t, back)
	require.Equal(t, remoteUnderOther, source, "the answer returns under the prefix the session left by")
	require.Equal(t, client, destination)
	require.Equal(t, clientPort, destinationPort)

	// The remote's error about the client's datagram to it comes back
	// under the same prefix.
	pool := netip.MustParseAddr(poolAddress)
	remote := netip.MustParseAddr(remoteAddress)
	aboutFlow := quotedPacket(t, pool, remote, layers.IPProtocolUDP,
		&layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)})
	from, _ := addressesOf(t, oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, remote, pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, aboutFlow))))
	require.Equal(t, remoteUnderOther, from, "the error returns under the prefix the session left by")
}

// Test_NAT64s_Allocation_HashesThePoolAddress verifies that a new session
// takes the pool address the hash of its client endpoint picks.
//
// Every destination of one endpoint translates from the one address.
func Test_NAT64s_Allocation_HashesThePoolAddress(t *testing.T) {
	pool := []netip.Addr{netip.MustParseAddr(poolAddress), netip.MustParseAddr(otherPoolAddress)}
	config := sessionConfig()
	config.Pool = pool
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	otherClient := netip.MustParseAddr(otherClientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	for _, endpoint := range []struct {
		name   string
		source netip.Addr
	}{{name: "the client", source: client}, {name: "another client", source: otherClient}} {
		t.Run(endpoint.name, func(t *testing.T) {
			out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, endpoint.source, remoteUnderPrefix, clientPort, remotePort, nil)))
			source, _, _, _ := endpoints(t, out)
			require.Equal(t, derivedPoolAddress(endpoint.source, clientPort, protocolUDP, pool), source)
		})
	}

	elsewhere := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(nat64Prefix, otherRemoteAddress), clientPort, remotePort, nil)))
	source, _, _, _ := endpoints(t, elsewhere)
	require.Equal(t, derivedPoolAddress(client, clientPort, protocolUDP, pool), source, "every destination of one client endpoint")
}

// identificationsOf returns the identifications of the datagrams the client
// sends to that many remote ports in one round, in the order of its frames.
func identificationsOf(t testing.TB, nat64s *fixture, count int) []uint16 {
	t.Helper()
	client := netip.MustParseAddr(clientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	frames := make([][]byte, 0, count)
	for idx := range count {
		frames = append(frames, udpFrame(t, client, remoteUnderPrefix, clientPort, remotePort+uint16(idx), nil))
	}
	result := nat64s.lanRound(t, frames...)
	require.Len(t, result.Output, count)
	identifications := make([]uint16, 0, count)
	for _, frame := range result.Output {
		identifications = append(identifications, xpacket.ParseEtherPacket(frame).Layer(layers.LayerTypeIPv4).(*layers.IPv4).Id)
	}
	return identifications
}

// Test_NAT64s_Translation_IdentificationsContinueAcrossAGeneration verifies
// that a configuration update does not start the identifications over.
//
// The new generation numbers from the first block the last one did not take:
// 130 datagrams spent three blocks of 64, so it numbers from 192.
func Test_NAT64s_Translation_IdentificationsContinueAcrossAGeneration(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	const count = 130

	first := identificationsOf(t, nat64s, count)
	for idx, identification := range first {
		require.Equal(t, uint16(idx), identification, "the datagram %d of the first generation", idx)
	}

	nat64s.republish(t, sessionConfig())

	second := identificationsOf(t, nat64s, count)
	for idx, identification := range second {
		require.Equal(t, uint16(192+idx), identification, "the datagram %d of the new generation", idx)
	}
}

// takeLanLayerOff removes the newest layer of the lan table, so that a
// packet finds no lan entry and cannot write one.
//
// The layer is returned for the caller to put back.
func takeLanLayerOff(nat64s *fixture) *layout.Fwmap {
	lan := nat64s.sessions.Tables()[0]
	layer := lan.Head.Get()
	lan.Head.Set(nil)
	return layer
}

// strandFirstPacket takes the layer off the lan table while the client's
// first frame of its flow runs, and puts it back.
//
// The frame is translated and its wan entry written, but it finds no room
// for the lan entry: it is dropped and the wan entry left retired. The layer
// goes back as it was, empty, so the client's next frame finds no lan entry
// and has the wan entry alone to complete the pair from.
func strandFirstPacket(t *testing.T, nat64s *fixture, frame []byte, protocol uint16) {
	t.Helper()
	lan := nat64s.sessions.Tables()[0]
	layer := takeLanLayerOff(nat64s)

	allDropped(t, nat64s.lanRound(t, frame), 1)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_insert_failed"))
	require.Equal(t, 1, entries(nat64s.sessions.Tables()[1]), "one wan entry, the session's own")
	entry := nat64s.remoteSession(t, clientPort, protocol, remotePort)
	require.NotNil(t, entry, "the wan entry")
	require.Equal(t, startTime.Add(time.Second), entry.deadline(), "the wan entry is cut short")

	lan.Head.Set(layer)
}

// withoutLan runs a round at an offset from the start while the lan table
// has no layer to write, and puts the layer back.
//
// The packet takes the wan entry of its session alone and is dropped for
// the lan entry it cannot write.
func withoutLan(
	t *testing.T,
	nat64s *fixture,
	offset time.Duration,
	round func() *nativetest.RoundResult,
) {
	t.Helper()
	lan := nat64s.sessions.Tables()[0]
	layer := takeLanLayerOff(nat64s)
	nat64s.advanceTo(t, startTime.Add(offset))
	allDropped(t, round(), 1)
	lan.Head.Set(layer)
}

// remoteWithoutLan runs the remote's segment through withoutLan.
func remoteWithoutLan(t *testing.T, nat64s *fixture, offset time.Duration, flags tcpFlags) {
	t.Helper()
	withoutLan(t, nat64s, offset, func() *nativetest.RoundResult {
		return nat64s.wanRound(t, remoteSegment(t, flags))
	})
}

// Test_NAT64s_Session_WanEntryLeftAloneExpiresWithinTheSecond verifies that a
// wan entry left without its lan entry lives a second alone.
//
// It is the wan entry a packet refreshed where the lan entry could not be
// written; past the second no remote reaches the client through it.
func Test_NAT64s_Session_WanEntryLeftAloneExpiresWithinTheSecond(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))
	nat64s.sessions.Tables()[0].Head.Set(nil)

	allDropped(t, nat64s.lanRound(t, clientDatagram(t)), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_insert_failed"))
	require.Equal(t, startTime.Add(time.Second), nat64s.remoteSession(t, clientPort, protocolUDP, remotePort).deadline(), "the wan entry is cut short")

	nat64s.advanceTo(t, startTime.Add(time.Second))
	nat64s.requireMissed(t, remoteDatagram(t))
}

// Test_NAT64s_Session_WanTableFullDropsTheFirstPacket verifies that a first
// packet finding no room in the wan table is dropped and records nothing.
//
// The wan table fills while the lan table has no layer to write to, so the
// lan table keeps room for the late flow and the wan table alone stops it. A
// full layer keeps its bucket locked for the caller: the packet releases it,
// and the next one of its flow reaches the table again.
func Test_NAT64s_Session_WanTableFullDropsTheFirstPacket(t *testing.T) {
	// The first port of the flows, and a window wide enough to keep the
	// port of each of them as the session's external one.
	const firstPort = 1024

	config := sessionConfig()
	config.PortLo, config.PortHi = firstPort, firstPort+4*sessionMapIndexSize
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	// Each flow writes its wan entry and is dropped for the lan entry it
	// cannot write: the flows take a wan slot each until none is left.
	lan := nat64s.sessions.Tables()[0]
	layer := takeLanLayerOff(nat64s)
	frames := make([][]byte, 0, sessionMapIndexSize)
	for offset := range sessionMapIndexSize {
		frames = append(frames, udpFrame(t, client, remoteUnderPrefix, uint16(firstPort+offset), remotePort, nil))
	}
	allDropped(t, nat64s.lanRound(t, frames...), sessionMapIndexSize)
	require.Equal(t, sessionMapIndexSize, entries(nat64s.sessions.Tables()[1]), "the wan table is full")
	lan.Head.Set(layer)

	late := udpFrame(t, client, remoteUnderPrefix, uint16(firstPort+sessionMapIndexSize), remotePort, nil)
	for round := range 2 {
		allDropped(t, nat64s.lanRound(t, late), 1)
		require.Equal(t, uint64(sessionMapIndexSize+round+1), nat64s.moduleCounter(t, "nat64s_insert_failed"), "the round %d", round+1)
	}
	// The lan table has room: that the late flow is recorded nowhere is the
	// wan table's doing.
	require.Zero(t, entries(lan), "the late flow is recorded nowhere")
	require.Equal(t, sessionMapIndexSize, entries(nat64s.sessions.Tables()[1]))
}

// Test_NAT64s_Session_WanEntryOfAnotherSessionIsLeftAlone verifies that a
// packet finding its tuple held by another session leaves that entry as it is.
//
// The state is put in place between two rounds: another client's session on
// the tuple while this client's lan entry still names it, as it stands once
// another client's first packet took a tuple whose wan entry had expired. The
// client's next datagram reaches the wan table without probing again, and is
// dropped for the wan entry alone.
func Test_NAT64s_Session_WanEntryOfAnotherSessionIsLeftAlone(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))

	// The other client's session on the tuple, dated as this one's: a write
	// that took the entry for its session's would land on it whole.
	const otherPort = uint16(50001)
	remote := netip.MustParseAddr(remoteAddress)
	wan := nat64s.sessions.Tables()[1]
	wanKey := wanKeyOf(clientPort, remote, remotePort, protocolUDP)
	value := wanValue(wan, wanKey)
	require.NotNil(t, value, "the wan entry")
	value.CliPort = otherPort
	value.Src6 = netip.MustParseAddr(otherClientAddress).As16()
	foreign := *value

	lan := nat64s.sessions.Tables()[0]
	lanKey := lanKeyOf(netip.MustParseAddr(clientAddress), clientPort, synthesized(nat64Prefix, remoteAddress), remotePort, protocolUDP)
	stored := lanValue(lan, lanKey)
	require.NotNil(t, stored, "the lan entry")
	// A copy, read again after the round.
	lanBefore := *stored

	nat64s.advanceTo(t, startTime.Add(time.Second))
	allDropped(t, nat64s.lanRound(t, clientDatagram(t)), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_insert_failed"))
	require.Equal(t, foreign, *wanValue(wan, wanKey), "the other session's entry is as it was")
	require.Equal(t, lanBefore, *lanValue(lan, lanKey), "a packet dropped at its wan entry refreshes no lan entry")
}

// Test_NAT64s_Session_RetransmissionWithinTheSecondCompletesThePair verifies
// that a retransmission within the second completes the pair again.
//
// The retransmission keeps the external port of the session and the pair is
// whole again on the full lifetime, as the one connection the first datagram
// began: the remote's answer moves the lan entry.
func Test_NAT64s_Session_RetransmissionWithinTheSecondCompletesThePair(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	strandFirstPacket(t, nat64s, clientDatagram(t), protocolUDP)

	retriedAt := startTime.Add(500 * time.Millisecond)
	nat64s.advanceTo(t, retriedAt)
	out := oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))
	_, _, sourcePort, _ := endpoints(t, out)
	require.Equal(t, clientPort, sourcePort, "the retransmission keeps the port of the session")

	requireNewPair(t, nat64s, startTime, retriedAt)
	require.Equal(t, 1, entries(nat64s.sessions.Tables()[1]), "no second wan entry")

	answeredAt := retriedAt.Add(time.Second)
	nat64s.advanceTo(t, answeredAt)
	oneOutput(t, nat64s.wanRound(t, remoteDatagram(t)))
	lan := nat64s.clientSession(t, protocolUDP, remotePort)
	require.NotNil(t, lan, "the lan entry")
	require.Equal(t, answeredAt, lan.updatedAt, "the remote's answer refreshes the lan entry")
}

// Test_NAT64s_Session_RetransmittedSynRecoversAndTheAnswerEstablishes
// verifies that the remote's answer establishes the recovered session.
//
// The first SYN left a retired wan entry alone. The retransmitted SYN
// completes the pair from it within the second, and the remote's answer
// then establishes both entries, as it does for any session.
func Test_NAT64s_Session_RetransmittedSynRecoversAndTheAnswerEstablishes(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	strandFirstPacket(t, nat64s, clientSegment(t, tcpFlags{syn: true}), protocolTCP)

	nat64s.advanceTo(t, startTime.Add(500*time.Millisecond))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	answeredAt := startTime.Add(800 * time.Millisecond)
	nat64s.advanceTo(t, answeredAt)
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{syn: true, ack: true})))

	nat64s.requireBothEntries(t, marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK})
	lan := nat64s.clientSession(t, protocolTCP, remotePort)
	wan := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
	for _, entry := range []*session{lan, wan} {
		require.NotNil(t, entry)
		require.Equal(t, startTime, entry.createdAt, "the connection the first SYN began")
		require.Equal(t, answeredAt.Add(7440*time.Second), entry.deadline(), "the established lifetime from the answer")
	}
}

// Test_NAT64s_Session_RetriedSynCompletesThePairOfAnAnsweredSession
// verifies that a retransmitted SYN completes an answered wan entry's pair.
//
// The first SYN and the remote's answer both found no room for the lan
// entry, and each was dropped for it; the wan entry alone lives on,
// established. The retransmitted SYN builds the lan entry on that session,
// and both entries then age on the established lifetime.
func Test_NAT64s_Session_RetriedSynCompletesThePairOfAnAnsweredSession(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	strandFirstPacket(t, nat64s, clientSegment(t, tcpFlags{syn: true}), protocolTCP)
	remoteWithoutLan(t, nat64s, 200*time.Millisecond, tcpFlags{syn: true, ack: true})
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_insert_failed"))
	require.Nil(t, nat64s.clientSession(t, protocolTCP, remotePort), "no lan entry")
	wan := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.Equal(t, marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK}, marksOf(wan), "the wan entry alone is established")

	retriedAt := startTime.Add(500 * time.Millisecond)
	nat64s.advanceTo(t, retriedAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	want := marks{reopening: true, established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK}
	lanEntry := nat64s.clientSession(t, protocolTCP, remotePort)
	wanEntry := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
	for _, entry := range []*session{lanEntry, wanEntry} {
		require.NotNil(t, entry)
		require.Equal(t, want, marksOf(entry))
		require.Equal(t, retriedAt.Add(7440*time.Second), entry.deadline(), "the established lifetime from the retransmission")
	}
}

// Test_NAT64s_Session_RemoteSegmentBringsLanEntryUpToItsSession verifies
// that a remote's segment brings a lan entry behind up to its session.
//
// A lan write that found no room leaves the lan entry gone, unanswered or
// short of a closed half or of the flags an end sent, all of which the wan
// entry holds. The remote's next segment writes it up to that session, and
// both entries then carry one session and expire together.
func Test_NAT64s_Session_RemoteSegmentBringsLanEntryUpToItsSession(t *testing.T) {
	handshake := tcpFlags{syn: true, ack: true}
	shutdown := tcpFlags{fin: true, ack: true}
	cases := []struct {
		name string
		// Leaves the lan entry behind the wan entry.
		lose func(t *testing.T, nat64s *fixture)
		want marks
	}{
		{
			name: "the lan entry gone",
			lose: func(t *testing.T, nat64s *fixture) {
				strandFirstPacket(t, nat64s, clientSegment(t, tcpFlags{syn: true}), protocolTCP)
				remoteWithoutLan(t, nat64s, 200*time.Millisecond, handshake)
			},
			want: marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK},
		},
		{
			name: "the lan entry unanswered",
			lose: func(t *testing.T, nat64s *fixture) {
				oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
				remoteWithoutLan(t, nat64s, 200*time.Millisecond, handshake)
			},
			want: marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK},
		},
		{
			// The answer writes the lan entry where the first SYN could
			// not: established, with the remote's flags alone.
			name: "the client's flags missing",
			lose: func(t *testing.T, nat64s *fixture) {
				strandFirstPacket(t, nat64s, clientSegment(t, tcpFlags{syn: true}), protocolTCP)
				nat64s.advanceTo(t, startTime.Add(200*time.Millisecond))
				nat64s.requireReached(t, remoteSegment(t, handshake))
			},
			want: marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK},
		},
		{
			name: "the remote's closed half missing",
			lose: func(t *testing.T, nat64s *fixture) {
				nat64s.openTCPSession(t)
				remoteWithoutLan(t, nat64s, 200*time.Millisecond, shutdown)
			},
			want: marks{established: true, wanClosed: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK | flagFIN},
		},
		{
			name: "the client's closed half missing",
			lose: func(t *testing.T, nat64s *fixture) {
				nat64s.openTCPSession(t)
				oneOutput(t, nat64s.lanRound(t, clientSegment(t, shutdown)))
				forgetLanClosed(t, nat64s)
			},
			want: marks{established: true, lanClosed: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK},
		},
		{
			name: "the remote's closed half missing once both are closed",
			lose: func(t *testing.T, nat64s *fixture) {
				nat64s.openTCPSession(t)
				remoteWithoutLan(t, nat64s, 200*time.Millisecond, shutdown)
				oneOutput(t, nat64s.lanRound(t, clientSegment(t, shutdown)))
			},
			want: marks{
				established: true, lanClosed: true, wanClosed: true,
				lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK | flagFIN,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, sessionConfig())
			tc.lose(t, nat64s)

			nat64s.advanceTo(t, startTime.Add(600*time.Millisecond))
			nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))

			nat64s.requireBothEntries(t, tc.want)
			lan := nat64s.clientSession(t, protocolTCP, remotePort)
			wan := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
			require.Equal(t, wan.deadline(), lan.deadline(), "both entries expire together")
		})
	}
}

// Test_NAT64s_Session_ClientAloneKeepsTheLanEntryWrittenLate verifies that the
// client's segments alone keep a lan entry the remote wrote after its answer.
//
// The answer found no room for the lan entry, and the remote's next segment
// wrote it on the answered session. The remote then falls silent: past the
// time the entry would have expired at, unanswered, the client's segment is
// still translated.
func Test_NAT64s_Session_ClientAloneKeepsTheLanEntryWrittenLate(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
	remoteWithoutLan(t, nat64s, 200*time.Millisecond, tcpFlags{syn: true, ack: true})
	nat64s.advanceTo(t, startTime.Add(400*time.Millisecond))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{ack: true})))

	writtenLate := startTime.Add(400 * time.Millisecond)
	keptAt := writtenLate.Add(100 * time.Second)
	nat64s.advanceTo(t, keptAt)
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{ack: true}))
	require.Equal(t, keptAt.Add(7440*time.Second), nat64s.lanDeadline(t, protocolTCP), "the client's segment renews the lan entry")

	nat64s.advanceTo(t, keptAt.Add(7400*time.Second))
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{ack: true}))
	require.Zero(t, nat64s.moduleCounter(t, "nat64s_not_syn"), "no segment of the session is dropped as opening none")
}

// wanSnapshot returns the wan entry of the scenarios' TCP flow as stored.
func wanSnapshot(t *testing.T, nat64s *fixture) *layout.Nat64stateValue {
	t.Helper()
	value := wanValue(nat64s.sessions.Tables()[1], wanKeyOf(clientPort, netip.MustParseAddr(remoteAddress), remotePort, protocolTCP))
	require.NotNil(t, value, "the wan entry")
	return value
}

// Test_NAT64s_Session_RemoteSegmentThatReadBeforeARestartLeavesItAlone
// verifies that a segment that read before a restart leaves the restart alone.
//
// The segment read its wan entry before a client's SYN restarted the
// session on another worker; the wan entry is put back as that read left
// it. Its latches and its timeout are the ended connection's: the lan entry
// keeps the restart's own, and the unanswered session still expires on the
// transitory timeout.
func Test_NAT64s_Session_RemoteSegmentThatReadBeforeARestartLeavesItAlone(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	nat64s.openTCPSession(t)
	nat64s.advanceTo(t, startTime.Add(10*time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))

	// The remote's segment reads the wan entry here, on another worker.
	snapshot := *wanSnapshot(t, nat64s)

	restartAt := startTime.Add(20 * time.Second)
	nat64s.advanceTo(t, restartAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	// The segment goes on once the restart has committed.
	*wanSnapshot(t, nat64s) = snapshot
	nat64s.advanceTo(t, restartAt.Add(time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{ack: true})))

	lan := nat64s.clientSession(t, protocolTCP, remotePort)
	require.NotNil(t, lan, "the lan entry")
	require.Equal(t, marks{reopening: true, foundOver: true, lanFlags: flagSYN}, marksOf(lan), "the restart alone")

	nat64s.advanceTo(t, restartAt.Add(300*time.Second))
	allDropped(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{ack: true})), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_not_syn"), "the restarted session expired unanswered")
}

// Test_NAT64s_Session_RemoteSegmentThatReadBeforeARestartSparesTheAnswer
// verifies that such a segment cuts no answered restart short.
//
// Both ends closed the connection, a client's SYN restarted it and the
// remote answered again before the segment's lan write lands. The lan
// entry then holds an answered session on the established timeout, and the
// closed connection the segment read must not close it.
func Test_NAT64s_Session_RemoteSegmentThatReadBeforeARestartSparesTheAnswer(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	nat64s.openTCPSession(t)
	nat64s.advanceTo(t, startTime.Add(10*time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))
	nat64s.advanceTo(t, startTime.Add(11*time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))

	// The remote's segment reads the wan entry here, on another worker.
	snapshot := *wanSnapshot(t, nat64s)

	restartAt := startTime.Add(20 * time.Second)
	nat64s.advanceTo(t, restartAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
	nat64s.advanceTo(t, restartAt.Add(time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{syn: true, ack: true})))

	// The segment goes on once the restart is answered.
	*wanSnapshot(t, nat64s) = snapshot
	strayAt := restartAt.Add(2 * time.Second)
	nat64s.advanceTo(t, strayAt)
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{ack: true})))

	nat64s.advanceTo(t, strayAt.Add(400*time.Second))
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Filtering_WellKnownPrefixStandsForGlobalAddressesAlone verifies
// that the Well-Known Prefix refuses the blocks no global traffic uses.
//
// A destination standing for an address of such a block is refused, while the
// two anycast addresses of the protocol assignments block are served.
func Test_NAT64s_Filtering_WellKnownPrefixStandsForGlobalAddressesAlone(t *testing.T) {
	nat64s := setupNAT64s(t, wellKnownConfig())
	client := netip.MustParseAddr(clientAddress)

	for _, address := range []string{
		"0.1.2.3", "10.1.2.3", "100.64.0.1", "127.0.0.1", "169.254.1.1",
		"172.16.0.1", "192.0.0.1", "192.0.2.1", "192.88.99.1", "192.168.0.1",
		"198.18.0.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.0.0.1",
	} {
		t.Run(address, func(t *testing.T) {
			allDropped(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(wellKnownPrefix, address), clientPort, remotePort, nil)), 1)
		})
	}
	require.Equal(t, uint64(15), nat64s.moduleCounter(t, "nat64s_non_global"))
	require.Zero(t, entries(nat64s.sessions.Tables()[0]))

	for _, address := range []string{"192.0.0.9", "192.0.0.10", "8.8.8.8"} {
		t.Run(address, func(t *testing.T) {
			out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(wellKnownPrefix, address), clientPort, remotePort, nil)))
			_, destination, _, _ := endpoints(t, out)
			require.Equal(t, netip.MustParseAddr(address), destination)
		})
	}
}

// Test_NAT64s_Filtering_ServesAPrivateRemoteUnderANetworkSpecificPrefix
// verifies that a private remote translates under a network-specific prefix.
//
// A network-specific prefix stands for the private blocks as well, where the
// Well-Known Prefix refuses the same address.
func Test_NAT64s_Filtering_ServesAPrivateRemoteUnderANetworkSpecificPrefix(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())

	out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, "10.1.2.3"), clientPort, remotePort, nil)))

	_, destination, _, _ := endpoints(t, out)
	require.Equal(t, netip.MustParseAddr("10.1.2.3"), destination)
}
