package nat64s_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
)

// peerPort is the second client's port, where the client's own stands for
// the first.
const peerPort = uint16(50001)

// requireHairpinnedTo requires that a hairpinned packet came back over IPv6
// to the client, from the sender's external identity under the NAT64 prefix.
func requireHairpinnedTo(t testing.TB, packet gopacket.Packet, to netip.Addr, port uint16, externalAddress netip.Addr, externalPort uint16) {
	t.Helper()
	source, destination := addressesOf(t, packet)
	require.Equal(t, synthesized(nat64Prefix, externalAddress.String()), source, "the packet comes from the sender's external address")
	require.Equal(t, to, destination, "the packet reaches the client its address stands for")
	_, _, sourcePort, destinationPort := endpoints(t, packet)
	require.Equal(t, externalPort, sourcePort, "the packet keeps its sender's external port")
	require.Equal(t, port, destinationPort, "the packet returns to the client's own port")
	requireValidChecksums(t, packet)
}

// flagsOf returns the flags of a segment as the scenarios name them.
func flagsOf(segment *layers.TCP) tcpFlags {
	return tcpFlags{syn: segment.SYN, ack: segment.ACK, fin: segment.FIN, rst: segment.RST, psh: segment.PSH}
}

// requireEchoTo requires that a hairpinned echo came back to the client from
// the external address under the identifier given, as the request it is.
func requireEchoTo(t testing.TB, packet gopacket.Packet, to netip.Addr, identifier uint16, externalAddress netip.Addr) {
	t.Helper()
	kind, _ := icmpTypeCode(t, packet)
	require.Equal(t, uint8(layers.ICMPv6TypeEchoRequest), kind, "the echo comes back as the request it is")
	source, destination := addressesOf(t, packet)
	require.Equal(t, synthesized(nat64Prefix, externalAddress.String()), source, "the echo comes from the sender's external address")
	require.Equal(t, to, destination, "the echo reaches the client its address stands for")
	echo := packet.Layer(layers.LayerTypeICMPv6Echo).(*layers.ICMPv6Echo)
	require.Equal(t, identifier, echo.Identifier, "the echo returns under the identifier the client chose")
	requireValidICMPChecksum(t, packet)
}

