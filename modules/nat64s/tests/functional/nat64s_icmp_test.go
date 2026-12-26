package nat64s_test

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
)

// The codes of the ICMP errors the scenarios send, and the type and the
// protocol of two messages they refuse.
const (
	v4PortUnreachable     uint8 = 3
	v4FragmentationNeeded uint8 = 4
	v6PortUnreachable     uint8 = 4
	// The highest type reserved for ICMPv6 errors.
	v6ReservedError uint8 = 127
	// A protocol no session is keyed on: SCTP's number.
	unkeyedProtocol uint8 = 132
)

// routerAddress is a router between the gateway and a client, under no
// configured prefix.
const routerAddress = "2001:db8:1::1"

// flowKind drives one protocol a session is keyed on through the scenarios:
// how its packets are built and where a quoted one holds its checksum.
type flowKind struct {
	name     string
	protocol uint16
	// identifier marks an echo, whose identifier serves as both its ports.
	identifier bool
	// checksum is the byte of the transport header its checksum lies at.
	checksum int
	// open builds the first packet of a flow: a SYN for TCP.
	open func(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16) []byte
	// transport builds the transport layers of a message between the ports
	// over the network given, its checksum computed over it.
	//
	// The answer marks the remote's message, an echo's reply.
	transport func(t testing.TB, network gopacket.NetworkLayer, sourcePort, destinationPort uint16, answer bool, payload []byte) []gopacket.SerializableLayer
	// externalPort reads the port a translated packet of the kind left
	// under: the source port, or an echo's identifier.
	externalPort func(t testing.TB, packet gopacket.Packet) uint16
}

// udpTransport builds a datagram's transport layers; the answer changes
// nothing to a datagram.
func udpTransport(t testing.TB, network gopacket.NetworkLayer, sourcePort, destinationPort uint16, _ bool, payload []byte) []gopacket.SerializableLayer {
	t.Helper()
	return checksummed(t, network, &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}, gopacket.Payload(payload))
}

// tcpTransport builds a segment's transport layers; the answer changes
// nothing to a segment.
func tcpTransport(t testing.TB, network gopacket.NetworkLayer, sourcePort, destinationPort uint16, _ bool, payload []byte) []gopacket.SerializableLayer {
	t.Helper()
	segment := &layers.TCP{SrcPort: layers.TCPPort(sourcePort), DstPort: layers.TCPPort(destinationPort), Seq: 1, Ack: 1, Window: 0xffff}
	return checksummed(t, network, segment, gopacket.Payload(payload))
}

// echoTransport builds an echo: a request, or the reply the answer marks,
// under the identifier of its source port.
func echoTransport(t testing.TB, network gopacket.NetworkLayer, identifier, _ uint16, answer bool, payload []byte) []gopacket.SerializableLayer {
	t.Helper()
	if _, ipv4 := network.(*layers.IPv4); ipv4 {
		kind := uint8(layers.ICMPv4TypeEchoRequest)
		if answer {
			kind = uint8(layers.ICMPv4TypeEchoReply)
		}
		echo := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(kind, 0), Id: identifier, Seq: 7}
		return checksummed(t, network, echo, gopacket.Payload(payload))
	}
	kind := uint8(layers.ICMPv6TypeEchoRequest)
	if answer {
		kind = uint8(layers.ICMPv6TypeEchoReply)
	}
	echo := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(kind, 0)}
	body := &layers.ICMPv6Echo{Identifier: identifier, SeqNumber: 7}
	return checksummed(t, network, echo, body, gopacket.Payload(payload))
}

// sourcePortOf reads the source port of a translated datagram or segment.
func sourcePortOf(t testing.TB, packet gopacket.Packet) uint16 {
	t.Helper()
	_, _, sourcePort, _ := endpoints(t, packet)
	return sourcePort
}

// flows are the three protocols a session is keyed on.
var flows = []flowKind{
	{
		name:     "udp",
		protocol: protocolUDP,
		checksum: 6,
		open: func(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16) []byte {
			return udpFrame(t, source, destination, sourcePort, destinationPort, nil)
		},
		transport:    udpTransport,
		externalPort: sourcePortOf,
	},
	{
		name:     "tcp",
		protocol: protocolTCP,
		checksum: 16,
		open: func(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16) []byte {
			return tcpFrame(t, source, destination, sourcePort, destinationPort, tcpFlags{syn: true})
		},
		transport:    tcpTransport,
		externalPort: sourcePortOf,
	},
	{
		name:       "icmp",
		protocol:   protocolICMP,
		identifier: true,
		checksum:   2,
		open: func(t testing.TB, source, destination netip.Addr, _, _ uint16) []byte {
			return echoFrame(t, source, destination, echoID, false)
		},
		transport: echoTransport,
		externalPort: func(t testing.TB, packet gopacket.Packet) uint16 {
			t.Helper()
			return packet.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4).Id
		},
	},
}

// udpFlow, tcpFlow and echoFlow are the three kinds of the scenarios.
var (
	udpFlow  = flows[0]
	tcpFlow  = flows[1]
	echoFlow = flows[2]
)

// wireProtocol returns the IP protocol number the kind travels under in the
// family of the flag.
func (m flowKind) wireProtocol(ipv4 bool) layers.IPProtocol {
	switch {
	case !m.identifier:
		return layers.IPProtocol(m.protocol)
	case ipv4:
		return layers.IPProtocolICMPv4
	}
	return layers.IPProtocolICMPv6
}

// parties are the addresses the scenarios address.
type parties struct {
	client netip.Addr
	// peer is a second client, the first one's counterpart in a hairpin.
	peer   netip.Addr
	remote netip.Addr
	pool   netip.Addr
	// poolUnderPrefix and remoteUnderPrefix are the pool address and the
	// remote as each stands under the NAT64 prefix.
	poolUnderPrefix   netip.Addr
	remoteUnderPrefix netip.Addr
}

// partiesOf returns the parties of the scenarios.
func partiesOf() parties {
	return parties{
		client:            netip.MustParseAddr(clientAddress),
		peer:              netip.MustParseAddr(otherClientAddress),
		remote:            netip.MustParseAddr(remoteAddress),
		pool:              netip.MustParseAddr(poolAddress),
		poolUnderPrefix:   synthesized(nat64Prefix, poolAddress),
		remoteUnderPrefix: synthesized(nat64Prefix, remoteAddress),
	}
}

// narrowConfig returns the session configuration under a window the client's
// port and the echo's identifier lie outside of.
//
// A flow so leaves under an allocated port, never its own.
func narrowConfig() nat64shm.Config {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	return config
}

// quoted returns an IP packet of the family of the addresses carrying the
// kind's message, without its link header: what an error quotes of it.
func (m flowKind) quoted(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16, answer bool, payload []byte) []byte {
	t.Helper()
	header, network, _ := ipHeader(source, destination, m.wireProtocol(source.Is4()))
	return serialize(t, append([]gopacket.SerializableLayer{header}, m.transport(t, network, sourcePort, destinationPort, answer, payload)...)...)
}

