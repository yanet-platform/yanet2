package nat64_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	nat64 "github.com/yanet-platform/yanet2/modules/nat64/controlplane"
	nat64pb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64pb/v1"
)

// The scenarios on what a packet carries: the start of the datagram an ICMP
// error quotes, a fragment of it, or a header that translates into another
// length.

// The payload of the datagrams these scenarios quote and fragment: a quote or
// a first fragment holds its start, while the checksum in the transport
// header covers all of it.
const quotePayloadLen = 1000

// The identification of the fragments these scenarios translate.
const fragmentIdentification = 0xbeef

// The two ends of the datagrams these scenarios quote: the IPv4 host and the
// first mapping.
var (
	quoteHost4  = nat64EmbeddedMappings[0].IPv4.As4()
	quoteHost6  = nat64EmbeddedMappings[0].IPv6.As16()
	quoteOuter6 = nat64Synthesized(nat64EmbeddedOuterIPv4)
)

// The two ways a packet travels, from the IPv4 host to the first mapping and
// back, and the error travelling each.
var bothDirections = []struct {
	name  string
	error errorDirection
}{
	{name: "from ipv4", error: fromIPv4},
	{name: "from ipv6", error: fromIPv6},
}

// quoteTransport returns the transport layers of the protocol: a UDP datagram
// or a TCP segment of the translation cases, or an echo request of the
// family.
func quoteTransport(protocol layers.IPProtocol) []gopacket.SerializableLayer {
	switch protocol {
	case layers.IPProtocolUDP:
		return []gopacket.SerializableLayer{udpHeader()}
	case layers.IPProtocolTCP:
		return []gopacket.SerializableLayer{tcpSyn()}
	case layers.IPProtocolICMPv4:
		return []gopacket.SerializableLayer{echo4(layers.ICMPv4TypeEchoRequest, 0x1234, 1)}
	default:
		return echo6(layers.ICMPv6TypeEchoRequest, 0x1234, 1)
	}
}

// quotePayload returns so many bytes of 0x42.
func quotePayload(length int) gopacket.Payload {
	return bytes.Repeat([]byte{0x42}, length)
}

// quotedV4 returns the IPv4 datagram of the protocol from the source to the
// destination, its transport header followed by the payload, with the lengths
// and checksums its sender gives the whole of it.
func quotedV4(t testing.TB, protocol layers.IPProtocol, source, destination [4]byte, payload int) []byte {
	t.Helper()
	return packet4(t, protocol, source, destination, append(quoteTransport(protocol), quotePayload(payload))...)
}

// quotedV6 is quotedV4 over IPv6, behind the fragment header when it is not
// nil.
func quotedV6(t testing.TB, protocol layers.IPProtocol, source, destination [16]byte, fragment *layers.IPv6Fragment, payload int) []byte {
	t.Helper()
	stack := []gopacket.SerializableLayer{}
	nextHeader := protocol
	if fragment != nil {
		nextHeader = layers.IPProtocolIPv6Fragment
		stack = append(stack, fragment)
	}
	stack = append([]gopacket.SerializableLayer{ipv6(nextHeader, source, destination)}, stack...)
	return serialize(t, append(stack, append(quoteTransport(protocol), quotePayload(payload))...)...)
}

// quotedDontFragment4 returns quotedV4 of a UDP datagram with the
// don't-fragment flag set: a router quotes the datagram it could not forward
// with the flag set, the case of a Fragmentation Needed error.
func quotedDontFragment4(t *testing.T, payload int) []byte {
	t.Helper()
	header := ipv4(layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4)
	header.Flags = layers.IPv4DontFragment
	return serialize(t, header, udpHeader(), quotePayload(payload))
}

// datagram4 returns in a frame the IPv4 datagram of the protocol from the
// source to the destination carrying the upper layers, its identification as
// given.
func datagram4(t *testing.T, protocol layers.IPProtocol, source, destination [4]byte, identification uint16, upper ...gopacket.SerializableLayer) []byte {
	t.Helper()
	header := ipv4(protocol, source, destination)
	header.Id = identification
	return ethernetFrame(t, layers.EthernetTypeIPv4, serialize(t, append([]gopacket.SerializableLayer{header}, upper...)...))
}

// datagram6 returns in a frame the IPv6 datagram of the protocol from the
// source to the destination carrying the upper layers, behind the fragment
// header when it is not nil.
func datagram6(t testing.TB, protocol layers.IPProtocol, source, destination [16]byte, fragment *layers.IPv6Fragment, upper ...gopacket.SerializableLayer) []byte {
	t.Helper()
	stack := []gopacket.SerializableLayer{}
	nextHeader := protocol
	if fragment != nil {
		nextHeader = layers.IPProtocolIPv6Fragment
		stack = append(stack, fragment)
	}
	stack = append([]gopacket.SerializableLayer{ipv6(nextHeader, source, destination)}, stack...)
	return ethernetFrame(t, layers.EthernetTypeIPv6, serialize(t, append(stack, upper...)...))
}

// errorDirection names the family an ICMP error travels from, the IPv4 host
// or the first mapping: it is translated into the error of the other family
// travelling the same way, quoting the packet travelling the other.
type errorDirection struct {
	fromIPv4 bool
}

// fromIPv4 and fromIPv6 are the two ways an error travels.
var (
	fromIPv4 = errorDirection{fromIPv4: true}
	fromIPv6 = errorDirection{}
)

// overIPv4 returns the error of the type and code on its way over IPv4,
// quoting the packet behind the four bytes rest puts after the checksum: the
// unused ones, the MTU or the pointer.
func (m errorDirection) overIPv4(t testing.TB, icmpType, icmpCode uint8, rest, quoted []byte) []byte {
	t.Helper()
	source, destination := quoteHost4, nat64EmbeddedOuterIPv4
	if m.fromIPv4 {
		source, destination = destination, source
	}
	message := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(icmpType, icmpCode)}
	if len(rest) == 4 {
		message.Id, message.Seq = binary.BigEndian.Uint16(rest[:2]), binary.BigEndian.Uint16(rest[2:])
	}
	return frame4(t, layers.IPProtocolICMPv4, source, destination, message, gopacket.Payload(quoted))
}

// overIPv6 is overIPv4 over IPv6, the IPv4 host being the synthesized address
// of its own; the four bytes are unused when rest is nil.
func (m errorDirection) overIPv6(t testing.TB, icmpType, icmpCode uint8, rest, quoted []byte) []byte {
	t.Helper()
	source, destination := quoteHost6, quoteOuter6
	if m.fromIPv4 {
		source, destination = destination, source
	}
	if rest == nil {
		rest = make([]byte, 4)
	}
	return frame6(t, layers.IPProtocolICMPv6, source, destination,
		&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(icmpType, icmpCode)},
		gopacket.Payload(slices.Concat(rest, quoted)),
	)
}

// timeExceededOverIPv4 returns the Time Exceeded error on its way over IPv4
// quoting the packet.
func (m errorDirection) timeExceededOverIPv4(t testing.TB, quoted []byte) []byte {
	t.Helper()
	return m.overIPv4(t, layers.ICMPv4TypeTimeExceeded, layers.ICMPv4CodeTTLExceeded, nil, quoted)
}

