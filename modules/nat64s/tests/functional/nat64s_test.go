package nat64s_test

import (
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
)

// ipPacketOf returns an IP packet of the family of the addresses, carrying
// the transport layers.
func ipPacketOf(t testing.TB, source, destination netip.Addr, protocol layers.IPProtocol, transport ...gopacket.SerializableLayer) []byte {
	t.Helper()
	header, network, family := ipHeader(source, destination, protocol)
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, checksummed(t, network, transport...)...)...)
}

// udpBehindExtensionHeaders returns the client's datagram to the destination
// behind the extension headers, raw bytes, on the ports.
//
// The IPv6 header names the first of them.
func udpBehindExtensionHeaders(t testing.TB, destination netip.Addr, first layers.IPProtocol, headers []byte, sourcePort, destinationPort uint16) []byte {
	t.Helper()
	client := netip.MustParseAddr(clientAddress)
	_, network, _ := ipHeader(client, destination, first)
	segment := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(segment, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		checksummed(t, network, &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}, gopacket.Payload(nil))...))
	return ipPacketOf(t, client, destination, first, gopacket.Payload(append(headers, segment.Bytes()...)))
}

// ipv6Declaring returns the client's IPv6 packet to the destination whose
// header declares the payload length, over the bytes that follow it.
func ipv6Declaring(t testing.TB, destination netip.Addr, next layers.IPProtocol, declared uint16, payload []byte) []byte {
	t.Helper()
	header := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: next, Length: declared,
		SrcIP: net.IP(netip.MustParseAddr(clientAddress).AsSlice()), DstIP: net.IP(destination.AsSlice())}
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{}, ethernet(layers.EthernetTypeIPv6), header, gopacket.Payload(payload)))
	return buffer.Bytes()
}

// ipv4Declaring returns the IPv4 packet between the addresses whose header
// declares the total length, over the bytes that follow it.
func ipv4Declaring(t testing.TB, source, destination netip.Addr, protocol layers.IPProtocol, declared uint16, transport []byte) []byte {
	t.Helper()
	header := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Length: declared, Protocol: protocol,
		SrcIP: net.IP(source.AsSlice()), DstIP: net.IP(destination.AsSlice())}
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{ComputeChecksums: true}, ethernet(layers.EthernetTypeIPv4), header, gopacket.Payload(transport)))
	return buffer.Bytes()
}

// transportHeaderOf returns the contents of the frame's layer of the given
// kind, alone of what precedes it.
//
// An ICMPv6 echo carries its identifier and sequence in a layer of its own
// after the message's, so its header is the contents of both.
func transportHeaderOf(t testing.TB, frame []byte, kind gopacket.LayerType) []byte {
	t.Helper()
	layer := xpacket.ParseEtherPacket(frame).Layer(kind)
	require.NotNil(t, layer, "the frame carries the transport header")
	return layer.LayerContents()
}

// ipv4Fragment returns an IPv4 datagram marked as a first fragment
// between the endpoints.
func ipv4Fragment(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16) []byte {
	t.Helper()
	network := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, Flags: layers.IPv4MoreFragments,
		SrcIP: net.IP(source.AsSlice()), DstIP: net.IP(destination.AsSlice())}
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(layers.EthernetTypeIPv4), network},
		checksummed(t, network, &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}, gopacket.Payload(make([]byte, 16)))...)...)
}

// Test_NAT64s_UDP_TranslatesOutAndBack verifies that a client's datagram
// leaves as IPv4 and the remote's answer returns.
//
// The datagram leaves from the pool address with valid checksums, and the
// answer returns to the client under the NAT64 prefix.
func Test_NAT64s_UDP_TranslatesOutAndBack(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, clientPort, remotePort, []byte("query"))))
	source, destination, sourcePort, destinationPort := endpoints(t, out)
	require.Equal(t, pool, source)
	require.Equal(t, remote, destination)
	require.Equal(t, clientPort, sourcePort, "a source port inside the window is kept")
	require.Equal(t, remotePort, destinationPort)
	require.Equal(t, uint8(64), out.Layer(layers.LayerTypeIPv4).(*layers.IPv4).TTL)
	require.Equal(t, []byte("query"), out.ApplicationLayer().LayerContents())
	requireValidChecksums(t, out)

	back := oneOutput(t, nat64s.wanRound(t, udpFrame(t, remote, pool, remotePort, clientPort, []byte("answer"))))
	source, destination, sourcePort, destinationPort = endpoints(t, back)
	require.Equal(t, remoteUnderPrefix, source)
	require.Equal(t, client, destination)
	require.Equal(t, remotePort, sourcePort)
	require.Equal(t, clientPort, destinationPort)
	require.Equal(t, uint8(64), back.Layer(layers.LayerTypeIPv6).(*layers.IPv6).HopLimit)
	require.Equal(t, []byte("answer"), back.ApplicationLayer().LayerContents())
	requireValidChecksums(t, back)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_translated_v6_to_v4"))
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_translated_v4_to_v6"))
}

// Test_NAT64s_TranslationsCarryDistinctIdentifications verifies that two
// translations of one round carry different IPv4 identifications.
func Test_NAT64s_TranslationsCarryDistinctIdentifications(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	client := netip.MustParseAddr(clientAddress)

	result := nat64s.lanRound(t,
		udpFrame(t, client, synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, []byte("one")),
		udpFrame(t, client, synthesized(nat64Prefix, otherRemoteAddress), clientPort, remotePort, []byte("two")),
	)

	require.Len(t, result.Output, 2)
	identifications := map[uint16]bool{}
	for _, frame := range result.Output {
		header := xpacket.ParseEtherPacket(frame).Layer(layers.LayerTypeIPv4).(*layers.IPv4)
		identifications[header.Id] = true
	}
	require.Len(t, identifications, 2, "the translations carry different identifications")
}