// Test_NAT64s_Hairpin_ReachesThePeerWithASession verifies that a datagram to
// a peer's identity reaches it once it holds a session towards the sender.
//
// Until then it is missed. The wan lookup of the hairpin is the one return
// traffic meets: it serves the peer only while the peer sent towards the
// sender's external identity, and it refreshes that session as return
// traffic does.
func Test_NAT64s_Hairpin_ReachesThePeerWithASession(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	// Each client's flow to the remote gives it an external port.
	own := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
	other := openFlow(t, nat64s, udpFlow, p.peer, p.remoteUnderPrefix, peerPort, remotePort)
	towardsPeer := lanKeyOf(p.client, clientPort, p.poolUnderPrefix, other, protocolUDP)

	// The peer holds no session towards the client's identity yet: the
	// hairpinned datagram is missed, counted there and as a hairpin.
	//
	// The client's session towards the peer is recorded all the same.
	nat64s.advanceTo(t, startTime.Add(time.Second))
	allDropped(t, nat64s.lanRound(t, udpFrame(t, p.client, p.poolUnderPrefix, clientPort, other, nil)), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_hairpin_missed"))
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_wan_state_miss"))
	require.Equal(t, startTime.Add(time.Second), lanSession(t, nat64s.sessions.Tables()[0], towardsPeer).updatedAt, "the client's session towards the peer's identity")

	// The peer's datagram to the client's identity arrives from the peer's
	// external port and refreshes the client's session.
	nat64s.advanceTo(t, startTime.Add(2*time.Second))
	arrived := oneOutput(t, nat64s.lanRound(t, udpFrame(t, p.peer, p.poolUnderPrefix, peerPort, own, nil)))
	requireHairpinnedTo(t, arrived, p.client, clientPort, p.pool, other)
	require.Equal(t, startTime.Add(2*time.Second), lanSession(t, nat64s.sessions.Tables()[0], towardsPeer).updatedAt, "the hairpinned datagram refreshes the client's session")
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_hairpinned"))

	// And the client's again reaches the peer.
	back := oneOutput(t, nat64s.lanRound(t, udpFrame(t, p.client, p.poolUnderPrefix, clientPort, other, nil)))
	requireHairpinnedTo(t, back, p.peer, peerPort, p.pool, own)
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_hairpinned"))
}

// Test_NAT64s_Hairpin_TCPSegmentsCarryTheHandshakeBetweenPeers verifies
// that a handshake's segments pass through the hairpin with their flags.
//
// A peer's first SYN is missed until the other peer has a session towards
// it, as any hairpinned packet is. The SYN that reaches a peer establishes
// that peer's session, as a remote's answer does, and so does the answer.
func Test_NAT64s_Hairpin_TCPSegmentsCarryTheHandshakeBetweenPeers(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	own := openClientFlow(t, nat64s, tcpFlow, p.remoteUnderPrefix)
	other := openFlow(t, nat64s, tcpFlow, p.peer, p.remoteUnderPrefix, peerPort, remotePort)
	towardsPeer := lanKeyOf(p.client, clientPort, p.poolUnderPrefix, other, protocolTCP)
	towardsClient := lanKeyOf(p.peer, peerPort, p.poolUnderPrefix, own, protocolTCP)

	// The peer's SYN is missed: the client has sent nothing towards the
	// peer's identity yet.
	allDropped(t, nat64s.lanRound(t, tcpFrame(t, p.peer, p.poolUnderPrefix, peerPort, own, tcpFlags{syn: true})), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_hairpin_missed"))

	// The client's SYN reaches the peer and establishes the peer's session.
	arrived := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, p.client, p.poolUnderPrefix, clientPort, other, tcpFlags{syn: true})))
	requireHairpinnedTo(t, arrived, p.peer, peerPort, p.pool, own)
	require.Equal(t, tcpFlags{syn: true}, flagsOf(arrived.TransportLayer().(*layers.TCP)))
	require.True(t, lanSession(t, nat64s.sessions.Tables()[0], towardsClient).established, "the peer's session towards the client")

	// The peer's answering SYN reaches the client and establishes the
	// client's session in turn.
	answer := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, p.peer, p.poolUnderPrefix, peerPort, own, tcpFlags{syn: true, ack: true})))
	requireHairpinnedTo(t, answer, p.client, clientPort, p.pool, other)
	require.Equal(t, tcpFlags{syn: true, ack: true}, flagsOf(answer.TransportLayer().(*layers.TCP)))
	require.True(t, lanSession(t, nat64s.sessions.Tables()[0], towardsPeer).established, "the client's session towards the peer")

	// And the client's acknowledgement closes the handshake.
	acknowledgement := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, p.client, p.poolUnderPrefix, clientPort, other, tcpFlags{ack: true})))
	requireHairpinnedTo(t, acknowledgement, p.peer, peerPort, p.pool, own)
	require.Equal(t, tcpFlags{ack: true}, flagsOf(acknowledgement.TransportLayer().(*layers.TCP)))
	require.Equal(t, uint64(3), nat64s.moduleCounter(t, "nat64s_hairpinned"))
}

// Test_NAT64s_Hairpin_EchoToTheSendersOwnIdentityReturnsToIt verifies that
// an echo to its sender's own identity comes back to it as the request.
//
// The wan side reads an echo by its type, never as an error by what its
// payload holds: a payload shaped like the packet an error quotes sends
// nothing to anybody.
func Test_NAT64s_Hairpin_EchoToTheSendersOwnIdentityReturnsToIt(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	openClientFlow(t, nat64s, echoFlow, p.remoteUnderPrefix)
	// The payload: the client's datagram to the remote as it left, an IPv4
	// header and a UDP header.
	datagram := derivedPort(p.client, clientPort, protocolUDP, 1024, 1040)
	shaped := udpFlow.quoted(t, p.pool, p.remote, datagram, remotePort, false, nil)

	result := nat64s.lanRound(t, echoFlow.frame(t, p.client, p.poolUnderPrefix, echoID, 0, false, shaped))
	require.Len(t, result.Output, 1, "the round put out one frame")
	require.Empty(t, result.Drop)
	frame := result.Output[0]
	requireEchoTo(t, xpacket.ParseEtherPacket(frame), p.client, echoID, p.pool)
	require.Equal(t, shaped, frame[len(frame)-len(shaped):], "the echo carries its payload untouched")
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_hairpinned"))
}