// timeExceededOverIPv6 is timeExceededOverIPv4 over IPv6.
func (m errorDirection) timeExceededOverIPv6(t testing.TB, quoted []byte) []byte {
	t.Helper()
	return m.overIPv6(t, layers.ICMPv6TypeTimeExceeded, layers.ICMPv6CodeHopLimitExceeded, nil, quoted)
}

// fragmentationNeeded returns the Fragmentation Needed error on its way over
// IPv4 quoting the packet and reporting the MTU, zero for none.
func (m errorDirection) fragmentationNeeded(t *testing.T, mtu uint16, quoted []byte) []byte {
	t.Helper()
	rest := binary.BigEndian.AppendUint16([]byte{0, 0}, mtu)
	return m.overIPv4(t, layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodeFragmentationNeeded, rest, quoted)
}

// packetTooBig returns the Packet Too Big error on its way over IPv6 quoting
// the packet and reporting the MTU.
func (m errorDirection) packetTooBig(t *testing.T, mtu uint16, quoted []byte) []byte {
	t.Helper()
	return m.overIPv6(t, layers.ICMPv6TypePacketTooBig, 0, binary.BigEndian.AppendUint32(nil, uint32(mtu)), quoted)
}

// setupNAT64HarnessOfMTU returns a harness of the embedded mappings under the
// MTU limits given, zero leaving a limit unset.
func setupNAT64HarnessOfMTU(t *testing.T, ipv4, ipv6 uint32) *nativetest.Dataplane {
	t.Helper()
	harness, service := setupNAT64Harness(t)
	config := nat64EmbeddedConfig(t)
	config.Mtu = &nat64pb.MTUConfig{Ipv4Mtu: ipv4, Ipv6Mtu: ipv6}
	mustUpdateConfig(t, service, "nat64-test", config)
	return harness
}

// runNAT64WithTailroom leaves exactly the requested growth space behind
// one frame and checks that the round releases every pool allocation.
func runNAT64WithTailroom(t *testing.T, harness *nativetest.Dataplane, tailroom uint16, frame []byte) *nativetest.RoundResult {
	t.Helper()
	outstanding, err := harness.PoolCount()
	require.NoError(t, err)
	result, err := harness.SegmentedRoundWithTailroom(0, 0, []uint16{tailroom}, [][]byte{frame})
	require.NoError(t, err)
	require.Equal(t, outstanding, result.OutstandingMbufs)
	return result
}

// requireRawTranslated fails unless the round run on the input frame puts it
// out as the wanted one and drops nothing.
func requireRawTranslated(t *testing.T, input []byte, result *nativetest.RoundResult, want []byte) {
	t.Helper()
	require.Empty(t, result.Drop, "the frame is not dropped")
	require.Len(t, result.Output, 1, "the frame is put out")
	requirePutOut(t, input, want, result.Output[0])
}

// requireRawDroppedAsMalformed fails unless the round puts nothing out, drops
// the frame and counts it as one malformed packet.
func requireRawDroppedAsMalformed(t *testing.T, harness *nativetest.Dataplane, result *nativetest.RoundResult) {
	t.Helper()
	require.Empty(t, result.Output, "the frame is not put out")
	require.Len(t, result.Drop, 1, "the frame is dropped")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
}

// nopOptions returns the IPv4 options padding a header with so many no
// operations, a multiple of four bytes.
func nopOptions(length int) []layers.IPv4Option {
	return slices.Repeat([]layers.IPv4Option{{OptionType: 1}}, length)
}

// udpWithoutChecksum returns the header of a UDP datagram of the payload
// length without a checksum.
func udpWithoutChecksum(payload int) []byte {
	header := binary.BigEndian.AppendUint16(nil, translationSourcePort)
	header = binary.BigEndian.AppendUint16(header, translationUDPPort)
	header = binary.BigEndian.AppendUint16(header, uint16(8+payload))
	return binary.BigEndian.AppendUint16(header, 0)
}

// Test_NAT64_TranslatesTruncatedQuotesKeepingDeclaredLengths verifies that an
// ICMP error quoting the start of a datagram is translated with the lengths
// the datagram declares and the transport checksum its sender gave the whole
// of it.
//
// A router quotes the Internet header and the first 64 bits of the datagram
// that could not be forwarded, and no more. The quoted header still describes
// the whole datagram, and the checksum in its transport header covers bytes
// the quote does not hold: it is carried over to the new pseudo-header, never
// summed over the quoted bytes. A TCP header quoted short of its checksum
// field comes as it was sent.
func Test_NAT64_TranslatesTruncatedQuotesKeepingDeclaredLengths(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol layers.IPProtocol // over IPv4; the echo is the ICMPv6 one over IPv6
		kept     int               // bytes quoted of the datagram, its header included
	}{
		{name: "a udp header alone", protocol: layers.IPProtocolUDP, kept: 20 + 8},
		{name: "a udp header and four bytes of payload", protocol: layers.IPProtocolUDP, kept: 20 + 12},
		{name: "twelve bytes of a tcp header", protocol: layers.IPProtocolTCP, kept: 20 + 12},
		{name: "a tcp header up to its checksum field", protocol: layers.IPProtocolTCP, kept: 20 + 18},
		{name: "a tcp header up to its urgent pointer", protocol: layers.IPProtocolTCP, kept: 20 + 19},
		{name: "an echo header and four bytes of its data", protocol: layers.IPProtocolICMPv4, kept: 20 + 12},
	} {
		for _, direction := range bothDirections {
			t.Run(tc.name+" "+direction.name, func(t *testing.T) {
				harness, _ := setupNAT64EmbeddedHarness(t)
				overIPv6 := tc.protocol
				if overIPv6 == layers.IPProtocolICMPv4 {
					overIPv6 = layers.IPProtocolICMPv6
				}

				var input, want []byte
				if direction.error.fromIPv4 {
					whole4 := quotedV4(t, tc.protocol, quoteHost4, nat64EmbeddedOuterIPv4, quotePayloadLen)
					whole6 := quotedV6(t, overIPv6, quoteHost6, quoteOuter6, nil, quotePayloadLen)
					input, want = direction.error.timeExceededOverIPv4(t, whole4[:tc.kept]), direction.error.timeExceededOverIPv6(t, whole6[:tc.kept+20])
				} else {
					whole6 := quotedV6(t, overIPv6, quoteOuter6, quoteHost6, nil, quotePayloadLen)
					whole4 := quotedV4(t, tc.protocol, nat64EmbeddedOuterIPv4, quoteHost4, quotePayloadLen)
					input, want = direction.error.timeExceededOverIPv6(t, whole6[:tc.kept+20]), direction.error.timeExceededOverIPv4(t, whole4[:tc.kept])
				}

				requireTranslated(t, harness, input, want)
				require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
			})
		}
	}
}