// Test_NAT64s_TCP_SynOpensAndTheAnswerReturns verifies that a client's SYN
// leaves as IPv4 and the remote's answer returns to the client.
//
// The answering SYN returns with the client's original port.
func Test_NAT64s_TCP_SynOpensAndTheAnswerReturns(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	syn := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, client, remoteUnderPrefix, clientPort, remotePort, tcpFlags{syn: true})))
	_, _, sourcePort, _ := endpoints(t, syn)
	require.True(t, syn.Layer(layers.LayerTypeTCP).(*layers.TCP).SYN)
	requireValidChecksums(t, syn)

	answer := oneOutput(t, nat64s.wanRound(t, tcpFrame(t, remote, pool, remotePort, sourcePort, tcpFlags{syn: true, ack: true})))
	_, destination, _, destinationPort := endpoints(t, answer)
	require.Equal(t, client, destination)
	require.Equal(t, clientPort, destinationPort)
	answerSegment := answer.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.True(t, answerSegment.SYN && answerSegment.ACK)
	requireValidChecksums(t, answer)
}

// Test_NAT64s_TCP_AllocatedPortReturnsToTheClientsPort verifies that a TCP
// flow of an allocated port returns to the client's own port.
//
// The flow's source port lies outside the window, so it leaves under a port
// of the parity of its own, towards the remote port it asked for; the
// remote's answer to it returns to the client's own port, both under valid
// checksums.
func Test_NAT64s_TCP_AllocatedPortReturnsToTheClientsPort(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	syn := oneOutput(t, nat64s.lanRound(t, tcpFrame(t, client, synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, tcpFlags{syn: true})))
	source, destination, sourcePort, destinationPort := endpoints(t, syn)
	require.Equal(t, pool, source)
	require.Equal(t, remote, destination)
	require.GreaterOrEqual(t, sourcePort, uint16(1024))
	require.Less(t, sourcePort, uint16(1040))
	require.Equal(t, clientPort%2, sourcePort%2, "the parity of the client's port is kept")
	require.Equal(t, remotePort, destinationPort, "an allocated source port leaves the remote port alone")
	requireValidChecksums(t, syn)

	answer := oneOutput(t, nat64s.wanRound(t, tcpFrame(t, remote, pool, remotePort, sourcePort, tcpFlags{syn: true, ack: true})))
	_, destination, _, destinationPort = endpoints(t, answer)
	require.Equal(t, client, destination)
	require.Equal(t, clientPort, destinationPort)
	requireValidChecksums(t, answer)
}

// Test_NAT64s_ICMP_EchoTranslatesBothWays verifies that an echo request
// leaves with its identifier and its reply returns to the client.
//
// The identifier lies in the port window.
func Test_NAT64s_ICMP_EchoTranslatesBothWays(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	request := oneOutput(t, nat64s.lanRound(t, echoFrame(t, client, remoteUnderPrefix, echoID, false)))
	echo := request.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4)
	require.Equal(t, uint8(layers.ICMPv4TypeEchoRequest), uint8(echo.TypeCode>>8))
	require.Equal(t, echoID, echo.Id)
	requireValidICMPChecksum(t, request)
	require.Equal(t, []byte{0xca, 0xfe}, request.ApplicationLayer().LayerContents())
	source, destination := addressesOf(t, request)
	require.Equal(t, pool, source)
	require.Equal(t, remote, destination)

	reply := oneOutput(t, nat64s.wanRound(t, echoFrame(t, remote, pool, echoID, true)))
	echo6 := reply.Layer(layers.LayerTypeICMPv6).(*layers.ICMPv6)
	require.Equal(t, uint8(layers.ICMPv6TypeEchoReply), uint8(echo6.TypeCode>>8))
	require.Equal(t, echoID, reply.Layer(layers.LayerTypeICMPv6Echo).(*layers.ICMPv6Echo).Identifier)
	requireValidICMPChecksum(t, reply)
	source, destination = addressesOf(t, reply)
	require.Equal(t, remoteUnderPrefix, source)
	require.Equal(t, client, destination)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_translated_v6_to_v4"))
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_translated_v4_to_v6"))
}

// addressesOf returns the source and destination addresses of an IP packet.
func addressesOf(t testing.TB, packet gopacket.Packet) (netip.Addr, netip.Addr) {
	t.Helper()
	switch network := packet.NetworkLayer().(type) {
	case *layers.IPv4:
		return addrOf4(network.SrcIP), addrOf4(network.DstIP)
	case *layers.IPv6:
		return addrOf16(network.SrcIP), addrOf16(network.DstIP)
	}
	t.Fatalf("the packet carries no IP header: %T", packet.NetworkLayer())
	return netip.Addr{}, netip.Addr{}
}

// addrOf4 returns the IPv4 address of a packet's header.
func addrOf4(address net.IP) netip.Addr {
	return netip.AddrFrom4([4]byte(address.To4()))
}

// addrOf16 returns the IPv6 address of a packet's header.
func addrOf16(address net.IP) netip.Addr {
	return netip.AddrFrom16([16]byte(address.To16()))
}