// Test_NAT64s_Hairpin_OwnSegmentEstablishesNothing verifies that a client's
// own segment through the hairpin establishes nothing.
//
// A client addressing its own external identity finds its own session on
// the wan lookup. Its own SYN is nobody's answer: the session stays
// unanswered and expires on the transitory lifetime.
func Test_NAT64s_Hairpin_OwnSegmentEstablishesNothing(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, lifetimeConfig())
	own := openClientFlow(t, nat64s, tcpFlow, p.remoteUnderPrefix)
	ownIdentity := lanKeyOf(p.client, clientPort, p.poolUnderPrefix, own, protocolTCP)

	// The client's SYN to its own external identity comes back to it.
	back := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, p.client, p.poolUnderPrefix, clientPort, own, tcpFlags{syn: true})))
	requireHairpinnedTo(t, back, p.client, clientPort, p.pool, own)
	require.False(t, lanSession(t, nat64s.sessions.Tables()[0], ownIdentity).established, "the client's own SYN establishes nothing")

	// Five minutes on, past the transitory lifetime and short of the
	// established one, its next segment finds no session: an ACK opens none.
	nat64s.advanceTo(t, startTime.Add(5*time.Minute))
	allDropped(t, nat64s.lanRound(t, tcpFrame(t, p.client, p.poolUnderPrefix, clientPort, own, tcpFlags{ack: true})), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_not_syn"))
}

// Test_NAT64s_Hairpin_SegmentOfAnotherEndpointEstablishes verifies that a
// segment establishes its session unless its sender is its own client.
//
// Another client speaking from the client's port, and the client speaking
// from another port, answer the session each like any remote would: both
// the address and the port of the sender must be the client's own.
func Test_NAT64s_Hairpin_SegmentOfAnotherEndpointEstablishes(t *testing.T) {
	p := partiesOf()
	cases := []struct {
		name   string
		source netip.Addr
		// The port the sender speaks from, the client's own in the first
		// case.
		port uint16
	}{
		{name: "another client at the client's own port", source: p.peer, port: clientPort},
		{name: "the client at another port", source: p.client, port: clientPort + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			// Under the narrow window every flow leaves under an allocated
			// port: the client's own, and that of the sender's identity.
			//
			// The client's session runs to that identity.
			own := derivedPort(p.client, clientPort, protocolTCP, 1024, 1040)
			identity := derivedPort(tc.source, tc.port, protocolTCP, 1024, 1040)
			session := lanKeyOf(p.client, clientPort, p.poolUnderPrefix, identity, protocolTCP)

			// The client's SYN opens its session towards the sender's
			// identity. The hairpin misses it: the sender holds no session yet.
			allDropped(t, nat64s.lanRound(t, tcpFrame(t, p.client, p.poolUnderPrefix, clientPort, identity, tcpFlags{syn: true})), 1)
			require.False(t, lanSession(t, nat64s.sessions.Tables()[0], session).established, "the session stands open and unanswered")

			// The sender's SYN to the client's identity comes back to the
			// client and answers its session.
			back := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, tc.source, p.poolUnderPrefix, tc.port, own, tcpFlags{syn: true})))
			requireHairpinnedTo(t, back, p.client, clientPort, p.pool, identity)
			require.True(t, lanSession(t, nat64s.sessions.Tables()[0], session).established, "the segment answers the session")
		})
	}
}