// Test_NAT64_LeavesAQuotedTCPChecksumCutInHalfAsSent verifies that a TCP
// header quoted up to the first byte of its checksum field keeps that byte as
// it was sent, in both directions: the field is not wholly quoted, and the
// byte behind the message is not read.
//
// The byte closes the frame, and is the only one in which the quote put out
// differs from the translated datagram up to it.
func Test_NAT64_LeavesAQuotedTCPChecksumCutInHalfAsSent(t *testing.T) {
	// The first byte of the checksum field of a TCP header.
	const checksumField = 16

	for _, direction := range bothDirections {
		t.Run(direction.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			// The quote travels the other way than the error does.
			var input, want []byte
			if direction.error.fromIPv4 {
				whole4 := quotedV4(t, layers.IPProtocolTCP, quoteHost4, nat64EmbeddedOuterIPv4, quotePayloadLen)
				whole6 := quotedV6(t, layers.IPProtocolTCP, quoteHost6, quoteOuter6, nil, quotePayloadLen)
				input = fromIPv4.timeExceededOverIPv4(t, whole4[:20+17])

				quoted := slices.Clone(whole6[:40+17])
				quoted[40+checksumField] = whole4[20+checksumField]
				want = fromIPv4.timeExceededOverIPv6(t, quoted)

				// The two checksums differ in that byte, or the case
				// could not tell a carried one from a sent one.
				require.NotEqual(t, whole6[40+checksumField], whole4[20+checksumField], "the first byte of the checksum field")
			} else {
				whole6 := quotedV6(t, layers.IPProtocolTCP, quoteOuter6, quoteHost6, nil, quotePayloadLen)
				whole4 := quotedV4(t, layers.IPProtocolTCP, nat64EmbeddedOuterIPv4, quoteHost4, quotePayloadLen)
				input = fromIPv6.timeExceededOverIPv6(t, whole6[:40+17])

				quoted := slices.Clone(whole4[:20+17])
				quoted[20+checksumField] = whole6[40+checksumField]
				want = fromIPv6.timeExceededOverIPv4(t, quoted)

				require.NotEqual(t, whole6[40+checksumField], whole4[20+checksumField], "the first byte of the checksum field")
			}

			result := runNAT64Frame(t, harness, input)
			require.Empty(t, result.Drop, "the error is not dropped")
			require.Len(t, result.Output, 1, "the error is put out")
			requirePutOut(t, input, want, result.Output[0])
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_BoundsTheQuotationByItsDeclaredLength verifies that an ICMP error
// whose message declares a quotation ending inside a header is dropped and
// counted as malformed, whatever bytes the segment holds behind the message,
// while bytes behind a whole quotation leave its translation untouched.
//
// A frame may hold more than its IP packet declares: the padding of a short
// frame, or bytes a sender appended. None of them is quoted, and a header
// completed from them would carry a checksum that was never sent.
func Test_NAT64_BoundsTheQuotationByItsDeclaredLength(t *testing.T) {
	// Enough to complete any header the quotation is cut inside.
	trailing := bytes.Repeat([]byte{0xde}, 40)

	for _, tc := range []struct {
		name     string
		protocol layers.IPProtocol // over IPv4; the echo is the ICMPv6 one over IPv6
		kept     int               // bytes the message declares quoted, the IP header included
	}{
		{name: "a quoted header cut short", protocol: layers.IPProtocolUDP, kept: 10},
		{name: "a udp header cut after four bytes", protocol: layers.IPProtocolUDP, kept: 20 + 4},
		{name: "a tcp header cut after four bytes", protocol: layers.IPProtocolTCP, kept: 20 + 4},
		{name: "an echo header cut after four bytes", protocol: layers.IPProtocolICMPv4, kept: 20 + 4},
	} {
		for _, direction := range bothDirections {
			t.Run(tc.name+" "+direction.name, func(t *testing.T) {
				harness, _ := setupNAT64EmbeddedHarness(t)
				overIPv6 := tc.protocol
				if overIPv6 == layers.IPProtocolICMPv4 {
					overIPv6 = layers.IPProtocolICMPv6
				}

				// The quote travels the other way than the error does.
				var frame []byte
				if direction.error.fromIPv4 {
					whole4 := quotedV4(t, tc.protocol, quoteHost4, nat64EmbeddedOuterIPv4, quotePayloadLen)
					frame = fromIPv4.timeExceededOverIPv4(t, whole4[:tc.kept])
				} else {
					whole6 := quotedV6(t, overIPv6, quoteOuter6, quoteHost6, nil, quotePayloadLen)
					frame = fromIPv6.timeExceededOverIPv6(t, whole6[:tc.kept+20])
				}

				// The frames run in pooled mbufs: a tight segment
				// leaves an IPv4-to-IPv6 quotation no room to grow
				// into, and the error would be dropped for want of
				// it.
				result := runNAT64Frame(t, harness, slices.Concat(frame, trailing))
				require.Empty(t, result.Output, "the error is not translated")
				require.Len(t, result.Drop, 1, "the error is dropped")
				require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
			})
		}
	}

	// Behind an extension header, only the transport guard drops an echo
	// header cut short.
	//
	// The nested-error check looks as far as an echo header starting the
	// quotation; one behind a Hop-by-Hop header lies beyond it, and its
	// type is among the bytes present.
	t.Run("an echo header behind a hop-by-hop header cut after four bytes from ipv6", func(t *testing.T) {
		harness, _ := setupNAT64EmbeddedHarness(t)
		echo := quotedV6(t, layers.IPProtocolICMPv6, quoteOuter6, quoteHost6, nil, quotePayloadLen)
		quoted := slices.Concat(
			putIPv6(nil, uint16(8+len(echo)-40), layers.IPProtocolIPv6HopByHop, quoteOuter6, quoteHost6),
			putExtensionHeader(nil, layers.IPProtocolICMPv6),
			echo[40:],
		)
		frame := fromIPv6.timeExceededOverIPv6(t, quoted[:40+8+4])

		result := runNAT64Frame(t, harness, slices.Concat(frame, trailing))
		require.Empty(t, result.Output, "the error is not translated")
		require.Len(t, result.Drop, 1, "the error is dropped")
		require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
	})

	for _, direction := range bothDirections {
		t.Run("trailing bytes behind a whole quotation "+direction.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			toMapping4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 32)
			toMapping6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, 32)
			fromMapping4 := quotedV4(t, layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4, 32)
			fromMapping6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, 32)

			var frame, translated []byte
			if direction.error.fromIPv4 {
				frame, translated = fromIPv4.timeExceededOverIPv4(t, toMapping4), fromIPv4.timeExceededOverIPv6(t, toMapping6)
			} else {
				frame, translated = fromIPv6.timeExceededOverIPv6(t, fromMapping6), fromIPv6.timeExceededOverIPv4(t, fromMapping4)
			}
			input := slices.Concat(frame, trailing)
			result := runNAT64Frame(t, harness, input)
			require.Empty(t, result.Drop, "the frame is not dropped")
			require.Len(t, result.Output, 1, "the frame is put out")
			requirePutOut(t, input, slices.Concat(translated, trailing), result.Output[0])
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_TranslatesQuotedFragments verifies that a quoted fragment is
// translated the way a packet is: a first one comes out under a Fragment
// Header from IPv4 and as an IPv4 first fragment from IPv6, its
// identification copied, or taken from its low-order half, and a fragment
// other than the first keeps its offset of so many eight-octet units and its
// payload as it is. A first fragment keeps its checksum as it stands, present
// or absent.
func Test_NAT64_TranslatesQuotedFragments(t *testing.T) {
	fragmentPayload := bytes.Repeat([]byte{0x42}, 32)
	firstFragment := &layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolUDP,
		MoreFragments:  true,
		Identification: fragmentIdentification,
	}
	middleFragment := &layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolUDP,
		FragmentOffset: 100,
		Identification: fragmentIdentification,
	}

	for _, tc := range []struct {
		name     string
		overIPv4 func(t *testing.T, source, destination [4]byte) []byte
		overIPv6 func(t *testing.T, source, destination [16]byte) []byte
	}{
		{
			name: "a first fragment with a transport checksum",
			overIPv4: func(t *testing.T, source, destination [4]byte) []byte {
				header := ipv4(layers.IPProtocolUDP, source, destination)
				header.Id, header.Flags = fragmentIdentification, layers.IPv4MoreFragments
				return serialize(t, header, udpHeader(), gopacket.Payload(fragmentPayload))
			},
			overIPv6: func(t *testing.T, source, destination [16]byte) []byte {
				return quotedV6(t, layers.IPProtocolUDP, source, destination, firstFragment, len(fragmentPayload))
			},
		},
		{
			name: "a first fragment without a transport checksum",
			overIPv4: func(t *testing.T, source, destination [4]byte) []byte {
				header := ipv4(layers.IPProtocolUDP, source, destination)
				header.Id, header.Flags = fragmentIdentification, layers.IPv4MoreFragments
				return serialize(t, header, gopacket.Payload(slices.Concat(udpWithoutChecksum(len(fragmentPayload)), fragmentPayload)))
			},
			overIPv6: func(t *testing.T, source, destination [16]byte) []byte {
				return serialize(t, ipv6(layers.IPProtocolIPv6Fragment, source, destination), firstFragment,
					gopacket.Payload(slices.Concat(udpWithoutChecksum(len(fragmentPayload)), fragmentPayload)),
				)
			},
		},
		{
			name: "a fragment other than the first",
			overIPv4: func(t *testing.T, source, destination [4]byte) []byte {
				header := ipv4(layers.IPProtocolUDP, source, destination)
				header.Id, header.FragOffset, header.Length = fragmentIdentification, 100, 1500
				return serializeAsSet(t, header, gopacket.Payload([]byte{1, 2, 3, 4, 5, 6, 7, 8}))
			},
			overIPv6: func(t *testing.T, source, destination [16]byte) []byte {
				header := ipv6(layers.IPProtocolIPv6Fragment, source, destination)
				header.Length = 1488
				return serializeAsSet(t, header, middleFragment, gopacket.Payload([]byte{1, 2, 3, 4, 5, 6, 7, 8}))
			},
		},
	} {
		for _, direction := range bothDirections {
			t.Run(tc.name+" "+direction.name, func(t *testing.T) {
				harness, _ := setupNAT64EmbeddedHarness(t)
				// The quote travels the other way than the error does.
				over4, over6 := tc.overIPv4(t, quoteHost4, nat64EmbeddedOuterIPv4), tc.overIPv6(t, quoteHost6, quoteOuter6)
				if !direction.error.fromIPv4 {
					over4, over6 = tc.overIPv4(t, nat64EmbeddedOuterIPv4, quoteHost4), tc.overIPv6(t, quoteOuter6, quoteHost6)
				}

				var input, want []byte
				if direction.error.fromIPv4 {
					input, want = direction.error.timeExceededOverIPv4(t, over4), direction.error.timeExceededOverIPv6(t, over6)
				} else {
					input, want = direction.error.timeExceededOverIPv6(t, over6), direction.error.timeExceededOverIPv4(t, over4)
				}

				requireTranslated(t, harness, input, want)
				require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
			})
		}
	}
}

// Test_NAT64_TranslatesAQuotedPacketWithDontFragmentSet verifies that the
// don't-fragment flag of a quoted packet, which only says the datagram was not
// fragmented, gives the quote no Fragment Header.
func Test_NAT64_TranslatesAQuotedPacketWithDontFragmentSet(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	header := ipv4(layers.IPProtocolICMPv4, quoteHost4, nat64EmbeddedOuterIPv4)
	header.Flags = layers.IPv4DontFragment

	requireTranslated(t, harness,
		fromIPv4.timeExceededOverIPv4(t, serialize(t, header, echo4(layers.ICMPv4TypeEchoRequest, 0x1234, 1), quotedData())),
		fromIPv4.timeExceededOverIPv6(t, quotedV6(t, layers.IPProtocolICMPv6, quoteHost6, quoteOuter6, nil, len(quotedData()))),
	)
}

// Test_NAT64_DropsTheOptionsOfAQuotedIPv4Header verifies that the options of
// a quoted IPv4 header are not quoted: the translated quote goes straight
// from its IPv6 header into the datagram, whose length it declares without
// the options.
//
// The headers alone are quoted too, with an options header longer than the
// bytes that follow it in the quote among them.
func Test_NAT64_DropsTheOptionsOfAQuotedIPv4Header(t *testing.T) {
	for _, options := range []int{4, 20, 28, 32, 36, 40} {
		header := ipv4(layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4)
		header.Options = nopOptions(options)
		whole4 := serialize(t, header, udpHeader(), quotePayload(quotePayloadLen))
		whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, quotePayloadLen)

		for _, quoted := range []struct {
			name  string
			bytes int
		}{
			{name: "quoting the whole datagram", bytes: len(whole4)},
			{name: "quoting the headers alone", bytes: 20 + options + 8},
		} {
			t.Run(fmt.Sprintf("%d bytes of options %s", options, quoted.name), func(t *testing.T) {
				harness, _ := setupNAT64EmbeddedHarness(t)

				requireTranslated(t, harness,
					fromIPv4.timeExceededOverIPv4(t, whole4[:quoted.bytes]),
					fromIPv4.timeExceededOverIPv6(t, whole6[:quoted.bytes-options+20]),
				)
				require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
			})
		}
	}
}