// frame is quoted with the link header.
func (m flowKind) frame(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16, answer bool, payload []byte) []byte {
	t.Helper()
	protocol := m.wireProtocol(source.Is4())
	header, network, family := ipHeader(source, destination, protocol)
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, m.transport(t, network, sourcePort, destinationPort, answer, payload)...)...)
}

// openFlow sends the first packet of the kind's flow from the source on the
// ports to the destination, and returns the external port it leaves under.
func openFlow(t testing.TB, nat64s *fixture, kind flowKind, source, destination netip.Addr, sourcePort, destinationPort uint16) uint16 {
	t.Helper()
	out := oneOutput(t, nat64s.lanRound(t, kind.open(t, source, destination, sourcePort, destinationPort)))
	return kind.externalPort(t, out)
}

// openClientFlow opens the client's flow of the kind to the destination.
func openClientFlow(t testing.TB, nat64s *fixture, kind flowKind, destination netip.Addr) uint16 {
	sourcePort, destinationPort := kind.clientPorts()
	return openFlow(t, nat64s, kind, netip.MustParseAddr(clientAddress), destination, sourcePort, destinationPort)
}

// clientPorts returns the ports the client's flow of the kind opens with: an
// echo's identifier as both.
func (m flowKind) clientPorts() (sourcePort, destinationPort uint16) {
	if m.identifier {
		return echoID, echoID
	}
	return clientPort, remotePort
}

// externalPorts returns the ports of the same flow as it leaves towards the
// remote.
func (m flowKind) externalPorts(external uint16) (sourcePort, destinationPort uint16) {
	if m.identifier {
		return external, external
	}
	return external, remotePort
}

// lanEntry returns the client's entry of the kind's flow to the remote, or
// nil without one.
func (m flowKind) lanEntry(t testing.TB, nat64s *fixture) *session {
	t.Helper()
	sourcePort, destinationPort := m.clientPorts()
	return lanSession(t, nat64s.sessions.Tables()[0], lanKeyOf(netip.MustParseAddr(clientAddress), sourcePort, synthesized(nat64Prefix, remoteAddress), destinationPort, m.protocol))
}

// wanEntry returns the remote's entry of the kind's flow on the external
// port, or nil without one.
func (m flowKind) wanEntry(t testing.TB, nat64s *fixture, external uint16) *session {
	t.Helper()
	sourcePort, destinationPort := m.externalPorts(external)
	return wanSession(t, nat64s.sessions.Tables()[1], wanKeyOf(sourcePort, netip.MustParseAddr(remoteAddress), destinationPort, m.protocol))
}

// quotedPacket returns an IP packet of the transport layers given, without
// its link header.
func quotedPacket(t testing.TB, source, destination netip.Addr, protocol layers.IPProtocol, transport ...gopacket.SerializableLayer) []byte {
	t.Helper()
	header, network, _ := ipHeader(source, destination, protocol)
	return serialize(t, append([]gopacket.SerializableLayer{header}, checksummed(t, network, transport...)...)...)
}

// v6ErrorFrame returns the ICMPv6 error of the type and the code between the
// endpoints, its four data bytes followed by the quoted IPv6 packet.
func v6ErrorFrame(t testing.TB, source, destination netip.Addr, kind, code uint8, data [4]byte, quoted []byte) []byte {
	t.Helper()
	header, network, family := ipHeader(source, destination, layers.IPProtocolICMPv6)
	message := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(kind, code)}
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, checksummed(t, network, message, gopacket.Payload(append(data[:], quoted...)))...)...)
}

// v4ErrorFrame is v6ErrorFrame for an ICMPv4 error quoting an IPv4 packet.
func v4ErrorFrame(t testing.TB, source, destination netip.Addr, kind, code uint8, data [4]byte, quoted []byte) []byte {
	t.Helper()
	header, network, family := ipHeader(source, destination, layers.IPProtocolICMPv4)
	message := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(kind, code), Id: binary.BigEndian.Uint16(data[:2]), Seq: binary.BigEndian.Uint16(data[2:])}
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, checksummed(t, network, message, gopacket.Payload(quoted))...)...)
}

// icmpTypeCode returns the type and the code of a packet's ICMP message.
func icmpTypeCode(t testing.TB, packet gopacket.Packet) (kind, code uint8) {
	t.Helper()
	if message, ok := packet.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4); ok {
		return message.TypeCode.Type(), message.TypeCode.Code()
	}
	message, ok := packet.Layer(layers.LayerTypeICMPv6).(*layers.ICMPv6)
	require.True(t, ok, "the packet carries an ICMP message")
	return message.TypeCode.Type(), message.TypeCode.Code()
}

// quotedBytes returns the IP packet an error quotes, behind its message
// header.
func quotedBytes(t testing.TB, errorPacket gopacket.Packet) []byte {
	t.Helper()
	if message, ok := errorPacket.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4); ok {
		return message.LayerPayload()
	}
	message, ok := errorPacket.Layer(layers.LayerTypeICMPv6).(*layers.ICMPv6)
	require.True(t, ok, "the packet carries an ICMP message")
	payload := message.LayerPayload()
	require.GreaterOrEqual(t, len(payload), 8, "the error holds its data bytes and a quote")
	return payload[4:]
}

// messageOf returns the ICMP message of an error frame together with its
// quote, without its link and IP headers.
func messageOf(frame []byte) []byte {
	return gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default).NetworkLayer().LayerPayload()
}

// quotedTransport returns the header of the quoted IP packet's transport, as
// far as the quote holds it.
func quotedTransport(quote []byte) []byte {
	if quote[0]>>4 == 4 {
		return quote[int(quote[0]&0x0f)*4:]
	}
	return quote[40:]
}

// quotedAddresses returns the source and the destination of the quoted IP
// packet.
func quotedAddresses(quote []byte) (source, destination netip.Addr) {
	if quote[0]>>4 == 4 {
		return netip.AddrFrom4([4]byte(quote[12:16])), netip.AddrFrom4([4]byte(quote[16:20]))
	}
	return netip.AddrFrom16([16]byte(quote[8:24])), netip.AddrFrom16([16]byte(quote[24:40]))
}

// quotedPorts returns the ports of a quoted transport header of the kind, an
// echo's identifier as both.
func (m flowKind) quotedPorts(transport []byte) (sourcePort, destinationPort uint16) {
	if m.identifier {
		identifier := binary.BigEndian.Uint16(transport[4:6])
		return identifier, identifier
	}
	return binary.BigEndian.Uint16(transport[0:2]), binary.BigEndian.Uint16(transport[2:4])
}

// checksumOf returns the checksum the transport header of the IP packet
// carries.
func (m flowKind) checksumOf(ip []byte) uint16 {
	return binary.BigEndian.Uint16(quotedTransport(ip)[m.checksum:])
}

// behindHopByHop puts a hop-by-hop header of one row in front of the quoted
// IPv6 packet's transport.
func behindHopByHop(quote []byte) []byte {
	header := slices.Clone(quote[:40])
	header[6] = uint8(layers.IPProtocolIPv6HopByHop)
	binary.BigEndian.PutUint16(header[4:6], binary.BigEndian.Uint16(header[4:6])+8)
	return slices.Concat(header, []byte{uint8(layers.IPProtocolUDP), 0, 1, 4, 0, 0, 0, 0}, quote[40:])
}