// Test_NAT64s_ICMP_EchoIdentifierOutsideTheWindowIsAllocated verifies that an
// echo of an identifier outside the window leaves under an allocated one.
//
// Its reply returns to the client under the identifier the client chose.
func Test_NAT64s_ICMP_EchoIdentifierOutsideTheWindowIsAllocated(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	request := oneOutput(t, nat64s.lanRound(t, echoFrame(t, client, synthesized(nat64Prefix, remoteAddress), echoID, false)))
	allocated := request.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4).Id
	require.NotEqual(t, echoID, allocated)
	requireValidICMPChecksum(t, request)
	require.GreaterOrEqual(t, allocated, uint16(1024))
	require.Less(t, allocated, uint16(1040))
	require.Equal(t, echoID%2, allocated%2, "the parity of the identifier is kept")

	reply := oneOutput(t, nat64s.wanRound(t, echoFrame(t, remote, pool, allocated, true)))

	require.Equal(t, echoID, reply.Layer(layers.LayerTypeICMPv6Echo).(*layers.ICMPv6Echo).Identifier)
	requireValidICMPChecksum(t, reply)
}

// Test_NAT64s_ICMP_EchoesDerivingOneIdentifierAreProbedApart verifies that
// two echo sessions deriving one identifier leave under distinct ones.
//
// The remote's reply to each session returns under the identifier the
// client chose.
func Test_NAT64s_ICMP_EchoesDerivingOneIdentifierAreProbedApart(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)
	identifiers := collidingPorts(t, protocolICMP, 2, 1024, 1040)

	external := make([]uint16, 0, len(identifiers))
	for _, identifier := range identifiers {
		out := oneOutput(t, nat64s.lanRound(t, echoFrame(t, client, synthesized(nat64Prefix, remoteAddress), identifier, false)))
		external = append(external, out.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4).Id)
		requireValidICMPChecksum(t, out)
	}
	// The first session takes the derived identifier and the next one
	// steps two on, the next identifier of the parity.
	first := derivedPort(client, identifiers[0], protocolICMP, 1024, 1040)
	require.Equal(t, []uint16{first, first + 2}, external)

	for idx, identifier := range external {
		back := oneOutput(t, nat64s.wanRound(t, echoFrame(t, remote, pool, identifier, true)))
		require.Equal(t, identifiers[idx], back.Layer(layers.LayerTypeICMPv6Echo).(*layers.ICMPv6Echo).Identifier, "the reply %d returns to its own session", idx)
		requireValidICMPChecksum(t, back)
	}
}

// Test_NAT64s_Allocation_KeepsTheSourcePortInsideTheWindow verifies that a
// flow whose source port lies in the window keeps it.
func Test_NAT64s_Allocation_KeepsTheSourcePortInsideTheWindow(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())

	out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), 1024, remotePort, nil)))

	_, _, sourcePort, _ := endpoints(t, out)
	require.Equal(t, uint16(1024), sourcePort)
}

// Test_NAT64s_Allocation_HashesThePortOutsideTheWindow verifies that a flow
// outside the window takes a port of the window of its own parity.
//
// Every destination of one client endpoint starts from the same port.
func Test_NAT64s_Allocation_HashesThePortOutsideTheWindow(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 4096
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	otherRemote := netip.MustParseAddr(otherRemoteAddress)

	even := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(nat64Prefix, remoteAddress), 50000, remotePort, nil)))
	odd := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(nat64Prefix, remoteAddress), 50001, remotePort, nil)))
	elsewhere := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(nat64Prefix, otherRemoteAddress), 50000, remotePort, nil)))

	// An allocated source port leaves the remote of the flow alone.
	for _, tc := range []struct {
		name   string
		remote netip.Addr
		packet gopacket.Packet
	}{
		{name: "even", remote: remote, packet: even},
		{name: "odd", remote: remote, packet: odd},
		{name: "elsewhere", remote: otherRemote, packet: elsewhere},
	} {
		_, destination, _, destinationPort := endpoints(t, tc.packet)
		require.Equal(t, tc.remote, destination, "the %s flow reaches its remote", tc.name)
		require.Equal(t, remotePort, destinationPort, "the %s flow keeps its remote port", tc.name)
		requireValidChecksums(t, tc.packet)
	}

	_, _, evenPort, _ := endpoints(t, even)
	_, _, oddPort, _ := endpoints(t, odd)
	_, _, elsewherePort, _ := endpoints(t, elsewhere)
	for port, parity := range map[uint16]uint16{evenPort: 0, oddPort: 1} {
		require.GreaterOrEqual(t, port, uint16(1024))
		require.Less(t, port, uint16(4096))
		require.Equal(t, parity, port%2, "the parity of the source port is kept")
	}
	require.Equal(t, evenPort, elsewherePort, "every destination of one client endpoint starts from the same port")
}

// Test_NAT64s_Allocation_ProbesTakenTuples verifies that flows starting from
// the same external port each step on to the next port of the parity.
//
// As many as collide do so, and the return traffic of each reaches its own
// client port under a valid checksum.
func Test_NAT64s_Allocation_ProbesTakenTuples(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	pool := netip.MustParseAddr(poolAddress)
	ports := collidingPorts(t, protocolUDP, 3, 1024, 1040)

	external := make([]uint16, 0, len(ports))
	for _, clientPort := range ports {
		out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, clientPort, remotePort, nil)))
		_, _, sourcePort, _ := endpoints(t, out)
		requireValidChecksums(t, out)
		external = append(external, sourcePort)
	}
	// The first flow takes the derived port and each next one steps two
	// on, the next port of the parity.
	first := derivedPort(client, ports[0], protocolUDP, 1024, 1040)
	require.Equal(t, []uint16{first, first + 2, first + 4}, external)

	for idx, externalPort := range external {
		back := oneOutput(t, nat64s.wanRound(t, udpFrame(t, remote, pool, remotePort, externalPort, nil)))
		_, _, _, clientPort := endpoints(t, back)
		require.Equal(t, ports[idx], clientPort, "the flow %d returns to its own client port", idx)
		requireValidChecksums(t, back)
	}
}