// Test_NAT64_DropsTheExtensionHeadersOfAQuotedIPv6Packet verifies that the
// extension headers of a quoted IPv6 packet are not quoted: the translated
// quote goes straight from its IPv4 header into the datagram, whose length it
// declares without them, and the checksum of the datagram is carried over as
// it stands, absent or present.
func Test_NAT64_DropsTheExtensionHeadersOfAQuotedIPv6Packet(t *testing.T) {
	datagram := slices.Concat(udpWithoutChecksum(16),
		[]byte{0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f},
	)
	for _, tc := range []struct {
		name string
		kept int // bytes of the datagram the quote holds
	}{
		{name: "quoting the whole datagram", kept: len(datagram)},
		{name: "quoting the headers alone", kept: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			// A hop-by-hop options header declares the whole payload, the
			// datagram included.
			quoted := slices.Concat(putIPv6(nil, uint16(8+len(datagram)), layers.IPProtocolIPv6HopByHop, quoteOuter6, quoteHost6),
				putExtensionHeader(nil, layers.IPProtocolUDP), datagram[:tc.kept])
			header := ipv4(layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4)
			header.Length = uint16(20 + len(datagram))

			requireTranslated(t, harness, fromIPv6.timeExceededOverIPv6(t, quoted), fromIPv6.timeExceededOverIPv4(t, serializeAsSet(t, header, gopacket.Payload(datagram[:tc.kept]))))
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}

	t.Run("an echo behind the headers", func(t *testing.T) {
		harness, _ := setupNAT64EmbeddedHarness(t)
		quoted := serialize(t, append([]gopacket.SerializableLayer{
			ipv6(layers.IPProtocolIPv6HopByHop, quoteOuter6, quoteHost6),
			gopacket.Payload(putExtensionHeader(nil, layers.IPProtocolICMPv6)),
		}, append(echo6(layers.ICMPv6TypeEchoRequest, 0x1234, 1), quotedData())...)...)

		requireTranslated(t, harness,
			fromIPv6.timeExceededOverIPv6(t, quoted),
			fromIPv6.timeExceededOverIPv4(t, packet4(t, layers.IPProtocolICMPv4, nat64EmbeddedOuterIPv4, quoteHost4,
				echo4(layers.ICMPv4TypeEchoRequest, 0x1234, 1), quotedData(),
			)),
		)
		require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
	})
}

// Test_NAT64_FragmentationNeededWithoutAMTUReportsAPlateau verifies that a
// Fragmentation Needed error whose MTU a router left out becomes a Packet Too
// Big reporting the greatest plateau value of RFC 1191 below the total length
// of the quoted datagram, at least 1280, and nothing added to it, the MTU
// limits of the translator left unset.
func Test_NAT64_FragmentationNeededWithoutAMTUReportsAPlateau(t *testing.T) {
	for _, tc := range []struct {
		total uint32 // total length of the quoted datagram
		want  uint16 // path MTU reported
	}{
		{total: 1400, want: 1280},
		{total: 1492, want: 1280},
		{total: 1493, want: 1492},
		{total: 2002, want: 1492},
		{total: 2003, want: 2002},
		{total: 8167, want: 8166},
		{total: 32001, want: 32000},
		{total: 65535, want: 32000},
	} {
		t.Run(fmt.Sprintf("a %d-byte datagram", tc.total), func(t *testing.T) {
			harness := setupNAT64HarnessOfMTU(t, 0, 0)
			whole4 := quotedDontFragment4(t, int(tc.total)-28)
			whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, int(tc.total)-28)

			requireTranslated(t, harness,
				fromIPv4.fragmentationNeeded(t, 0, whole4[:28]),
				fromIPv4.packetTooBig(t, tc.want, whole6[:48]),
			)
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_FragmentationNeededMTUIsBoundedByTheConfiguredLimits verifies
// that the MTU a Fragmentation Needed error becomes, the one a router reports
// grown by the twenty bytes the IPv6 header is longer, or a plateau value, is
// capped by the MTU limits configured and never falls below 1280.
func Test_NAT64_FragmentationNeededMTUIsBoundedByTheConfiguredLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		onWire   uint16 // MTU the router reports, zero for none
		limit4   uint32 // IPv4 MTU limit, zero for unset
		limit6   uint32 // IPv6 MTU limit, zero for unset
		expected uint16 // path MTU reported
	}{
		{name: "no limits and a reported MTU of 1500", onWire: 1500, expected: 1520},
		{name: "an IPv6 limit of 1500 capping a reported MTU", onWire: 1500, limit6: 1500, expected: 1500},
		{name: "an IPv4 limit of 1400 capping a reported MTU", onWire: 1500, limit4: 1400, expected: 1420},
		{name: "limits of 1400 and 1500 capping a reported MTU", onWire: 1500, limit4: 1400, limit6: 1500, expected: 1420},
		{name: "no limits and no reported MTU", expected: 1492},
		{name: "an IPv6 limit of 1400 capping a plateau", limit6: 1400, expected: 1400},
		{name: "an IPv4 limit of 1300 capping a plateau", limit4: 1300, expected: 1320},
		{name: "a reported MTU too small for IPv6", onWire: 100, limit4: 1450, limit6: 1500, expected: 1280},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupNAT64HarnessOfMTU(t, tc.limit4, tc.limit6)
			whole4 := quotedDontFragment4(t, 1500-28)
			whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, 1500-28)

			requireTranslated(t, harness,
				fromIPv4.fragmentationNeeded(t, tc.onWire, whole4[:28]),
				fromIPv4.packetTooBig(t, tc.expected, whole6[:48]),
			)
		})
	}
}