// withProtocol declares the quoted IP packet's transport of another protocol.
func withProtocol(quote []byte, protocol uint8) []byte {
	quoted := slices.Clone(quote)
	if quoted[0]>>4 == 4 {
		quoted[9] = protocol
	} else {
		quoted[6] = protocol
	}
	return quoted
}

// withHeaderLength declares the quoted IPv4 header of the length given.
func withHeaderLength(quote []byte, length int) []byte {
	quoted := slices.Clone(quote)
	quoted[0] = 0x40 | byte(length/4)
	return quoted
}

// withFragment marks the quoted IPv4 packet as a fragment other than the
// first.
func withFragment(quote []byte) []byte {
	quoted := slices.Clone(quote)
	binary.BigEndian.PutUint16(quoted[6:8], 1)
	return quoted
}

// shorterThanItsHeader makes the quoted IPv4 packet declare less bytes
// than its own header.
func shorterThanItsHeader(quote []byte) []byte {
	quoted := slices.Clone(quote)
	binary.BigEndian.PutUint16(quoted[2:4], 16)
	return quoted
}

// withOptions puts four option bytes behind the quoted IPv4 header.
func withOptions(quote []byte) []byte {
	quoted := slices.Concat(quote[:20], make([]byte, 4), quote[20:])
	quoted[0] = 0x46
	binary.BigEndian.PutUint16(quoted[2:4], binary.BigEndian.Uint16(quoted[2:4])+4)
	return quoted
}

// mtuOf returns the next-hop MTU of an ICMPv4 Fragmentation Needed error or
// of an ICMPv6 Packet Too Big one.
func mtuOf(t testing.TB, packet gopacket.Packet) uint32 {
	t.Helper()
	if message, ok := packet.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4); ok {
		return uint32(message.Seq)
	}
	message, ok := packet.Layer(layers.LayerTypeICMPv6).(*layers.ICMPv6)
	require.True(t, ok, "the packet carries an ICMP message")
	return binary.BigEndian.Uint32(message.LayerPayload()[:4])
}

// Test_NAT64s_ICMP_RemoteErrorReachesTheClient verifies that an ICMPv4
// error about a live session's packet reaches its client over IPv6.
//
// The error comes from the remote under the session's prefix and quotes the
// client's own packet as the client sent it, its address and its port, not
// the public ones the remote saw. It refreshes nothing.
func Test_NAT64s_ICMP_RemoteErrorReachesTheClient(t *testing.T) {
	p := partiesOf()
	for _, tc := range flows {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			allocated := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
			lanBefore, wanBefore := tc.lanEntry(t, nat64s), tc.wanEntry(t, nat64s, allocated)
			require.NotNil(t, lanBefore, "the lan entry of the flow")
			require.NotNil(t, wanBefore, "the wan entry of the flow")

			// The client's packet as the remote saw it: from the public
			// address and the allocated port.
			externalSource, externalDestination := tc.externalPorts(allocated)
			outbound := tc.quoted(t, p.pool, p.remote, externalSource, externalDestination, false, []byte("query"))
			nat64s.advanceTo(t, startTime.Add(30*time.Second))
			out := oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, outbound)))

			kind, code := icmpTypeCode(t, out)
			require.Equal(t, uint8(layers.ICMPv6TypeDestinationUnreachable), kind)
			require.Equal(t, v6PortUnreachable, code)
			requireValidICMPChecksum(t, out)
			source, destination := addressesOf(t, out)
			require.Equal(t, p.remoteUnderPrefix, source, "the error comes from under the session's prefix")
			require.Equal(t, p.client, destination)

			quote := quotedBytes(t, out)
			source, destination = quotedAddresses(quote)
			require.Equal(t, p.client, source, "the quoted packet is the client's own")
			require.Equal(t, p.remoteUnderPrefix, destination)
			clientSource, clientDestination := tc.clientPorts()
			sourcePort, destinationPort := tc.quotedPorts(quotedTransport(quote))
			require.Equal(t, clientSource, sourcePort, "the quoted port is the client's own")
			require.Equal(t, clientDestination, destinationPort)

			// An error refreshes nothing.
			require.Equal(t, lanBefore.updatedAt, tc.lanEntry(t, nat64s).updatedAt, "the lan entry")
			require.Equal(t, wanBefore.updatedAt, tc.wanEntry(t, nat64s, allocated).updatedAt, "the wan entry")
			require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_translated_v4_to_v6"))
		})
	}
}

// Test_NAT64s_ICMP_ClientErrorReachesTheRemote verifies that an ICMPv6
// error about a packet the client received reaches the remote over IPv4.
//
// The error leaves from the session's public address and quotes the remote's
// packet as the remote sent it, to the public address and the allocated
// port, not the client's own. It refreshes nothing.
func Test_NAT64s_ICMP_ClientErrorReachesTheRemote(t *testing.T) {
	p := partiesOf()
	for _, tc := range flows {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			allocated := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
			lanBefore, wanBefore := tc.lanEntry(t, nat64s), tc.wanEntry(t, nat64s, allocated)
			require.NotNil(t, lanBefore, "the lan entry of the flow")
			require.NotNil(t, wanBefore, "the wan entry of the flow")

			// The remote's packet as the client received it: to the client's
			// own address and port.
			clientSource, clientDestination := tc.clientPorts()
			inbound := tc.quoted(t, p.remoteUnderPrefix, p.client, clientDestination, clientSource, true, []byte("answer"))
			nat64s.advanceTo(t, startTime.Add(30*time.Second))
			out := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{}, inbound)))
			requireErrorToTheRemote(t, out, tc, p, allocated, v4PortUnreachable)

			// An error refreshes nothing.
			require.Equal(t, lanBefore.updatedAt, tc.lanEntry(t, nat64s).updatedAt, "the lan entry")
			require.Equal(t, wanBefore.updatedAt, tc.wanEntry(t, nat64s, allocated).updatedAt, "the wan entry")
			require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_translated_v6_to_v4"), "the flow's first packet and the error")
		})
	}
}

// Test_NAT64s_ICMP_ErrorSenderIsNotHeldToTheSessionsClient verifies that
// an error's sender is not held to the client of its session.
//
// Another client's port unreachable and a router's packet too big, from an
// address that side forwards, each leave under the public address of the
// session its quote names.
func Test_NAT64s_ICMP_ErrorSenderIsNotHeldToTheSessionsClient(t *testing.T) {
	p := partiesOf()
	unreachable, tooBig := uint8(layers.ICMPv6TypeDestinationUnreachable), uint8(layers.ICMPv6TypePacketTooBig)
	for _, tc := range flows {
		for _, sender := range []struct {
			name    string
			address netip.Addr
			// The error the sender reports about the packet, and the code
			// the remote receives it as.
			kind, code, translated uint8
			data                   [4]byte
		}{
			{name: "another client", address: p.peer, kind: unreachable, code: v6PortUnreachable, translated: v4PortUnreachable},
			{name: "a router on the way to the client", address: netip.MustParseAddr(routerAddress), kind: tooBig, translated: v4FragmentationNeeded, data: [4]byte{0, 0, 0x05, 0x78}},
		} {
			t.Run(tc.name+"/"+sender.name, func(t *testing.T) {
				nat64s := setupNAT64s(t, narrowConfig())
				allocated := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
				clientSource, clientDestination := tc.clientPorts()
				inbound := tc.quoted(t, p.remoteUnderPrefix, p.client, clientDestination, clientSource, true, []byte("answer"))
				out := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, sender.address, p.remoteUnderPrefix, sender.kind, sender.code, sender.data, inbound)))
				requireErrorToTheRemote(t, out, tc, p, allocated, sender.translated)
			})
		}
	}
}