// Test_NAT64s_Allocation_ProbesTheOtherParityOnceItsOwnIsTaken verifies that
// a flow steps over to the other parity once its own is taken.
//
// That goes on until the whole window is taken, and a further flow is then
// dropped.
func Test_NAT64s_Allocation_ProbesTheOtherParityOnceItsOwnIsTaken(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1030
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	// The window holds three ports of each parity, and the flows fill
	// those of their own parity before the others.
	ports := collidingPorts(t, protocolUDP, 7, 1024, 1030)
	want := []uint16{1024, 1026, 1028, 1025, 1027, 1029}
	for idx, wantPort := range want {
		out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, ports[idx], remotePort, nil)))
		_, _, sourcePort, _ := endpoints(t, out)
		require.Equal(t, wantPort, sourcePort, "the flow %d", idx)
	}

	// The seventh flow finds the whole window taken.
	allDropped(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, ports[6], remotePort, nil)), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_insert_failed"))
	require.Equal(t, 6, entries(nat64s.sessions.Tables()[0]), "the seventh flow is recorded nowhere")
}

// Test_NAT64s_UDP_ReplyWithoutChecksumGetsAValidOne verifies that an IPv4
// reply without a UDP checksum reaches the client with a valid one.
//
// IPv4 allows a reply without one; it is rewritten back to the client's own
// port and reaches the client over IPv6, which requires a checksum.
func Test_NAT64s_UDP_ReplyWithoutChecksumGetsAValidOne(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, nil)))
	_, _, allocated, _ := endpoints(t, out)

	back := oneOutput(t, nat64s.wanRound(t, udpFrameWithoutChecksum(t, remote, pool, remotePort, allocated)))
	_, _, _, destinationPort := endpoints(t, back)
	require.Equal(t, clientPort, destinationPort)
	requireValidChecksums(t, back)
}

// udpFrameWithoutChecksum is udpFrame with the UDP checksum left zero, as
// IPv4 lets a sender do.
func udpFrameWithoutChecksum(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16) []byte {
	t.Helper()
	header, network, family := ipHeader(source, destination, layers.IPProtocolUDP)
	// The transport layer is bound to the network one as in every frame;
	// the checksum computation is left out on purpose.
	transport := checksummed(t, network, &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}, gopacket.Payload(nil))
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true}, append([]gopacket.SerializableLayer{ethernet(family), header}, transport...)...))
	frame := buffer.Bytes()
	require.Zero(t, xpacket.ParseEtherPacket(frame).Layer(layers.LayerTypeUDP).(*layers.UDP).Checksum, "the datagram carries no checksum")
	return frame
}

// Test_NAT64s_UDP_DatagramWithoutChecksumLeavesWithAValidOne verifies that a
// datagram without a UDP checksum leaves with a valid one.
//
// IPv6 forbids a datagram without one, but the wire may carry it; it is
// allocated a port and leaves with a valid checksum.
func Test_NAT64s_UDP_DatagramWithoutChecksumLeavesWithAValidOne(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)

	out := oneOutput(t, nat64s.lanRound(t, udpFrameWithoutChecksum(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort)))
	_, _, sourcePort, _ := endpoints(t, out)
	require.Less(t, sourcePort, uint16(1040), "the datagram is allocated a port of the window")
	requireValidChecksums(t, out)
}

// Test_NAT64s_ICMP_ErrorIsDroppedThoughASessionMatchesItsBytes verifies that
// an ICMP error is dropped on the module's own counter, not by a table miss.
func Test_NAT64s_ICMP_ErrorIsDroppedThoughASessionMatchesItsBytes(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)

	request := oneOutput(t, nat64s.lanRound(t, echoFrame(t, client, synthesized(nat64Prefix, remoteAddress), echoID, false)))
	allocated := request.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4).Id

	// The datagram the error quotes: the echo as it left, towards the
	// remote.
	quotedHeader := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4, SrcIP: net.IP(pool.AsSlice()), DstIP: net.IP(remote.AsSlice())}
	quoted := serialize(t, append([]gopacket.SerializableLayer{quotedHeader}, checksummed(t, quotedHeader, &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(uint8(layers.ICMPv4TypeEchoRequest), 0), Id: allocated, Seq: 7})...)...)
	unreachable := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(uint8(layers.ICMPv4TypeDestinationUnreachable), 1), Id: allocated}

	countersBefore := nat64s.movedCounters(t)
	allDropped(t, nat64s.wanRound(t, ipPacketOf(t, remote, pool, layers.IPProtocolICMPv4, unreachable, gopacket.Payload(quoted))), 1)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_icmp_unsupported"))
	require.Equal(t, countersBefore+1, nat64s.movedCounters(t), "the module's own check alone refuses it")
}

// derivedGroups returns the even client source ports of the range by the
// external port their flows of the protocol start from in the window.
func derivedGroups(protocol uint16, windowLo, windowHi uint32) map[uint16][]uint16 {
	client := netip.MustParseAddr(clientAddress)
	groups := map[uint16][]uint16{}
	for port := uint16(60000); port < 61000; port += 2 {
		derived := derivedPort(client, port, protocol, windowLo, windowHi)
		groups[derived] = append(groups[derived], port)
	}
	return groups
}

// collidingPorts returns even client source ports whose flows of the protocol
// start from the same external port.
//
// They lie outside the narrow windows the scenarios pass here: those of the
// first port of the range with that many.
func collidingPorts(t testing.TB, protocol uint16, count int, windowLo, windowHi uint32) []uint16 {
	t.Helper()
	client := netip.MustParseAddr(clientAddress)
	groups := derivedGroups(protocol, windowLo, windowHi)
	for port := uint16(60000); port < 61000; port += 2 {
		if ports := groups[derivedPort(client, port, protocol, windowLo, windowHi)]; len(ports) >= count {
			return ports[:count]
		}
	}
	t.Fatalf("no %d client ports of the range derive the same port", count)
	return nil
}