// Test_NAT64_DropsFragmentationNeededQuotingLessThanAnIPv4Header verifies
// that a Fragmentation Needed error without an MTU, whose quoted header would
// give the MTU, is dropped and counted as malformed when the quote holds less
// than the header.
func Test_NAT64_DropsFragmentationNeededQuotingLessThanAnIPv4Header(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, quotePayloadLen)

	result := runNAT64Frame(t, harness, fromIPv4.fragmentationNeeded(t, 0, whole4[:10]))

	require.Empty(t, result.Output, "the error is not translated")
	require.Len(t, result.Drop, 1, "the error is dropped")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
}

// Test_NAT64_CutsALongQuotationToTheIPv6MTU verifies that an ICMPv4 error
// longer than the IPv6 MTU limit has its quotation cut to fit the frame into
// the limit, the quoted header still declaring the whole datagram and the
// checksum of the datagram standing.
func Test_NAT64_CutsALongQuotationToTheIPv6MTU(t *testing.T) {
	harness := setupNAT64HarnessOfMTU(t, 1450, 1280)
	whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 1300-28)
	whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, 1300-28)

	// 1280 bytes of frame less the link, IPv6 and ICMPv6 headers.
	requireTranslated(t, harness, fromIPv4.timeExceededOverIPv4(t, whole4), fromIPv4.timeExceededOverIPv6(t, whole6[:1280-14-40-8]))
	require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
}

// Test_NAT64_DropsAnErrorCutBelowItsQuotedHeader verifies that an ICMPv4
// error is dropped and counted as malformed when the IPv6 MTU limit leaves
// the frame less room than its translated quotation's header takes.
func Test_NAT64_DropsAnErrorCutBelowItsQuotedHeader(t *testing.T) {
	harness := setupNAT64HarnessOfMTU(t, 1450, 100)
	whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 16)

	result := runNAT64Frame(t, harness, fromIPv4.timeExceededOverIPv4(t, whole4))

	require.Empty(t, result.Output, "the error is not translated")
	require.Len(t, result.Drop, 1, "the error is dropped")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
}