// requireErrorToTheRemote asserts that the packet is the destination
// unreachable of the code the remote receives about its own packet.
//
// It is sent to the remote from the session's public address and quotes the
// packet as the remote sent it, to the public address and the allocated
// port, not the client's own.
func requireErrorToTheRemote(t testing.TB, out gopacket.Packet, kind flowKind, p parties, allocated uint16, code uint8) {
	t.Helper()
	message, translated := icmpTypeCode(t, out)
	require.Equal(t, uint8(layers.ICMPv4TypeDestinationUnreachable), message)
	require.Equal(t, code, translated)
	requireValidICMPChecksum(t, out)
	source, destination := addressesOf(t, out)
	require.Equal(t, p.pool, source, "the error leaves from the session's public address")
	require.Equal(t, p.remote, destination)

	quote := quotedBytes(t, out)
	source, destination = quotedAddresses(quote)
	require.Equal(t, p.remote, source)
	require.Equal(t, p.pool, destination, "the quoted packet is addressed to the public one")
	externalSource, externalDestination := kind.externalPorts(allocated)
	sourcePort, destinationPort := kind.quotedPorts(quotedTransport(quote))
	require.Equal(t, externalDestination, sourcePort, "the quoted port is the remote's own")
	require.Equal(t, externalSource, destinationPort, "the quoted port is the allocated one")
}

// Test_NAT64s_ICMP_ErrorTakesTwoIdentifications verifies that an error and
// its quote take two identifications no later translation takes again.
//
// The error takes a new block of them when fewer than two remain in its
// context's, and the datagram after it numbers from where the error stopped.
func Test_NAT64s_ICMP_ErrorTakesTwoIdentifications(t *testing.T) {
	p := partiesOf()
	cases := []struct {
		name string
		// datagrams is how many leave the context's block before the error.
		//
		// own and quoted are the identifications it takes, and next is
		// where the datagram after it numbers from.
		datagrams         int
		own, quoted, next uint16
	}{
		{name: "two identifications left", datagrams: 62, own: 62, quoted: 63, next: 64},
		{name: "one identification left", datagrams: 63, own: 64, quoted: 65, next: 66},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			identificationsOf(t, nat64s, tc.datagrams)

			// The client's error about the remote's datagram to the first
			// of those flows.
			received := udpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, true, nil)
			delivered := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{}, received)))
			quoted := binary.BigEndian.Uint16(quotedBytes(t, delivered)[4:6])

			require.Equal(t, tc.own, delivered.Layer(layers.LayerTypeIPv4).(*layers.IPv4).Id, "the error's own identification")
			require.Equal(t, tc.quoted, quoted, "the quoted datagram's identification")
			require.Equal(t, []uint16{tc.next}, identificationsOf(t, nat64s, 1), "the next datagram numbers after the error")
		})
	}
}

// Test_NAT64s_ICMP_ErrorRevivesNoExpiredSession verifies that an error
// about an expired session is dropped and records nothing.
//
// One about a live session moves no deadline either: an error refreshes
// nothing.
func Test_NAT64s_ICMP_ErrorRevivesNoExpiredSession(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, lifetimeConfig())
	allocated := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
	outbound := udpFlow.quoted(t, p.pool, p.remote, allocated, remotePort, false, nil)
	unreachable := func() []byte {
		return v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, outbound)
	}
	deadline := nat64s.lanDeadline(t, protocolUDP)
	wanBefore := udpFlow.wanEntry(t, nat64s, allocated)
	require.NotNil(t, wanBefore, "the wan entry of the flow")

	// Thirty seconds in the error passes and moves no deadline, on either
	// side.
	nat64s.advanceTo(t, startTime.Add(30*time.Second))
	oneOutput(t, nat64s.wanRound(t, unreachable()))
	require.Equal(t, deadline, nat64s.lanDeadline(t, protocolUDP))
	wanAfter := udpFlow.wanEntry(t, nat64s, allocated)
	require.NotNil(t, wanAfter, "the wan entry of the flow")
	require.Equal(t, wanBefore.updatedAt, wanAfter.updatedAt, "the wan entry")

	// Past the UDP lifetime the session is gone: the same error finds nothing
	// and brings nothing back, as the remote's own datagram finds too.
	nat64s.advanceTo(t, deadline.Add(time.Second))
	allDropped(t, nat64s.wanRound(t, unreachable()), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_wan_state_miss"))
	nat64s.requireMissed(t, remoteDatagram(t))
}

// Test_NAT64s_ICMP_ErrorAboutAnOutdatedSessionIsDropped verifies that an
// error about a session an update no longer serves is dropped as gone.
//
// An error creates nothing: nothing takes the place of the session the
// update took from under its quote, from either side.
func Test_NAT64s_ICMP_ErrorAboutAnOutdatedSessionIsDropped(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	allocated := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
	// The remote's error about the client's datagram, and the client's about
	// the remote's.
	toClient := v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, udpFlow.quoted(t, p.pool, p.remote, allocated, remotePort, false, nil))
	toRemote := v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{}, udpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, true, nil))
	oneOutput(t, nat64s.wanRound(t, toClient))
	oneOutput(t, nat64s.lanRound(t, toRemote))

	// The pool address the session left under is taken away. Both errors
	// still find its entries, which serve no longer.
	config := narrowConfig()
	config.Pool = []netip.Addr{netip.MustParseAddr(otherPoolAddress)}
	nat64s.republish(t, config)
	allDropped(t, nat64s.wanRound(t, toClient), 1)
	allDropped(t, nat64s.lanRound(t, toRemote), 1)
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_session_gone"))
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_translated_v4_to_v6"))
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_translated_v6_to_v4"), "the datagram that opened the flow and the error before the update")
	require.Zero(t, nat64s.moduleCounter(t, "nat64s_hairpin_missed"), "an error refused on the lan side never reaches the hairpin")
}