// portsDeriving returns even client source ports whose flows start from the
// given external port.
//
// They lie outside the narrow windows the scenarios pass here.
func portsDeriving(t testing.TB, want uint16, count int, windowLo, windowHi uint32) []uint16 {
	t.Helper()
	ports := derivedGroups(protocolUDP, windowLo, windowHi)[want]
	if len(ports) < count {
		t.Fatalf("no %d client ports of the range derive the port %d", count, want)
	}
	return ports[:count]
}

// Test_NAT64s_Allocation_WrapsFromTheLastPortOfTheParityToItsFirst verifies
// that a walk past the last port of a parity wraps to its first.
//
// A flow whose derived port is the last of its parity in the window and is
// taken steps over to the first port of the parity, not past the window.
func Test_NAT64s_Allocation_WrapsFromTheLastPortOfTheParityToItsFirst(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1030
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	// 1028 is the last even port of the window.
	ports := portsDeriving(t, 1028, 2, 1024, 1030)
	for idx, want := range []uint16{1028, 1024} {
		out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, ports[idx], remotePort, nil)))
		_, _, sourcePort, _ := endpoints(t, out)
		require.Equal(t, want, sourcePort, "the flow %d", idx)
	}
}

// Test_NAT64s_Allocation_ProbesReachTheLastFreePortWithinTheBudget verifies
// that the probes reach the last free port of the window within their budget.
//
// With every other port taken, a flow derived onto a taken port still takes
// the one left.
func Test_NAT64s_Allocation_ProbesReachTheLastFreePortWithinTheBudget(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1030
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	// The window holds six ports, and so the budget is six probes.
	//
	// The flows take 1028, then 1024, 1026, 1025 and 1027 in turn, which leaves
	// 1029 for a flow derived onto the taken 1028.
	last := portsDeriving(t, 1028, 2, 1024, 1030)
	first := portsDeriving(t, 1024, 4, 1024, 1030)
	flows := []struct {
		clientPort uint16
		want       uint16
	}{
		{clientPort: last[0], want: 1028},
		{clientPort: first[0], want: 1024},
		{clientPort: first[1], want: 1026},
		{clientPort: first[2], want: 1025},
		{clientPort: first[3], want: 1027},
		{clientPort: last[1], want: 1029},
	}
	for idx, flow := range flows {
		out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, flow.clientPort, remotePort, nil)))
		_, _, sourcePort, _ := endpoints(t, out)
		require.Equal(t, flow.want, sourcePort, "the flow %d", idx)
	}
}

// Test_NAT64s_Allocation_ExhaustedProbesDrop verifies that a flow finding
// every port of its window taken is dropped and recorded nowhere.
func Test_NAT64s_Allocation_ExhaustedProbesDrop(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1026
	nat64s := setupNAT64s(t, config)
	client := netip.MustParseAddr(clientAddress)
	otherClient := netip.MustParseAddr(otherClientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)

	// The window holds one port of each parity: the even endpoint takes
	// the even port, the odd one the odd port.
	_, _, firstPort, _ := endpoints(t, oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, 60000, remotePort, nil))))
	_, _, secondPort, _ := endpoints(t, oneOutput(t, nat64s.lanRound(t, udpFrame(t, client, remoteUnderPrefix, 60001, remotePort, nil))))
	require.Equal(t, uint16(1024), firstPort)
	require.Equal(t, uint16(1025), secondPort)

	// A third endpoint of the even parity finds both ports taken.
	allDropped(t, nat64s.lanRound(t, udpFrame(t, otherClient, remoteUnderPrefix, 60002, remotePort, nil)), 1)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_insert_failed"))
	require.Equal(t, 2, entries(nat64s.sessions.Tables()[0]), "the third flow is recorded nowhere")
	require.Equal(t, 2, entries(nat64s.sessions.Tables()[1]))
}

// Test_NAT64s_Allocation_EmptyPoolDrops verifies that a packet finding an
// empty pool is dropped and counted.
func Test_NAT64s_Allocation_EmptyPoolDrops(t *testing.T) {
	config := sessionConfig()
	config.Pool = nil
	nat64s := setupNAT64s(t, config)

	allDropped(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, nil)), 1)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_pool_empty"))
	require.Zero(t, entries(nat64s.sessions.Tables()[0]))
}

// Test_NAT64s_TCP_FirstPacketWithoutSynDrops verifies that a TCP packet
// that is no SYN opens no session and is dropped and counted.
func Test_NAT64s_TCP_FirstPacketWithoutSynDrops(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())

	allDropped(t, nat64s.lanRound(t, tcpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, tcpFlags{ack: true})), 1)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_not_syn"))
	require.Zero(t, entries(nat64s.sessions.Tables()[0]))
}

// Test_NAT64s_WanSynCreatesNothing verifies that a SYN from the IPv4 side
// creates no session.
//
// The remote is to repeat it once the client's SYN has opened one.
func Test_NAT64s_WanSynCreatesNothing(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())

	allDropped(t, nat64s.wanRound(t, tcpFrame(t, netip.MustParseAddr(remoteAddress), netip.MustParseAddr(poolAddress), remotePort, clientPort, tcpFlags{syn: true})), 1)

	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_wan_state_miss"))
	require.Zero(t, entries(nat64s.sessions.Tables()[0]))
	require.Zero(t, entries(nat64s.sessions.Tables()[1]))
}