// Test_NAT64_TranslatesASmallErrorWhateverTheMTU verifies that an ICMPv4
// error fitting the IPv6 MTU is translated whole, whatever the limit,
// including the largest ones and none.
func Test_NAT64_TranslatesASmallErrorWhateverTheMTU(t *testing.T) {
	for _, tc := range []struct {
		name string
		mtu  uint32
	}{
		{name: "an IPv6 MTU of 1280 bytes", mtu: 1280},
		{name: "an IPv6 MTU of 40000 bytes", mtu: 40000},
		{name: "an IPv6 MTU of 65535 bytes", mtu: 65535},
		{name: "an unset IPv6 MTU", mtu: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupNAT64HarnessOfMTU(t, 1450, tc.mtu)
			whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 0)
			whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, 0)

			requireTranslated(t, harness, fromIPv4.timeExceededOverIPv4(t, whole4), fromIPv4.timeExceededOverIPv6(t, whole6))
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_TranslatesPaddedShortQuote verifies that padding follows the
// translated UDP quotation intact and stays outside the ICMP checksum.
func Test_NAT64_TranslatesPaddedShortQuote(t *testing.T) {
	for _, direction := range bothDirections {
		t.Run(direction.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			trailing := []byte{0xde, 0xad, 0xbe, 0xef, 0xca, 0xfe, 0xba, 0xbe}

			var message, translated []byte
			var tailroom uint16
			if direction.error.fromIPv4 {
				whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 32)
				whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, 32)
				// The message grows by the twenty bytes the IPv6 header is
				// longer than the IPv4 one.
				message, translated, tailroom = direction.error.timeExceededOverIPv4(t, whole4[:28]), direction.error.timeExceededOverIPv6(t, whole6[:48]), 20
			} else {
				whole6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, 32)
				whole4 := quotedV4(t, layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4, 32)
				message, translated = direction.error.timeExceededOverIPv6(t, whole6[:48]), direction.error.timeExceededOverIPv4(t, whole4[:28])
			}

			input := slices.Concat(message, trailing)
			result := runNAT64WithTailroom(t, harness, tailroom, input)
			requireRawTranslated(t, input, result, slices.Concat(translated, trailing))
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_DropsShortUDPQuotation verifies that a quotation missing the
// last UDP header byte counts as malformed even with room to grow.
func Test_NAT64_DropsShortUDPQuotation(t *testing.T) {
	for _, direction := range bothDirections {
		t.Run(direction.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)

			var frame, translated, short []byte
			if direction.error.fromIPv4 {
				whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, quotePayloadLen)
				whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, quotePayloadLen)
				frame, translated = direction.error.timeExceededOverIPv4(t, whole4), direction.error.timeExceededOverIPv6(t, whole6)
				short = direction.error.timeExceededOverIPv4(t, whole4[:20+7])
			} else {
				whole6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, quotePayloadLen)
				whole4 := quotedV4(t, layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4, quotePayloadLen)
				frame, translated = direction.error.timeExceededOverIPv6(t, whole6), direction.error.timeExceededOverIPv4(t, whole4)
				short = direction.error.timeExceededOverIPv6(t, whole6[:40+7])
			}
			requireTranslated(t, harness, frame, translated)
			require.Zero(t, readNAT64MalformedPackets(t, harness))
			requireRawDroppedAsMalformed(t, harness, runNAT64WithTailroom(t, harness, 20, short))
		})
	}
}

// Test_NAT64_ShortTransportHeaders verifies that only a short Echo reaches
// translation and counts as malformed. Ingress already requires full TCP
// and UDP headers for the port hash.
func Test_NAT64_ShortTransportHeaders(t *testing.T) {
	for _, protocol := range []struct {
		name     string
		protocol layers.IPProtocol // over IPv4; the echo is the ICMPv6 one over IPv6
	}{
		{name: "a udp datagram", protocol: layers.IPProtocolUDP},
		{name: "a tcp segment", protocol: layers.IPProtocolTCP},
		{name: "an echo request", protocol: layers.IPProtocolICMPv4},
	} {
		for _, direction := range bothDirections {
			t.Run(protocol.name+" "+direction.name, func(t *testing.T) {
				harness, _ := setupNAT64EmbeddedHarness(t)
				overIPv6 := protocol.protocol
				if overIPv6 == layers.IPProtocolICMPv4 {
					overIPv6 = layers.IPProtocolICMPv6
				}

				var frame, translated []byte
				headerOffset, tailroom := 14+40, uint16(0)
				if direction.error.fromIPv4 {
					frame = datagram4(t, protocol.protocol, nat64EmbeddedOuterIPv4, quoteHost4, 0, append(quoteTransport(protocol.protocol), quotedData())...)
					translated = datagram6(t, overIPv6, quoteOuter6, quoteHost6, nil, append(quoteTransport(overIPv6), quotedData())...)
					headerOffset, tailroom = 14+20, 20
				} else {
					frame = datagram6(t, overIPv6, quoteHost6, quoteOuter6, nil, append(quoteTransport(overIPv6), quotedData())...)
					translated = datagram4(t, protocol.protocol, quoteHost4, nat64EmbeddedOuterIPv4, 0, append(quoteTransport(protocol.protocol), quotedData())...)
				}
				requireTranslated(t, harness, frame, translated)
				require.Zero(t, readNAT64MalformedPackets(t, harness))

				header := gopacket.Payload(frame[headerOffset : headerOffset+4])
				var short []byte
				if direction.error.fromIPv4 {
					short = frame4(t, protocol.protocol, nat64EmbeddedOuterIPv4, quoteHost4, header)
					if protocol.protocol == layers.IPProtocolICMPv4 {
						// Only the type and code remain to sum.
						binary.BigEndian.PutUint16(short[headerOffset+2:], ^binary.BigEndian.Uint16(header))
					}
				} else if overIPv6 == layers.IPProtocolICMPv6 {
					echo := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
					short = frame6(t, overIPv6, quoteHost6, quoteOuter6, echo)
				} else {
					short = frame6(t, overIPv6, quoteHost6, quoteOuter6, header)
				}
				if protocol.protocol == layers.IPProtocolICMPv4 {
					requireRawDroppedAsMalformed(t, harness, runNAT64WithTailroom(t, harness, tailroom, short))
					return
				}
				result, err := harness.Round(0, 0, short)
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.Nil(t, result)
				require.Zero(t, readNAT64MalformedPackets(t, harness))
			})
		}
	}
}