// Test_NAT64s_ICMP_ErrorIsRefusedOnTheCounterOfItsReason verifies that an
// error the module or the translation refuses moves one counter alone.
//
// The sessions its quote names are left untouched.
func Test_NAT64s_ICMP_ErrorIsRefusedOnTheCounterOfItsReason(t *testing.T) {
	p := partiesOf()
	datagram := derivedPort(p.client, clientPort, protocolUDP, 1024, 1040)
	echo := derivedPort(p.client, echoID, protocolICMP, 1024, 1040)
	// The remote's datagram to the client and the client's to the remote, as
	// the errors quote them.
	inbound := udpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, true, nil)
	outbound := udpFlow.quoted(t, p.pool, p.remote, datagram, remotePort, false, nil)
	// The client's echo, as the errors quote it.
	outboundEcho := echoFlow.quoted(t, p.pool, p.remote, echo, echo, false, nil)
	inboundEcho := echoFlow.quoted(t, p.remoteUnderPrefix, p.client, echoID, echoID, true, nil)
	// Errors about the client's echo: each quotes an error whose bytes,
	// read where a quote's identifier lies, name the echo's session.
	//
	// It is the client's own identifier on the lan side, the allocated one
	// on the wan side.
	identifier := echoID
	nested6 := quotedPacket(t, p.remoteUnderPrefix, p.client, layers.IPProtocolICMPv6,
		&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(uint8(layers.ICMPv6TypeDestinationUnreachable), 0)},
		gopacket.Payload{byte(identifier >> 8), byte(identifier), 0, 0})
	nested4 := quotedPacket(t, p.pool, p.remote, layers.IPProtocolICMPv4,
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(uint8(layers.ICMPv4TypeDestinationUnreachable), 0), Id: echo})
	// An error about a flow no session holds, for the same reason.
	nested6Elsewhere := quotedPacket(t, p.remoteUnderPrefix, p.client, layers.IPProtocolICMPv6,
		&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(uint8(layers.ICMPv6TypeDestinationUnreachable), 0)},
		gopacket.Payload{byte(identifier >> 8), byte(identifier + 1), 0, 0})
	nestedElsewhere := quotedPacket(t, p.pool, p.remote, layers.IPProtocolICMPv4,
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(uint8(layers.ICMPv4TypeDestinationUnreachable), 0), Id: echo + 1})
	unreachable6 := uint8(layers.ICMPv6TypeDestinationUnreachable)
	unreachable4 := uint8(layers.ICMPv4TypeDestinationUnreachable)
	type refusal struct {
		name    string
		wan     bool
		frame   []byte
		counter string
	}
	parameterProblem := uint8(layers.ICMPv4TypeParameterProblem)
	// A quote of a flow no session holds, for the messages refused before
	// any lookup.
	unanswered := udpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort+1, clientPort, true, nil)
	// Its match on the IPv4 side, for the wan lookup: the client's datagram
	// to a port no session holds.
	unheld := udpFlow.quoted(t, p.pool, p.remote, datagram, remotePort+1, false, nil)
	cases := []refusal{
		// An error is refused as any packet is, before it is read as one.
		{
			name:    "ipv6 error from a link-local source",
			frame:   v6ErrorFrame(t, netip.MustParseAddr("fe80::1"), p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound),
			counter: "nat64s_non_global",
		},
		{
			name:    "ipv6 error from a source under a prefix",
			frame:   v6ErrorFrame(t, p.poolUnderPrefix, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound),
			counter: "nat64s_hairpin_loop",
		},
		{
			name: "ipv6 error inside an atomic fragment",
			frame: ipPacketOf(t, p.client, p.remoteUnderPrefix, layers.IPProtocolIPv6Fragment,
				&layers.IPv6Fragment{NextHeader: layers.IPProtocolICMPv6},
				gopacket.Payload(messageOf(v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound)))),
			counter: "nat64s_fragmented",
		},
		{
			name:    "ipv6 error addressed outside every prefix",
			frame:   v6ErrorFrame(t, p.client, netip.MustParseAddr(routerAddress), unreachable6, v6PortUnreachable, [4]byte{}, inbound),
			counter: "nat64s_no_prefix",
		},
		{
			name:    "ipv6 error addressed to a sender other than the quoted one",
			frame:   v6ErrorFrame(t, p.client, synthesized(nat64Prefix, otherRemoteAddress), unreachable6, v6PortUnreachable, [4]byte{}, inbound),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv6 error of an unassigned code",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, 5, [4]byte{}, inbound),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 parameter problem pointing at the flow label",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypeParameterProblem), 0, [4]byte{0, 0, 0, 2}, inbound),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 packet carrying an icmpv4 error",
			frame:   ipPacketOf(t, p.client, p.remoteUnderPrefix, layers.IPProtocolICMPv4, gopacket.Payload(append([]byte{unreachable4, v4PortUnreachable, 0, 0, 0, 0, 0, 0}, inbound...))),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 error quoting a header cut short",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound[:24]),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv6 error quoting ports cut short",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound[:42]),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv6 error quoting an echo cut short of its identifier",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inboundEcho[:44]),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv6 error quoting a packet behind a hop-by-hop header",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, behindHopByHop(inbound)),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 error quoting a protocol no session is keyed on",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, withProtocol(inbound, unkeyedProtocol)),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 error quoting an error",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, nested6),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 error quoting an error about another flow",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, nested6Elsewhere),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv6 error quoting a datagram's ports alone",
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound[:44]),
			counter: "nat64s_malformed",
		},
		// The declared length of the error cuts the quote's header short; the
		// frame carries the rest behind that end, a forged tail.
		{
			name: "ipv6 error quoting a header its declared length cuts short",
			frame: ipv6Declaring(t, p.remoteUnderPrefix, layers.IPProtocolICMPv6, 8+6,
				messageOf(v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, withProtocol(inbound, unkeyedProtocol)))),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error without a quote",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, nil),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error addressed to a sender other than the quoted one",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, netip.MustParseAddr(otherRemoteAddress), unreachable4, v4PortUnreachable, [4]byte{}, outbound),
			counter: "nat64s_malformed",
		},
		// An error about a flow no session holds is missed before its source
		// is read.
		{
			name:    "ipv4 error from an unroutable source about a flow no session holds",
			wan:     true,
			frame:   v4ErrorFrame(t, netip.MustParseAddr("0.0.0.0"), p.pool, unreachable4, v4PortUnreachable, [4]byte{}, unheld),
			counter: "nat64s_wan_state_miss",
		},
		{
			name:    "ipv4 error quoting a header cut short of its size",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, withHeaderLength(outbound, 16)),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error quoting ports cut short",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, outbound[:22]),
			counter: "nat64s_malformed",
		},
		{
			name: "ipv4 error quoting a header its declared length cuts short",
			wan:  true,
			frame: ipv4Declaring(t, p.remote, p.pool, layers.IPProtocolICMPv4, 20+8+18,
				messageOf(v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, withOptions(outbound)))),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error quoting an echo cut short of its identifier",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, outboundEcho[:24]),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error of a code the translation drops",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, 14, [4]byte{}, outbound),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 parameter problem of another code",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, parameterProblem, 1, [4]byte{}, outbound),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 packet carrying an icmpv6 error",
			wan:     true,
			frame:   ipPacketOf(t, p.remote, p.pool, layers.IPProtocolICMPv6, gopacket.Payload(append([]byte{unreachable6, v6PortUnreachable, 0, 0, 0, 0, 0, 0}, outbound...))),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 error quoting five bytes of a datagram",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, outbound[:25]),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error quoting a packet shorter than its header",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, shorterThanItsHeader(outbound)),
			counter: "nat64s_malformed",
		},
		{
			name:    "ipv4 error quoting a fragment",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, withFragment(outbound)),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 error quoting a packet with IP options",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, withOptions(outbound)),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 error quoting a protocol no session is keyed on",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, withProtocol(outbound, unkeyedProtocol)),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 error quoting an error",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, nested4),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "ipv4 error quoting an error about another flow",
			wan:     true,
			frame:   v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, nestedElsewhere),
			counter: "nat64s_icmp_unsupported",
		},
	}
	// ICMPv6 types no translation carries: the reserved ones below the
	// errors and above them, and the experimental ones.
	//
	// They are refused before any lookup, whatever session their quote
	// would name.
	for _, kind := range []uint8{0, 5, 100, v6ReservedError} {
		cases = append(cases, refusal{
			name:    fmt.Sprintf("ipv6 message of type %d", kind),
			frame:   v6ErrorFrame(t, p.client, p.remoteUnderPrefix, kind, 0, [4]byte{}, unanswered),
			counter: "nat64s_icmp_unsupported",
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			opened := []struct {
				kind     flowKind
				external uint16
			}{
				{udpFlow, openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)},
				{echoFlow, openClientFlow(t, nat64s, echoFlow, p.remoteUnderPrefix)},
			}
			nat64s.advanceTo(t, startTime.Add(30*time.Second))

			before := nat64s.movedCounters(t)
			if tc.wan {
				allDropped(t, nat64s.wanRound(t, tc.frame), 1)
			} else {
				allDropped(t, nat64s.lanRound(t, tc.frame), 1)
			}
			require.Equal(t, uint64(1), nat64s.moduleCounter(t, tc.counter))
			require.Equal(t, before+1, nat64s.movedCounters(t), "one counter of the module alone moves, by one")
			for _, flow := range opened {
				require.Equal(t, startTime, flow.kind.lanEntry(t, nat64s).updatedAt, "the %s lan entry is not refreshed", flow.kind.name)
				require.Equal(t, startTime, flow.kind.wanEntry(t, nat64s, flow.external).updatedAt, "the %s wan entry is not refreshed", flow.kind.name)
			}
		})
	}
}