// Test_NAT64s_Hairpin_ErrorReachesThePeer verifies that an error about a
// hairpinned packet reaches the peer that sent it.
//
// Sent by the client or by a router on the way to it, the error quotes a
// packet of the peer's flow as the client received it and reaches the peer
// quoting it as the peer sends its packets, its checksum repaired. Until
// the peer holds a session towards the client the error is missed as the
// packet was: the wan lookup of the hairpin is the same.
func Test_NAT64s_Hairpin_ErrorReachesThePeer(t *testing.T) {
	p := partiesOf()
	payload := []byte("answer")
	for _, tc := range []flowKind{udpFlow, tcpFlow} {
		for _, sender := range []struct {
			name    string
			address netip.Addr
		}{
			{name: "the client", address: p.client},
			{name: "a router on the way to the client", address: netip.MustParseAddr(routerAddress)},
		} {
			t.Run(tc.name+"/"+sender.name, func(t *testing.T) {
				nat64s := setupNAT64s(t, narrowConfig())
				own := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
				other := openFlow(t, nat64s, tc, p.peer, p.remoteUnderPrefix, peerPort, remotePort)
				// The error about the peer's packet, addressed to the sender of
				// the quoted packet: the peer's external identity.
				aboutIt := func() []byte {
					received := tc.quoted(t, p.poolUnderPrefix, p.client, other, clientPort, false, payload)
					return v6ErrorFrame(t, sender.address, p.poolUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{}, received)
				}

				// The client's packet is missed, and so is the error about a
				// packet the peer has not sent.
				//
				// The peer holds no session towards the client's identity yet.
				allDropped(t, nat64s.lanRound(t, tc.open(t, p.client, p.poolUnderPrefix, clientPort, other)), 1)
				allDropped(t, nat64s.lanRound(t, aboutIt()), 1)
				require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_hairpin_missed"))

				// The peer's packet arrives, and the error with it.
				arrived := oneOutput(t, nat64s.lanRound(t, tc.open(t, p.peer, p.poolUnderPrefix, peerPort, own)))
				requireHairpinnedTo(t, arrived, p.client, clientPort, p.pool, other)
				delivered := oneOutput(t, nat64s.lanRound(t, aboutIt()))
				kind, code := icmpTypeCode(t, delivered)
				require.Equal(t, uint8(layers.ICMPv6TypeDestinationUnreachable), kind)
				require.Equal(t, v6PortUnreachable, code)
				source, destination := addressesOf(t, delivered)
				require.Equal(t, p.poolUnderPrefix, source, "the error comes from the client's external identity")
				require.Equal(t, p.peer, destination, "the error reaches the peer whose packet it is about")
				// The quote is the peer's packet as the peer sends its packets,
				// its checksum repaired.
				sent := tc.quoted(t, p.peer, p.poolUnderPrefix, peerPort, own, false, payload)
				require.Equal(t, sent[40:], quotedBytes(t, delivered)[40:], "the quote as the peer sends its packets, checksum included")
				requireValidICMPChecksum(t, delivered)
				require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_hairpinned"))
				require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_wan_state_miss"))
			})
		}
	}
}