// Test_NAT64s_WanLookupNeedsTheWholeTuple verifies that a packet from the
// IPv4 side reaches a client only through its whole translated tuple.
//
// Another remote address or another remote port misses.
func Test_NAT64s_WanLookupNeedsTheWholeTuple(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	pool := netip.MustParseAddr(poolAddress)
	remote := netip.MustParseAddr(remoteAddress)

	oneOutput(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, nil)))

	misses := []struct {
		name       string
		source     netip.Addr
		sourcePort uint16
	}{
		{name: "another remote address", source: netip.MustParseAddr(otherRemoteAddress), sourcePort: remotePort},
		{name: "another remote port", source: remote, sourcePort: remotePort + 1},
	}
	for _, tc := range misses {
		t.Run(tc.name, func(t *testing.T) {
			allDropped(t, nat64s.wanRound(t, udpFrame(t, tc.source, pool, tc.sourcePort, clientPort, nil)), 1)
		})
	}
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_wan_state_miss"))
}

// Test_NAT64s_Filtering_DropsWhatTakesNoSession verifies that a packet no
// session can serve is dropped on its own counter and recorded nowhere.
func Test_NAT64s_Filtering_DropsWhatTakesNoSession(t *testing.T) {
	client := netip.MustParseAddr(clientAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	quoted := ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolUDP, &layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)})
	unreachable := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(uint8(layers.ICMPv6TypeDestinationUnreachable), 0)}
	solicitation := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(uint8(layers.ICMPv6TypeRouterSolicitation), 0)}
	// A window the scenarios' client port lies outside of.
	narrow := sessionConfig()
	narrow.PortLo, narrow.PortHi = 1024, 1040
	// One option of four data bytes: a hop-by-hop header of one row.
	hopByHop := &layers.IPv6HopByHop{}
	hopByHop.NextHeader = layers.IPProtocolIPv6Fragment
	hopByHop.Options = []*layers.IPv6HopByHopOption{{OptionType: 1, OptionData: make([]byte, 4)}}
	// A fragment header of an atomic fragment, by its bytes: next header,
	// reserved, offset and flags, identification.
	atomicFragment := []byte{17, 0, 0, 0, 0, 0, 0, 0}
	// An unchecked header that names a Fragment header, by its bytes.
	namingFragment := []byte{44, 0, 0, 0, 0, 0, 0, 0}
	cases := []struct {
		name    string
		config  nat64shm.Config
		wan     bool
		frame   []byte
		counter string
	}{
		{
			name:    "source under a configured prefix loops",
			frame:   udpFrame(t, synthesized(nat64Prefix, "192.0.2.9"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_hairpin_loop",
		},
		{
			name:    "destination under no configured prefix",
			frame:   udpFrame(t, client, netip.MustParseAddr("2001:1:2::3"), clientPort, remotePort, nil),
			counter: "nat64s_no_prefix",
		},
		{
			name:    "client addressing a pool address, which nothing hairpins yet",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, poolAddress), clientPort, remotePort, nil),
			counter: "nat64s_hairpin_missed",
		},
		{
			name:    "unspecified source",
			frame:   udpFrame(t, netip.MustParseAddr("::"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "link-local source",
			frame:   udpFrame(t, netip.MustParseAddr("fe80::1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "multicast destination",
			frame:   udpFrame(t, client, netip.MustParseAddr("ff02::1"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "ipv4-mapped source",
			frame:   udpFrame(t, netip.MustParseAddr("::ffff:192.0.2.1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "loopback source",
			frame:   udpFrame(t, netip.MustParseAddr("::1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "source under the well-known prefix around a non-global address",
			frame:   udpFrame(t, synthesized(wellKnownPrefix, "192.0.2.1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "source under the well-known prefix around a link-local address",
			frame:   udpFrame(t, synthesized(wellKnownPrefix, "169.254.1.1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "source under the well-known prefix around a loopback address",
			frame:   udpFrame(t, synthesized(wellKnownPrefix, "127.0.0.1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "source under the well-known prefix around a multicast address",
			frame:   udpFrame(t, synthesized(wellKnownPrefix, "224.0.0.1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "source under the well-known prefix around a reserved address",
			frame:   udpFrame(t, synthesized(wellKnownPrefix, "240.0.0.1"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "source under the well-known prefix around a broadcast address",
			frame:   udpFrame(t, synthesized(wellKnownPrefix, "255.255.255.255"), remoteUnderPrefix, clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "this-network remote",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, "0.1.2.3"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "loopback remote",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, "127.0.0.1"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "link-local remote",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, "169.254.1.1"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "multicast remote",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, "224.0.0.1"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "reserved remote",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, "240.0.0.1"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "broadcast remote",
			frame:   udpFrame(t, client, synthesized(nat64Prefix, "255.255.255.255"), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name:    "non-global remote under the well-known prefix",
			config:  wellKnownConfig(),
			frame:   udpFrame(t, client, synthesized(wellKnownPrefix, remoteAddress), clientPort, remotePort, nil),
			counter: "nat64s_non_global",
		},
		{
			name: "first fragment of a datagram",
			frame: ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolIPv6Fragment,
				&layers.IPv6Fragment{NextHeader: layers.IPProtocolUDP, MoreFragments: true},
				&layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)}),
			counter: "nat64s_fragmented",
		},
		{
			name: "later fragment of a datagram",
			frame: ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolIPv6Fragment,
				&layers.IPv6Fragment{NextHeader: layers.IPProtocolUDP, FragmentOffset: 1},
				gopacket.Payload(make([]byte, 8))),
			counter: "nat64s_fragmented",
		},
		{
			name:    "fragment of an ipv4 datagram",
			wan:     true,
			frame:   ipv4Fragment(t, netip.MustParseAddr(remoteAddress), netip.MustParseAddr(poolAddress), remotePort, clientPort),
			counter: "nat64s_fragmented",
		},
		{
			// The parser flags no atomic fragment, and the port of the
			// flow would be rewritten outside the window.
			name:   "atomic fragment, offset zero and no more flag",
			config: narrow,
			frame: ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolIPv6Fragment,
				&layers.IPv6Fragment{NextHeader: layers.IPProtocolUDP},
				&layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)}),
			counter: "nat64s_fragmented",
		},
		{
			name:   "atomic fragment behind a hop-by-hop header",
			config: narrow,
			frame: ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolIPv6HopByHop,
				hopByHop,
				&layers.IPv6Fragment{NextHeader: layers.IPProtocolUDP},
				&layers.UDP{SrcPort: layers.UDPPort(clientPort), DstPort: layers.UDPPort(remotePort)}),
			counter: "nat64s_fragmented",
		},
		{
			// A routing header of its fixed eight bytes, by its bytes.
			name:    "atomic fragment behind a routing header",
			config:  narrow,
			frame:   udpBehindExtensionHeaders(t, remoteUnderPrefix, layers.IPProtocolIPv6Routing, append([]byte{44, 0, 2, 0, 0, 0, 0, 0}, atomicFragment...), clientPort, remotePort),
			counter: "nat64s_fragmented",
		},
		{
			// One option of four data bytes: a header of one row, by its
			// bytes.
			name:    "atomic fragment behind destination options",
			config:  narrow,
			frame:   udpBehindExtensionHeaders(t, remoteUnderPrefix, layers.IPProtocolIPv6Destination, append([]byte{44, 0, 1, 4, 0, 0, 0, 0}, atomicFragment...), clientPort, remotePort),
			counter: "nat64s_fragmented",
		},
		{
			// An authentication header of one word past its fixed two, by
			// its bytes.
			name:    "atomic fragment behind an authentication header",
			config:  narrow,
			frame:   udpBehindExtensionHeaders(t, remoteUnderPrefix, layers.IPProtocolAH, append([]byte{44, 1, 0, 0, 1, 2, 3, 4, 0, 0, 0, 1}, atomicFragment...), clientPort, remotePort),
			counter: "nat64s_fragmented",
		},
		{
			// A hop-by-hop header of two rows, two options of six and
			// eight bytes, then a routing header: by their bytes.
			name:    "atomic fragment behind a long header and a routing header",
			config:  narrow,
			frame:   udpBehindExtensionHeaders(t, remoteUnderPrefix, layers.IPProtocolIPv6HopByHop, append([]byte{43, 1, 1, 4, 0, 0, 0, 0, 5, 6, 0, 0, 0, 0, 0, 0, 44, 0, 2, 0, 0, 0, 0, 0}, atomicFragment...), clientPort, remotePort),
			counter: "nat64s_fragmented",
		},
		{
			// An authentication header of one word past its fixed two,
			// then a routing header: by their bytes.
			name:    "atomic fragment behind an authentication header and a routing header",
			config:  narrow,
			frame:   udpBehindExtensionHeaders(t, remoteUnderPrefix, layers.IPProtocolAH, append([]byte{43, 1, 0, 0, 1, 2, 3, 4, 0, 0, 0, 1, 44, 0, 2, 0, 0, 0, 0, 0}, atomicFragment...), clientPort, remotePort),
			counter: "nat64s_fragmented",
		},
		{
			// The declared payload ends where the named hop-by-hop
			// header begins; the parser checked none of what trails.
			name:    "no payload naming a hop-by-hop header",
			frame:   ipv6Declaring(t, remoteUnderPrefix, layers.IPProtocolIPv6HopByHop, 0, namingFragment),
			counter: "nat64s_malformed",
		},
		{
			// The declared payload ends with the hop-by-hop header,
			// which names another; the parser checked the first alone.
			name:    "payload ending at a header that names another",
			frame:   ipv6Declaring(t, remoteUnderPrefix, layers.IPProtocolIPv6HopByHop, 8, append([]byte{60, 0, 1, 4, 0, 0, 0, 0}, namingFragment...)),
			counter: "nat64s_malformed",
		},
		{
			name:    "icmpv6 error",
			frame:   ipPacketOf(t, netip.MustParseAddr("2001:db8::ff"), remoteUnderPrefix, layers.IPProtocolICMPv6, unreachable, gopacket.Payload(quoted)),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "icmpv6 message that is no echo",
			frame:   ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolICMPv6, solicitation, gopacket.Payload(make([]byte, 4))),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "icmpv4 error",
			wan:     true,
			frame:   ipPacketOf(t, netip.MustParseAddr("192.0.2.255"), netip.MustParseAddr(poolAddress), layers.IPProtocolICMPv4, &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(uint8(layers.ICMPv4TypeDestinationUnreachable), 0)}),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "icmpv4 message that is no echo",
			wan:     true,
			frame:   ipPacketOf(t, netip.MustParseAddr(remoteAddress), netip.MustParseAddr(poolAddress), layers.IPProtocolICMPv4, &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(13, 0)}, gopacket.Payload(make([]byte, 4))),
			counter: "nat64s_icmp_unsupported",
		},
		{
			name:    "icmpv4 echo over ipv6",
			frame:   ipPacketOf(t, client, remoteUnderPrefix, layers.IPProtocolICMPv4, &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(uint8(layers.ICMPv4TypeEchoRequest), 0), Id: echoID, Seq: 7}),
			counter: "nat64s_icmp_unsupported",
		},
		{
			// An echo request, by its bytes: type 128, then code, checksum,
			// identifier and sequence.
			name:    "icmpv6 echo over ipv4",
			wan:     true,
			frame:   ipPacketOf(t, netip.MustParseAddr(remoteAddress), netip.MustParseAddr(poolAddress), layers.IPProtocolICMPv6, gopacket.Payload([]byte{128, 0, 0, 0, 0x12, 0x34, 0, 7})),
			counter: "nat64s_icmp_unsupported",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := tc.config
			if config.Map == "" {
				config = sessionConfig()
			}
			nat64s := setupNAT64s(t, config)

			if tc.wan {
				allDropped(t, nat64s.wanRound(t, tc.frame), 1)
			} else {
				allDropped(t, nat64s.lanRound(t, tc.frame), 1)
			}

			require.Equal(t, uint64(1), nat64s.moduleCounter(t, tc.counter))
			require.Equal(t, uint64(1), nat64s.movedCounters(t), "one counter of the module alone moves, by one")
			require.Zero(t, entries(nat64s.sessions.Tables()[0]))
			require.Zero(t, entries(nat64s.sessions.Tables()[1]))
		})
	}
}

// wellKnownConfig returns the session configuration under the Well-Known
// Prefix.
func wellKnownConfig() nat64shm.Config {
	config := sessionConfig()
	config.Prefixes = [][]byte{prefixNetwork(wellKnownPrefix)}
	return config
}

// Test_NAT64s_Filtering_ServesAGlobalRemoteUnderTheWellKnownPrefix verifies
// that a global remote translates under the Well-Known Prefix.
func Test_NAT64s_Filtering_ServesAGlobalRemoteUnderTheWellKnownPrefix(t *testing.T) {
	nat64s := setupNAT64s(t, wellKnownConfig())

	out := oneOutput(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(wellKnownPrefix, "8.8.8.8"), clientPort, remotePort, nil)))

	_, destination, _, _ := endpoints(t, out)
	require.Equal(t, netip.MustParseAddr("8.8.8.8"), destination)
}

// Test_NAT64s_Filtering_ReadsNoHeaderPastTheDeclaredPacket verifies that a
// transport header is read as far as the IP packet declares.
//
// A header that end cuts short, its remainder in a padding or a forged
// tail, takes and refreshes no session: the packet is dropped as malformed,
// an echo's alike. A whole header with bytes past the end is served as any
// other.
func Test_NAT64s_Filtering_ReadsNoHeaderPastTheDeclaredPacket(t *testing.T) {
	client := netip.MustParseAddr(clientAddress)
	remote := netip.MustParseAddr(remoteAddress)
	pool := netip.MustParseAddr(poolAddress)
	remoteUnderPrefix := synthesized(nat64Prefix, remoteAddress)
	tcpSyn := transportHeaderOf(t, clientSegment(t, tcpFlags{syn: true}), layers.LayerTypeTCP)
	udpHeader := transportHeaderOf(t, clientDatagram(t), layers.LayerTypeUDP)
	requestFrame := echoFrame(t, client, remoteUnderPrefix, echoID, false)
	echoRequest := slices.Concat(
		transportHeaderOf(t, requestFrame, layers.LayerTypeICMPv6),
		transportHeaderOf(t, requestFrame, layers.LayerTypeICMPv6Echo),
	)

	for _, tc := range []struct {
		name  string
		frame func(t *testing.T) []byte
	}{
		{
			name:  "ipv6 declaring four payload bytes over a TCP header",
			frame: func(t *testing.T) []byte { return ipv6Declaring(t, remoteUnderPrefix, layers.IPProtocolTCP, 4, tcpSyn) },
		},
		{
			name: "ipv6 declaring four payload bytes over a UDP header",
			frame: func(t *testing.T) []byte {
				return ipv6Declaring(t, remoteUnderPrefix, layers.IPProtocolUDP, 4, udpHeader)
			},
		},
		{
			name: "ipv6 declaring four payload bytes over an echo header",
			frame: func(t *testing.T) []byte {
				return ipv6Declaring(t, remoteUnderPrefix, layers.IPProtocolICMPv6, 4, echoRequest)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nat64s := setupNAT64s(t, sessionConfig())

			allDropped(t, nat64s.lanRound(t, tc.frame(t)), 1)
			require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_malformed"))
			require.Zero(t, entries(nat64s.sessions.Tables()[0]), "no session")
		})
	}

	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))

	// Four bytes past the declared end of a whole header, from either side.
	nat64s.advanceTo(t, startTime.Add(time.Second))
	oneOutput(t, nat64s.lanRound(t, append(clientDatagram(t), 0, 0, 0, 0)))
	nat64s.requireReached(t, append(remoteDatagram(t), 0, 0, 0, 0))
	served := nat64s.lanDeadline(t, protocolUDP)

	// The remote's reply declaring a total length four bytes short of its
	// UDP header.
	nat64s.advanceTo(t, startTime.Add(2*time.Second))
	reply := transportHeaderOf(t, remoteDatagram(t), layers.LayerTypeUDP)
	allDropped(t, nat64s.wanRound(t, ipv4Declaring(t, remote, pool, layers.IPProtocolUDP, 24, reply)), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_malformed"))
	require.Equal(t, served, nat64s.lanDeadline(t, protocolUDP), "the truncated reply refreshed nothing")

	// An echo's reply declaring a total length four bytes short of its
	// header.
	oneOutput(t, nat64s.lanRound(t, echoFrame(t, client, remoteUnderPrefix, echoID, false)))
	echoReply := transportHeaderOf(t, echoFrame(t, remote, pool, echoID, true), layers.LayerTypeICMPv4)
	allDropped(t, nat64s.wanRound(t, ipv4Declaring(t, remote, pool, layers.IPProtocolICMPv4, 24, echoReply)), 1)
	require.Equal(t, uint64(2), nat64s.moduleCounter(t, "nat64s_malformed"))
}