// Test_NAT64s_ICMP_QuotedMessageIsTheSendersOwn verifies that a quote
// comes out as its sender sent it, checksum included, in either direction.
//
// The quote shows the receiver the tuple of its own side, the client its
// address and port and the remote the public ones. The checksum carried over
// by the translation is repaired for that rewrite.
func Test_NAT64s_ICMP_QuotedMessageIsTheSendersOwn(t *testing.T) {
	p := partiesOf()
	payload := []byte("0123456789abcdef")
	for _, tc := range flows {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			allocated := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
			clientSource, clientDestination := tc.clientPorts()
			externalSource, externalDestination := tc.externalPorts(allocated)
			// The remote's message to the client is, of an echo, the
			// remote's request: a session carries it as it carries a reply.
			//
			// It stands here as the remote sent it and as the client
			// received it.
			sent := tc.quoted(t, p.remote, p.pool, externalDestination, externalSource, false, payload)
			received := tc.quoted(t, p.remoteUnderPrefix, p.client, clientDestination, clientSource, false, payload)
			// The client's message to the remote is, of an echo, the
			// client's reply: both ways.
			own := tc.quoted(t, p.client, p.remoteUnderPrefix, clientSource, clientDestination, true, payload)
			outbound := tc.quoted(t, p.pool, p.remote, externalSource, externalDestination, true, payload)

			// The client's error about the remote's message goes to the
			// remote, which sees its own message in the quote.
			toRemote := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{}, received)))
			require.Equal(t, sent[20:], quotedBytes(t, toRemote)[20:], "the quote the remote sees")

			// The remote's error about the client's message goes to the
			// client, which sees its own.
			toClient := oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, outbound)))
			require.Equal(t, own[40:], quotedBytes(t, toClient)[40:], "the quote the client sees")
		})
	}
}

// Test_NAT64s_ICMP_ErrorOfEveryTranslatableTypePasses verifies that an
// error of each type the translation carries comes out as its counterpart.
func Test_NAT64s_ICMP_ErrorOfEveryTranslatableTypePasses(t *testing.T) {
	p := partiesOf()
	unreachable, portUnreachable := uint8(3), uint8(3)
	hostUnreachable, timeExceeded := uint8(1), uint8(11)
	parameterProblem, noRoute := uint8(12), uint8(1)
	cases := []struct {
		name string
		// wan marks an ICMPv4 error. A message goes out as the type and
		// the code it names.
		//
		// The four data bytes of an ICMPv6 message, a parameter problem's
		// pointer among them, are all zero.
		wan                                        bool
		kind, code, translatedKind, translatedCode uint8
	}{
		{name: "ipv4 destination unreachable", wan: true, kind: unreachable, code: portUnreachable, translatedKind: noRoute, translatedCode: v6PortUnreachable},
		{name: "ipv4 time exceeded", wan: true, kind: timeExceeded, code: 1, translatedKind: 3, translatedCode: 1},
		{name: "ipv4 parameter problem", wan: true, kind: parameterProblem, code: 0, translatedKind: 4, translatedCode: 0},
		{name: "ipv6 destination unreachable", kind: noRoute, code: 0, translatedKind: unreachable, translatedCode: hostUnreachable},
		{name: "ipv6 packet too big", kind: 2, code: 0, translatedKind: unreachable, translatedCode: v4FragmentationNeeded},
		{name: "ipv6 time exceeded", kind: 3, code: 0, translatedKind: timeExceeded, translatedCode: 0},
		{name: "ipv6 parameter problem", kind: 4, code: 0, translatedKind: parameterProblem, translatedCode: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			allocated := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
			inbound := udpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, true, nil)
			outbound := udpFlow.quoted(t, p.pool, p.remote, allocated, remotePort, false, nil)

			var out gopacket.Packet
			if tc.wan {
				out = oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, tc.kind, tc.code, [4]byte{}, outbound)))
			} else {
				out = oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, tc.kind, tc.code, [4]byte{}, inbound)))
			}
			kind, code := icmpTypeCode(t, out)
			require.Equal(t, tc.translatedKind, kind)
			require.Equal(t, tc.translatedCode, code)
			requireValidICMPChecksum(t, out)
		})
	}
}

// zeroChecksumQuoted returns the kind's message over the addresses whose
// quoted checksum reads zero, with the payload it carries.
//
// The checksum is omitted for a datagram, valid for a segment or an echo.
func (m flowKind) zeroChecksumQuoted(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16, answer bool) ([]byte, []byte) {
	t.Helper()
	if m.protocol == protocolUDP {
		payload := []byte{0, 0}
		quoted := m.quoted(t, source, destination, sourcePort, destinationPort, answer, payload)
		copy(quotedTransport(quoted)[m.checksum:], payload)
		return quoted, payload
	}
	// The checksum of a message over an empty pad is the pad that makes its
	// sum, and so its checksum, zero.
	pad := m.checksumOf(m.quoted(t, source, destination, sourcePort, destinationPort, answer, []byte{0, 0}))
	payload := []byte{byte(pad >> 8), byte(pad)}
	quoted := m.quoted(t, source, destination, sourcePort, destinationPort, answer, payload)
	require.Zero(t, m.checksumOf(quoted), "the message carries a valid checksum of zero")
	return quoted, payload
}