// Test_NAT64_DropsAQuoteHoldingLessThanSixtyFourBitsOfTCP verifies that an
// ICMP error quoting four bytes of a TCP header, less than the 64 bits of the
// datagram an error carries, is dropped and counted as malformed: too little
// of the header is there to carry over.
func Test_NAT64_DropsAQuoteHoldingLessThanSixtyFourBitsOfTCP(t *testing.T) {
	for _, direction := range bothDirections {
		t.Run(direction.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			// The quote travels the other way than the error does.
			var frame []byte
			if direction.error.fromIPv4 {
				quote := quotedV4(t, layers.IPProtocolTCP, quoteHost4, nat64EmbeddedOuterIPv4, quotePayloadLen)
				frame = direction.error.timeExceededOverIPv4(t, quote[:20+4])
			} else {
				quote := quotedV6(t, layers.IPProtocolTCP, quoteOuter6, quoteHost6, nil, quotePayloadLen)
				frame = direction.error.timeExceededOverIPv6(t, quote[:40+4])
			}

			result := runNAT64Frame(t, harness, frame)
			require.Empty(t, result.Output, "the error is not translated")
			require.Len(t, result.Drop, 1, "the error is dropped")
			require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_GrowsAQuotationOnlyWithinTheRoomBehindIt verifies that an ICMPv4
// error takes the room its quotation grows by behind its first segment: with
// the room, the growth lands inside the buffer, with less than the growth it
// is dropped and counted as malformed, and with a cut it needs less.
//
// Each error runs in a buffer that ends where the room does, so a byte
// written past the room is outside the allocation.
func Test_NAT64_GrowsAQuotationOnlyWithinTheRoomBehindIt(t *testing.T) {
	whole4 := quotedV4(t, layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4, 100)
	whole6 := quotedV6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, 100)

	for _, tc := range []struct {
		name       string
		quoted     int    // bytes quoted of the datagram, its header included
		limit6     uint32 // IPv6 MTU limit, zero for unset
		tailroom   uint16 // bytes the buffer leaves behind the frame
		cut        int    // bytes the limit takes off the quotation
		translated bool
	}{
		{name: "room for the twenty bytes the quotation grows", quoted: 20 + 8 + 38, tailroom: 20, translated: true},
		{name: "ten bytes of room", quoted: 20 + 8 + 38, tailroom: 10},
		{name: "room for the growth less a cut of five", quoted: 20 + 8 + 23, limit6: 128, tailroom: 15, cut: 5, translated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupNAT64HarnessOfMTU(t, 1450, tc.limit6)
			result := runNAT64WithTailroom(t, harness, tc.tailroom, fromIPv4.timeExceededOverIPv4(t, whole4[:tc.quoted]))

			if !tc.translated {
				requireRawDroppedAsMalformed(t, harness, result)
				return
			}
			requireRawTranslated(t, fromIPv4.timeExceededOverIPv4(t, whole4[:tc.quoted]), result, fromIPv4.timeExceededOverIPv6(t, whole6[:tc.quoted+20-tc.cut]))
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_TranslatesFragmentsCarryingTheDatagramChecksum verifies that the
// transport checksum of a first fragment, which the sender took over the
// whole datagram whose start the fragment holds, comes out of the translation
// as it went in: carried from the old pseudo-header to the new one, never
// summed over the fragment, as a packet or quoted in an ICMP error, for UDP
// and TCP alike.
func Test_NAT64_TranslatesFragmentsCarryingTheDatagramChecksum(t *testing.T) {
	for _, protocol := range []struct {
		name     string
		protocol layers.IPProtocol
	}{
		{name: "a udp", protocol: layers.IPProtocolUDP},
		{name: "a tcp", protocol: layers.IPProtocolTCP},
	} {
		for _, carried := range []struct {
			name    string
			inError bool
		}{
			{name: "first fragment as a packet"},
			{name: "first fragment quoted in an icmp error", inError: true},
		} {
			for _, direction := range bothDirections {
				t.Run(protocol.name+" "+carried.name+" "+direction.name, func(t *testing.T) {
					harness, _ := setupNAT64EmbeddedHarness(t)
					// The first fragment holds the transport header and
					// 32 or 44 bytes of the datagram, a multiple of
					// eight bytes behind the header, as fragments
					// other than the last carry.
					fragmentBytes := 20 + 44
					if protocol.protocol == layers.IPProtocolUDP {
						fragmentBytes = 8 + 32
					}
					firstFragment := &layers.IPv6Fragment{
						NextHeader:     protocol.protocol,
						MoreFragments:  true,
						Identification: fragmentIdentification,
					}

					// A fragment travels from the IPv4 host to the first mapping, or
					// back; the error quoting it travels the other way.
					source4, destination4 := quoteHost4, nat64EmbeddedOuterIPv4
					source6, destination6 := quoteHost6, quoteOuter6
					if direction.error.fromIPv4 != carried.inError {
						source4, destination4, source6, destination6 = destination4, source4, destination6, source6
					}
					whole4 := quotedV4(t, protocol.protocol, source4, destination4, quotePayloadLen)
					whole6 := quotedV6(t, protocol.protocol, source6, destination6, nil, quotePayloadLen)
					header := ipv4(protocol.protocol, source4, destination4)
					header.Id, header.Flags = fragmentIdentification, layers.IPv4MoreFragments
					// Each side holds the start of the datagram as its
					// sender wrote it, checksums included.
					from4 := serialize(t, header, gopacket.Payload(whole4[20:20+fragmentBytes]))
					from6 := serialize(t, ipv6(layers.IPProtocolIPv6Fragment, source6, destination6), firstFragment,
						gopacket.Payload(whole6[40:40+fragmentBytes]),
					)

					if carried.inError {
						from4, from6 = direction.error.timeExceededOverIPv4(t, from4), direction.error.timeExceededOverIPv6(t, from6)
					} else {
						from4 = ethernetFrame(t, layers.EthernetTypeIPv4, from4)
						from6 = ethernetFrame(t, layers.EthernetTypeIPv6, from6)
					}

					if direction.error.fromIPv4 {
						requireTranslated(t, harness, from4, from6)
					} else {
						requireTranslated(t, harness, from6, from4)
					}
					require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
				})
			}
		}
	}
}

// Test_NAT64_DropsAFirstFragmentOfAUDPDatagramWithoutAChecksum verifies that
// a first fragment of a UDP datagram whose sender left the checksum out is
// dropped and counted as malformed, from either family: the translator holds
// the datagram's start alone and cannot give it a checksum.
func Test_NAT64_DropsAFirstFragmentOfAUDPDatagramWithoutAChecksum(t *testing.T) {
	for _, direction := range bothDirections {
		t.Run(direction.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			payload := gopacket.Payload(bytes.Repeat([]byte{0x42}, 16))
			withoutChecksum := slices.Concat(udpWithoutChecksum(16), payload)
			firstFragment := &layers.IPv6Fragment{
				NextHeader:     layers.IPProtocolUDP,
				MoreFragments:  true,
				Identification: fragmentIdentification,
			}

			var frame []byte
			if direction.error.fromIPv4 {
				header := ipv4(layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4)
				header.Flags = layers.IPv4MoreFragments
				frame = ethernetFrame(t, layers.EthernetTypeIPv4, serialize(t, header, gopacket.Payload(withoutChecksum)))
			} else {
				frame = datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, firstFragment, gopacket.Payload(withoutChecksum))
			}

			requireRawDroppedAsMalformed(t, harness, runNAT64WithTailroom(t, harness, 0, frame))
		})
	}
}

// Test_NAT64_TranslatesAWholeDatagramBehindAFragmentHeader verifies that a
// whole datagram arriving behind a Fragment Header, offset zero and no more
// fragments, is translated into a plain IPv4 datagram of the low-order half of
// the identification, its checksum carried over when it has one and computed
// when the sender left it out.
func Test_NAT64_TranslatesAWholeDatagramBehindAFragmentHeader(t *testing.T) {
	for _, tc := range []struct {
		name            string
		protocol        layers.IPProtocol
		withoutChecksum bool
	}{
		{name: "a udp datagram", protocol: layers.IPProtocolUDP},
		{name: "a udp datagram without a checksum", protocol: layers.IPProtocolUDP, withoutChecksum: true},
		{name: "a tcp segment", protocol: layers.IPProtocolTCP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			payload := gopacket.Payload(bytes.Repeat([]byte{0x42}, 16))
			wholeFragment := &layers.IPv6Fragment{
				NextHeader:     tc.protocol,
				Identification: fragmentIdentification,
			}

			input := datagram6(t, tc.protocol, quoteHost6, quoteOuter6, wholeFragment,
				append(quoteTransport(tc.protocol), payload)...,
			)
			if tc.withoutChecksum {
				input = datagram6(t, tc.protocol, quoteHost6, quoteOuter6, wholeFragment,
					gopacket.Payload(slices.Concat(udpWithoutChecksum(16), payload)),
				)
			}

			requireTranslated(t, harness, input,
				datagram4(t, tc.protocol, quoteHost4, nat64EmbeddedOuterIPv4, fragmentIdentification,
					append(quoteTransport(tc.protocol), payload)...,
				),
			)
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_TranslatesFinalFragments verifies that the final bytes of a
// datagram keep their offset, identification and contents in either family.
func Test_NAT64_TranslatesFinalFragments(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	fragment4 := func(source, destination [4]byte, payload gopacket.Payload) []byte {
		header := ipv4(layers.IPProtocolUDP, source, destination)
		header.Id, header.FragOffset = fragmentIdentification, 185
		return ethernetFrame(t, layers.EthernetTypeIPv4, serialize(t, header, payload))
	}
	fragment6 := &layers.IPv6Fragment{NextHeader: layers.IPProtocolUDP, FragmentOffset: 185, Identification: fragmentIdentification}
	for size := 1; size <= 8; size++ {
		payload := gopacket.Payload("abcdefgh")[:size]
		requireTranslated(t, harness,
			fragment4(nat64EmbeddedOuterIPv4, quoteHost4, payload),
			datagram6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, fragment6, payload))
		requireTranslated(t, harness,
			datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, fragment6, payload),
			fragment4(quoteHost4, nat64EmbeddedOuterIPv4, payload))
	}
}

// Test_NAT64_DropsTheOptionsOfAnIPv4Packet verifies that the options of an
// IPv4 packet are dropped and left out of the IPv6 payload length: the
// translation is the datagram without them.
func Test_NAT64_DropsTheOptionsOfAnIPv4Packet(t *testing.T) {
	upper := []gopacket.SerializableLayer{udpHeader(), gopacket.Payload(translationPayload)}
	for _, options := range []int{4, 20, 28, 32, 36, 40} {
		t.Run(fmt.Sprintf("%d bytes of options", options), func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			header := ipv4(layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4)
			header.Options = nopOptions(options)

			requireTranslated(t, harness,
				ethernetFrame(t, layers.EthernetTypeIPv4, serialize(t, append([]gopacket.SerializableLayer{header}, upper...)...)),
				datagram6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, upper...),
			)
		})
	}
}

// protocolRules returns the rules of an ACL module allowing the packets of
// the protocol from anywhere to anywhere, and no other.
func protocolRules(protocol uint8) []aclshm.ACLRule {
	allow := aclshm.ACLRule{
		Kind:        aclshm.RuleKindL4,
		VlanRanges:  filter.VlanRanges{{To: 4095}},
		Actions:     []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Src4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:       []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:       []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:       []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(protocol, filter.AnySubtype())},
		Fragment:    filter.FragmentAny,
	}
	allow.SrcPortRanges = filter.PortRanges{{From: 0, To: 65535}}
	allow.DstPortRanges = filter.PortRanges{{From: 0, To: 65535}}
	return append([]aclshm.ACLRule{allow}, aclshm.ACLRule{
		Kind:          aclshm.RuleKindL4,
		VlanRanges:    filter.VlanRanges{{To: 4095}},
		Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionDeny}},
		Src4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:         []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Src6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:         []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges:   filter.ProtoRanges{{From: 0, To: 0xffff}},
		SrcPortRanges: filter.PortRanges{{From: 0, To: 65535}},
		DstPortRanges: filter.PortRanges{{From: 0, To: 65535}},
	})
}