// Test_NAT64s_Hairpin_NoPacketOffTheIpv4InterfaceCarriesAPoolAddress
// verifies that no such packet reaches a client through a hairpin session.
//
// Off the IPv4 interface four packets are spoofed: a datagram with a pool
// address for its source, an error from one and an error quoting a hairpin
// flow, each finding no session, and an error from one quoting what no
// session is keyed on, refused for its quote first.
func Test_NAT64s_Hairpin_NoPacketOffTheIpv4InterfaceCarriesAPoolAddress(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	own := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
	other := openFlow(t, nat64s, udpFlow, p.peer, p.remoteUnderPrefix, peerPort, remotePort)
	// Both clients hold a session towards the other's identity, so that the
	// peer's datagram reaches the client through the hairpin.
	nat64s.lanRound(t, udpFrame(t, p.client, p.poolUnderPrefix, clientPort, other, nil))
	requireHairpinnedTo(t, oneOutput(t, nat64s.lanRound(t, udpFrame(t, p.peer, p.poolUnderPrefix, peerPort, own, nil))), p.client, clientPort, p.pool, other)
	misses := nat64s.moduleCounter(t, "nat64s_wan_state_miss")
	translated := nat64s.moduleCounter(t, "nat64s_translated_v4_to_v6")

	// The peer's datagram as it went through the hairpin, off the IPv4
	// interface: the peer's identity spoofed, reaching nobody.
	allDropped(t, nat64s.wanRound(t, udpFrame(t, p.pool, p.pool, other, own, nil)), 1)
	require.Equal(t, misses+1, nat64s.moduleCounter(t, "nat64s_wan_state_miss"), "the spoofed datagram finds no session")

	unreachable := uint8(layers.ICMPv4TypeDestinationUnreachable)

	// And so is an error about it: only the hairpin brings one that quotes
	// a hairpin flow.
	aboutPeer := v4ErrorFrame(t, p.remote, p.pool, unreachable, v4PortUnreachable, [4]byte{}, udpFlow.quoted(t, p.pool, p.pool, other, own, false, nil))
	allDropped(t, nat64s.wanRound(t, aboutPeer), 1)
	require.Equal(t, misses+2, nat64s.moduleCounter(t, "nat64s_wan_state_miss"), "the error about the hairpin flow finds no session")

	// And an error from a pool address about the client's ordinary datagram
	// to the remote: only the hairpin sends one from there.
	aboutClient := v4ErrorFrame(t, p.pool, p.pool, unreachable, v4PortUnreachable, [4]byte{}, udpFlow.quoted(t, p.pool, p.remote, own, remotePort, false, nil))
	allDropped(t, nat64s.wanRound(t, aboutClient), 1)
	require.Equal(t, misses+3, nat64s.moduleCounter(t, "nat64s_wan_state_miss"), "the error from a pool address finds no session")
	require.Equal(t, translated, nat64s.moduleCounter(t, "nat64s_translated_v4_to_v6"), "nothing of it reaches a client")

	// And an error from one about a datagram of a protocol no session is
	// keyed on: refused for its quote before the rule of the pool.
	unkeyed := v4ErrorFrame(t, p.pool, p.pool, unreachable, v4PortUnreachable, [4]byte{}, withProtocol(udpFlow.quoted(t, p.pool, p.remote, own, remotePort, false, nil), unkeyedProtocol))
	allDropped(t, nat64s.wanRound(t, unkeyed), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_icmp_unsupported"), "refused for its quote")
	require.Equal(t, misses+3, nat64s.moduleCounter(t, "nat64s_wan_state_miss"), "no miss for it")
}

// Test_NAT64s_Hairpin_SharedSourcePortOnOnePoolAddressReachesNoPeer verifies
// that two clients keeping one source port do not hairpin to each other.
//
// The first client's session holds the external port the second addresses
// as its peer's: the first client's own packets return to it, and the
// second's are missed.
func Test_NAT64s_Hairpin_SharedSourcePortOnOnePoolAddressReachesNoPeer(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, sessionConfig())

	// The client's datagram to the peer's identity returns to the client.
	back := oneOutput(t, nat64s.lanRound(t, udpFrame(t, p.client, p.poolUnderPrefix, clientPort, clientPort, nil)))
	requireHairpinnedTo(t, back, p.client, clientPort, p.pool, clientPort)

	// The peer's to the client's identity is missed.
	allDropped(t, nat64s.lanRound(t, udpFrame(t, p.peer, p.poolUnderPrefix, clientPort, clientPort, nil)), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_hairpin_missed"))
}

// Test_NAT64s_Hairpin_CrossesThePoolAddresses verifies that a hairpin finds
// each side's wan entry though the two translate to different pool addresses.
func Test_NAT64s_Hairpin_CrossesThePoolAddresses(t *testing.T) {
	p := partiesOf()
	pool := []netip.Addr{p.pool, netip.MustParseAddr(otherPoolAddress)}
	// An identifier both clients echo under: inside the window, so each
	// keeps it, and one that draws them different pool addresses.
	identifier := echoID
	for derivedPoolAddress(p.client, identifier, protocolICMP, pool) == derivedPoolAddress(p.peer, identifier, protocolICMP, pool) {
		identifier++
	}
	ownAddress := derivedPoolAddress(p.client, identifier, protocolICMP, pool)
	otherAddress := derivedPoolAddress(p.peer, identifier, protocolICMP, pool)
	config := sessionConfig()
	config.Pool = pool
	nat64s := setupNAT64s(t, config)
	toClient := echoFrame(t, p.peer, synthesized(nat64Prefix, ownAddress.String()), identifier, false)
	toPeer := echoFrame(t, p.client, synthesized(nat64Prefix, otherAddress.String()), identifier, false)

	// The peer's echo to the client's identity is missed until the client
	// holds a session towards the peer's.
	allDropped(t, nat64s.lanRound(t, toClient), 1)

	// The client's echo to the peer's identity reaches the peer from the
	// client's address of the pool.
	requireEchoTo(t, oneOutput(t, nat64s.lanRound(t, toPeer)), p.peer, identifier, ownAddress)

	// And the peer's reaches the client in turn.
	requireEchoTo(t, oneOutput(t, nat64s.lanRound(t, toClient)), p.client, identifier, otherAddress)
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_hairpinned"))
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_hairpin_missed"))
}