// Test_NAT64s_ICMP_QuotedZeroChecksumFollowsItsProtocol verifies that a
// quoted datagram without a checksum goes without one.
//
// A quoted segment or echo of a valid zero checksum is repaired as any
// other.
func Test_NAT64s_ICMP_QuotedZeroChecksumFollowsItsProtocol(t *testing.T) {
	p := partiesOf()
	for _, tc := range flows {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			allocated := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
			clientSource, clientDestination := tc.clientPorts()
			externalSource, externalDestination := tc.externalPorts(allocated)
			// The checksum a segment or an echo carries once carried over
			// is the sender's own; a datagram carries none.
			carried := func(sender []byte) uint16 {
				if tc.protocol == protocolUDP {
					return 0
				}
				return tc.checksumOf(sender)
			}

			// The remote's error about the client's outbound message.
			outbound, pad := tc.zeroChecksumQuoted(t, p.pool, p.remote, externalSource, externalDestination, false)
			toClient := oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, outbound)))
			require.Equal(t, carried(tc.quoted(t, p.client, p.remoteUnderPrefix, clientSource, clientDestination, false, pad)), tc.checksumOf(quotedBytes(t, toClient)), "the checksum the client sees in the quote")

			// The client's error about the remote's message.
			received, pad := tc.zeroChecksumQuoted(t, p.remoteUnderPrefix, p.client, clientDestination, clientSource, true)
			toRemote := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypeDestinationUnreachable), v6PortUnreachable, [4]byte{}, received)))
			require.Equal(t, carried(tc.quoted(t, p.remote, p.pool, externalDestination, externalSource, true, pad)), tc.checksumOf(quotedBytes(t, toRemote)), "the checksum the remote sees in the quote")
		})
	}
}

// onesDifference returns a minus b in the ones' complement arithmetic of a
// checksum, where zero counts as all ones.
func onesDifference(a, b uint16) uint16 {
	difference := int32(a) - int32(b)
	if difference <= 0 {
		difference += 0xffff
	}
	return uint16(difference)
}

// carriedToZero returns the checksum a carry takes to zero, given the checksum
// the same carry takes the one given to.
//
// The carry of a checksum is a difference in the ones' complement arithmetic,
// the same whatever checksum it starts from.
func carriedToZero(from, carried uint16) uint16 {
	return onesDifference(from, carried)
}

// checksumQuoted returns the kind's datagram over the addresses and the ports
// whose checksum reads the one given.
//
// The checksum is valid over the two-byte payload returned with it.
func (m flowKind) checksumQuoted(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort, checksum uint16) ([]byte, []byte) {
	t.Helper()
	unpadded := m.quoted(t, source, destination, sourcePort, destinationPort, false, []byte{0, 0})
	// The checksum of a datagram is the complement of its sum: the payload
	// that makes the sum is the complement's difference.
	pad := onesDifference(m.checksumOf(unpadded), checksum)
	payload := []byte{byte(pad >> 8), byte(pad)}
	quoted := m.quoted(t, source, destination, sourcePort, destinationPort, false, payload)
	require.Equal(t, checksum, m.checksumOf(quoted), "the datagram carries the checksum asked for")
	return quoted, payload
}

// Test_NAT64s_ICMP_QuotedChecksumCarriedToZeroIsAllOnes verifies that a
// quoted checksum carried to zero goes out as all ones, in either direction.
//
// Zero is no checksum on the wire for a datagram, which would read as one
// carrying none; a segment or an echo takes all ones as the same zero.
func Test_NAT64s_ICMP_QuotedChecksumCarriedToZeroIsAllOnes(t *testing.T) {
	p := partiesOf()
	for _, tc := range flows {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, narrowConfig())
			allocated := openClientFlow(t, nat64s, tc, p.remoteUnderPrefix)
			clientSource, clientDestination := tc.clientPorts()
			externalSource, externalDestination := tc.externalPorts(allocated)
			unreachable4 := uint8(layers.ICMPv4TypeDestinationUnreachable)
			unreachable6 := uint8(layers.ICMPv6TypeDestinationUnreachable)
			// The quoted message with the checksum given in place of the one
			// it was built with.
			withChecksum := func(quoted []byte, checksum uint16) []byte {
				binary.BigEndian.PutUint16(quotedTransport(quoted)[tc.checksum:], checksum)
				return quoted
			}
			cases := []struct {
				name string
				// message builds the quoted packet carrying the checksum
				// given, and send delivers an error quoting it.
				message func(checksum uint16) []byte
				send    func(quoted []byte) gopacket.Packet
			}{
				{
					name: "the remote's error to the client",
					message: func(checksum uint16) []byte {
						return withChecksum(tc.quoted(t, p.pool, p.remote, externalSource, externalDestination, false, nil), checksum)
					},
					send: func(quoted []byte) gopacket.Packet {
						return oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, quoted)))
					},
				},
				{
					name: "the client's error to the remote",
					message: func(checksum uint16) []byte {
						return withChecksum(tc.quoted(t, p.remoteUnderPrefix, p.client, clientDestination, clientSource, true, nil), checksum)
					},
					send: func(quoted []byte) gopacket.Packet {
						return oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, quoted)))
					},
				},
			}
			for _, way := range cases {
				t.Run(way.name, func(t *testing.T) {
					// The carry is read off a checksum it leaves as a
					// difference, and undone to find the one it takes to zero.
					const start = uint16(0x1234)
					carried := tc.checksumOf(quotedBytes(t, way.send(way.message(start))))
					toZero := way.send(way.message(carriedToZero(start, carried)))
					require.Equal(t, uint16(0xffff), tc.checksumOf(quotedBytes(t, toZero)), "a checksum carried to zero is all ones")
				})
			}
		})
	}
}

// Test_NAT64s_ICMP_QuotedDatagramKeepsAChecksumCarriedToZero verifies that
// a quoted datagram carried to zero keeps a checksum, in either direction.
//
// The rewrite of a port carries the checksum to zero. Zero is what a
// datagram without a checksum carries, so the translation writes all
// ones, the same sum, in its place.
func Test_NAT64s_ICMP_QuotedDatagramKeepsAChecksumCarriedToZero(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	allocated := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
	unreachable4 := uint8(layers.ICMPv4TypeDestinationUnreachable)
	unreachable6 := uint8(layers.ICMPv6TypeDestinationUnreachable)

	// The remote's error about the client's datagram. A rewrite adds the
	// new port and takes the old one.
	//
	// The checksum carries their difference to zero, here of the client's
	// port and the allocated one.
	outbound, payload := udpFlow.checksumQuoted(t, p.pool, p.remote, allocated, remotePort, onesDifference(clientPort, allocated))
	toClient := oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, unreachable4, v4PortUnreachable, [4]byte{}, outbound)))
	require.Equal(t, udpFlow.quoted(t, p.client, p.remoteUnderPrefix, clientPort, remotePort, false, payload)[40:], quotedBytes(t, toClient)[40:], "the quote is the client's own datagram, its checksum repaired")

	// The client's error about the remote's datagram, carried to zero by
	// the rewrite of the client's port to the allocated one.
	inbound, payload := udpFlow.checksumQuoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, onesDifference(allocated, clientPort))
	toRemote := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, unreachable6, v6PortUnreachable, [4]byte{}, inbound)))
	require.Equal(t, udpFlow.quoted(t, p.remote, p.pool, remotePort, allocated, false, payload)[20:], quotedBytes(t, toRemote)[20:], "the quote is the remote's own datagram, its checksum repaired")
}