// setupNAT64ACLHarness returns a harness of the embedded mappings whose
// pipeline runs an ACL module of the rules between the translator and the
// forward sink.
func setupNAT64ACLHarness(t *testing.T, rules []aclshm.ACLRule) *nativetest.Dataplane {
	t.Helper()
	harness, agent := newNAT64Harness(t, "acl")
	mustUpdateConfig(t, nat64.NewNAT64Service(newNAT64Backend(t, harness, agent)), "nat64-test", nat64EmbeddedConfig(t))

	backend := acl.NewBackend(agent, cpconfig.WithDelivery(harness.Deliver))
	handle, err := backend.NewModule("acl-test", rules, "", "")
	require.NoError(t, err)
	harness.RetainConfig(handle.Free)
	require.NoError(t, backend.UpdateModule(handle))
	wireNAT64Pipeline(t, harness, agent, "nat64-test", cpconfig.ChainModuleConfig{Type: "acl", Name: "acl-test"})
	return harness
}

// Test_NAT64_TypesATranslatedPacketByTheProtocolItCarries verifies that a
// translated packet is typed by the protocol it carries: the stage after the
// translator matches an echo against the ICMP of the family it was translated
// into, not the one it came from, and a TCP segment and a UDP datagram against
// their protocol.
func Test_NAT64_TypesATranslatedPacketByTheProtocolItCarries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol layers.IPProtocol // as the packet arrives; the echo is ICMPv6 from IPv6
		fromIPv4 bool
		// misread is the protocol the packet would be typed as if the
		// translator left it as it was parsed, zero when it is the same.
		misread uint8
	}{
		{name: "an echo request from ipv6", protocol: layers.IPProtocolICMPv4, misread: uint8(layers.IPProtocolICMPv6)},
		{name: "an echo request from ipv4", protocol: layers.IPProtocolICMPv4, fromIPv4: true, misread: uint8(layers.IPProtocolICMPv4)},
		{name: "a udp datagram from ipv6", protocol: layers.IPProtocolUDP},
		{name: "a udp datagram from ipv4", protocol: layers.IPProtocolUDP, fromIPv4: true},
		{name: "a tcp segment from ipv6", protocol: layers.IPProtocolTCP},
		{name: "a tcp segment from ipv4", protocol: layers.IPProtocolTCP, fromIPv4: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overIPv6 := tc.protocol
			if overIPv6 == layers.IPProtocolICMPv4 {
				overIPv6 = layers.IPProtocolICMPv6
			}

			var frame, translated []byte
			var carried uint8
			if tc.fromIPv4 {
				frame = datagram4(t, tc.protocol, nat64EmbeddedOuterIPv4, quoteHost4, 0, append(quoteTransport(tc.protocol), quotedData())...)
				translated = datagram6(t, overIPv6, quoteOuter6, quoteHost6, nil, append(quoteTransport(overIPv6), quotedData())...)
				carried = uint8(overIPv6)
			} else {
				frame = datagram6(t, overIPv6, quoteHost6, quoteOuter6, nil, append(quoteTransport(overIPv6), quotedData())...)
				translated = datagram4(t, tc.protocol, quoteHost4, nat64EmbeddedOuterIPv4, 0, append(quoteTransport(tc.protocol), quotedData())...)
				carried = uint8(tc.protocol)
			}

			requireTranslated(t, setupNAT64ACLHarness(t, protocolRules(carried)), frame, translated)
			if tc.misread != 0 {
				requireDropped(t, setupNAT64ACLHarness(t, protocolRules(tc.misread)), frame)
			}
		})
	}
}