// Test_NAT64s_ICMP_QuoteCutShortOfItsChecksumIsRewrittenAlone verifies that
// a quoted segment ending before its checksum has its port rewritten alone.
//
// The eight bytes a quote holds of a segment are carried over as they
// stand, the port alone rewritten, in either direction.
func Test_NAT64s_ICMP_QuoteCutShortOfItsChecksumIsRewrittenAlone(t *testing.T) {
	p := partiesOf()
	nat64s := setupNAT64s(t, narrowConfig())
	allocated := openClientFlow(t, nat64s, tcpFlow, p.remoteUnderPrefix)
	// Eight bytes of a segment: as much as the shortest quote holds.
	inbound := tcpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, true, nil)
	outbound := tcpFlow.quoted(t, p.pool, p.remote, allocated, remotePort, false, nil)

	toRemote := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypePacketTooBig), 0, [4]byte{0, 0, 0x05, 0x00}, inbound[:48])))
	quote := quotedBytes(t, toRemote)
	require.Len(t, quote, 20+8)
	segment := slices.Clone(inbound[40:48])
	binary.BigEndian.PutUint16(segment[2:], allocated)
	require.Equal(t, segment, quote[20:], "the eight bytes as the client received them, the destination port alone rewritten")

	toClient := oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4FragmentationNeeded, [4]byte{0, 0, 0x05, 0x78}, outbound[:28])))
	quote = quotedBytes(t, toClient)
	require.Len(t, quote, 40+8)
	segment = slices.Clone(outbound[20:28])
	binary.BigEndian.PutUint16(segment, clientPort)
	require.Equal(t, segment, quote[40:], "the eight bytes as the remote sent them, the source port alone rewritten")
}

// Test_NAT64s_ICMP_MtuOfAnErrorFollowsTheConfiguredLimits verifies that the
// MTU of an error follows the MTU limits the configuration carries.
//
// A Packet Too Big error loses the IPv6 header's twenty bytes and a
// Fragmentation Needed one gains them, each held to its limits.
func Test_NAT64s_ICMP_MtuOfAnErrorFollowsTheConfiguredLimits(t *testing.T) {
	p := partiesOf()
	config := narrowConfig()
	config.IPv4MTU, config.IPv6MTU = 1400, 1500
	nat64s := setupNAT64s(t, config)
	allocated := openClientFlow(t, nat64s, udpFlow, p.remoteUnderPrefix)
	inbound := udpFlow.quoted(t, p.remoteUnderPrefix, p.client, remotePort, clientPort, true, nil)
	outbound := udpFlow.quoted(t, p.pool, p.remote, allocated, remotePort, false, nil)

	// The client's Packet Too Big of 1500 loses the twenty bytes of the IPv6
	// header and is held to the IPv4 limit.
	toRemote := oneOutput(t, nat64s.lanRound(t, v6ErrorFrame(t, p.client, p.remoteUnderPrefix, uint8(layers.ICMPv6TypePacketTooBig), 0, [4]byte{0, 0, 0x05, 0xdc}, inbound)))
	kind, code := icmpTypeCode(t, toRemote)
	require.Equal(t, uint8(layers.ICMPv4TypeDestinationUnreachable), kind)
	require.Equal(t, v4FragmentationNeeded, code)
	require.Equal(t, uint32(1400), mtuOf(t, toRemote))
	requireValidICMPChecksum(t, toRemote)

	// The remote's Fragmentation Needed of 1400 gains them.
	toClient := oneOutput(t, nat64s.wanRound(t, v4ErrorFrame(t, p.remote, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4FragmentationNeeded, [4]byte{0, 0, 0x05, 0x78}, outbound)))
	kind, code = icmpTypeCode(t, toClient)
	require.Equal(t, uint8(layers.ICMPv6TypePacketTooBig), kind)
	require.Equal(t, uint8(0), code)
	require.Equal(t, uint32(1420), mtuOf(t, toClient))
	requireValidICMPChecksum(t, toClient)
}

// Test_NAT64s_ICMP_ErrorSourceIsHeldToTheRemotesRule verifies that the
// source of a remote's error is held to the rule of a remote's address.
//
// A private one passes under a network-specific prefix; under the Well-Known
// Prefix none but a global one does.
func Test_NAT64s_ICMP_ErrorSourceIsHeldToTheRemotesRule(t *testing.T) {
	p := partiesOf()
	private := netip.MustParseAddr("10.1.2.3")
	public := netip.MustParseAddr("8.8.8.8")
	// Sources no router forwards a packet under.
	unroutable := []netip.Addr{
		netip.MustParseAddr("0.0.0.0"),
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("224.0.0.1"),
		netip.MustParseAddr("240.0.0.1"),
	}
	cases := []struct {
		name     string
		prefix   string
		accepted []netip.Addr
		refused  []netip.Addr
	}{
		{
			name:     "network-specific prefix",
			prefix:   nat64Prefix,
			accepted: []netip.Addr{private, public},
			refused:  unroutable,
		},
		{
			name:     "well-known prefix",
			prefix:   wellKnownPrefix,
			accepted: []netip.Addr{public},
			refused:  append(slices.Clone(unroutable), private),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := narrowConfig()
			config.Prefixes = [][]byte{prefixNetwork(tc.prefix)}
			nat64s := setupNAT64s(t, config)
			allocated := openClientFlow(t, nat64s, udpFlow, synthesized(tc.prefix, "8.8.8.8"))
			// The remote's error about the client's datagram to the public
			// remote, from the source given.
			errorAbout := func(source netip.Addr) []byte {
				outbound := udpFlow.quoted(t, p.pool, public, allocated, remotePort, false, nil)
				return v4ErrorFrame(t, source, p.pool, uint8(layers.ICMPv4TypeDestinationUnreachable), v4PortUnreachable, [4]byte{}, outbound)
			}

			for _, source := range tc.refused {
				allDropped(t, nat64s.wanRound(t, errorAbout(source)), 1)
			}
			require.Equal(t, uint64(len(tc.refused)), nat64s.moduleCounter(t, "nat64s_non_global"))
			for _, source := range tc.accepted {
				packet := oneOutput(t, nat64s.wanRound(t, errorAbout(source)))
				from, _ := addressesOf(t, packet)
				require.Equal(t, synthesized(tc.prefix, source.String()), from, "the error comes from its source under the prefix")
			}
		})
	}
}
