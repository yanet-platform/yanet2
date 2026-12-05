package nat64_test

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane"
)

// The size an IPv6 packet of the minimum MTU translates to, above which an
// IPv4 translation carries the Don't Fragment flag.
const dontFragmentAbove = 1260

// Test_NAT64_SetsDontFragmentAbove1260Bytes verifies that an unfragmented
// packet translated to IPv4 carries the Don't Fragment flag above 1260 bytes,
// the size an IPv6 packet of the minimum MTU translates to, and not at that
// size and below: above it a router that cannot forward the packet has the
// sender learn the path MTU instead of fragmenting it (RFC 7915 5.1).
func Test_NAT64_SetsDontFragmentAbove1260Bytes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		length       int // length of the translated IPv4 packet
		dontFragment bool
	}{
		{name: "a 68-byte packet", length: 68},
		{name: "a 1260-byte packet", length: dontFragmentAbove},
		{name: "a 1261-byte packet", length: dontFragmentAbove + 1, dontFragment: true},
		{name: "a 1500-byte packet", length: 1500, dontFragment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			upper := []gopacket.SerializableLayer{udpHeader(), quotePayload(tc.length - 20 - 8)}
			header := ipv4(layers.IPProtocolUDP, quoteHost4, nat64EmbeddedOuterIPv4)
			if tc.dontFragment {
				header.Flags = layers.IPv4DontFragment
			}

			requireTranslated(t, harness,
				datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, upper...),
				ethernetFrame(t, layers.EthernetTypeIPv4, serialize(t, append([]gopacket.SerializableLayer{header}, upper...)...)),
			)
		})
	}
}

// Test_NAT64_SetsDontFragmentOfAQuotedDatagramByItsDeclaredLength verifies
// that the header an ICMP error quotes carries the Don't Fragment flag by the
// length of the datagram it declares, as the datagram translated whole would.
func Test_NAT64_SetsDontFragmentOfAQuotedDatagramByItsDeclaredLength(t *testing.T) {
	for _, tc := range []struct {
		name         string
		length       int // length the quoted datagram declares
		dontFragment bool
	}{
		{name: "a 1260-byte datagram", length: dontFragmentAbove},
		{name: "a 1261-byte datagram", length: dontFragmentAbove + 1, dontFragment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			whole6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, tc.length-28)
			whole4 := quotedV4(t, layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4, tc.length-28)
			// The quote holds the datagram's headers, declaring its whole
			// length; the flag is the top bit of the field behind the
			// identification, and the checksum of the header follows it.
			quoted := slices.Clone(whole4[:28])
			if tc.dontFragment {
				quoted[6] |= 0x40
			}
			binary.BigEndian.PutUint16(quoted[10:], ipv4HeaderChecksum(quoted[:20]))

			requireTranslated(t, harness,
				fromIPv6.timeExceededOverIPv6(t, whole6[:48]),
				fromIPv6.timeExceededOverIPv4(t, quoted),
			)
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// Test_NAT64_NumbersTheIdentificationsOfQuotedDatagrams verifies that the
// header an ICMP error quotes takes an identification of its own from the
// counter, as the datagram translated whole would.
func Test_NAT64_NumbersTheIdentificationsOfQuotedDatagrams(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	const errors = 100
	whole6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, 100)
	input := fromIPv6.timeExceededOverIPv6(t, whole6[:48])

	frames := make([][]byte, errors)
	for idx := range frames {
		frames[idx] = input
	}

	result, err := harness.HandleFramesOnDevice(0, 0, frames...)
	require.NoError(t, err)
	require.Len(t, result.Output, errors, "the errors are put out")

	// The quoted header lies behind the error's IPv4 and ICMP headers.
	identifications := map[uint16]int{}
	for _, output := range result.Output {
		identifications[binary.BigEndian.Uint16(output[14+20+8+4:])]++
	}
	require.Len(t, identifications, errors, "distinct identifications of the quoted headers")
}

// translatedIdentifications returns the identifications of the IPv4 headers
// the worker puts out for the frames, in order.
func translatedIdentifications(t *testing.T, harness *dataplaneut.Harness, worker int, frames [][]byte) []uint16 {
	t.Helper()
	result, err := harness.HandleFramesOnDevice(worker, 0, frames...)
	require.NoError(t, err)
	require.Len(t, result.Output, len(frames), "the packets are put out")

	identifications := make([]uint16, 0, len(frames))
	for _, output := range result.Output {
		identifications = append(identifications, binary.BigEndian.Uint16(output[14+4:]))
	}
	return identifications
}

// Test_NAT64_NumbersTheIdentificationsWithinAContext verifies that one
// execution context never hands the same identification out twice while the
// sequence has not wrapped, an error's two with a datagram's one alike.
//
// Datagrams and errors alternated drain a block of identifications at
// uneven steps, so an error comes to start on every count of them left,
// one included: the context must then refill before translating, and not
// let the quote of the error take an identification of the next block
// while the block before still holds one.
func Test_NAT64_NumbersTheIdentificationsWithinAContext(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	datagram := datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, udpHeader(), gopacket.Payload(translationPayload))
	whole6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, 100)
	error := fromIPv6.timeExceededOverIPv6(t, whole6[:48])
	// Enough of each to cross several blocks of identifications.
	const count = 100

	frames := make([][]byte, 2*count)
	for idx := range count {
		frames[2*idx] = datagram
		frames[2*idx+1] = error
	}
	result, err := harness.HandleFramesOnDevice(0, 0, frames...)
	require.NoError(t, err)
	require.Len(t, result.Output, 2*count, "the packets are put out")

	seen := map[uint16]int{}
	for _, output := range result.Output {
		seen[binary.BigEndian.Uint16(output[14+4:])]++
		// An error quotes a datagram behind the error's IPv4 and ICMP
		// headers.
		if output[14+9] == uint8(layers.IPProtocolICMPv4) {
			seen[binary.BigEndian.Uint16(output[14+20+8+4:])]++
		}
	}
	for identification, times := range seen {
		require.Equal(t, 1, times, "the identification %d is handed out once", identification)
	}
}

// Test_NAT64_NumbersTheIdentificationsThroughTheWrap verifies that a
// context coming to the last block of the sequence hands out every
// identification of it: the block ends where the sixteen bits wrap, and the
// ones before the wrap are as good as any other.
//
// A datagram takes one identification and a context starts a block at a
// time, so as many datagrams as the field holds come out with every
// identification once, whatever the sequence stood at when the context
// started.
func Test_NAT64_NumbersTheIdentificationsThroughTheWrap(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	input := datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, udpHeader(), gopacket.Payload(translationPayload))
	const identifications = 1 << 16
	const batch = 512

	seen := map[uint16]int{}
	for sent := 0; sent < identifications; sent += batch {
		frames := make([][]byte, batch)
		for idx := range frames {
			frames[idx] = input
		}
		for _, identification := range translatedIdentifications(t, harness, 0, frames) {
			seen[identification]++
		}
	}
	require.Len(t, seen, identifications, "every identification once")
}

// Test_NAT64_SetsDontFragmentOfAnErrorByItsTranslatedSize verifies that an
// error quoting a packet behind extension headers carries the Don't
// Fragment flag by the size it comes out with, not by the size it arrives
// with: the translation drops the extension headers from the quote and
// shortens the error.
func Test_NAT64_SetsDontFragmentOfAnErrorByItsTranslatedSize(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	// Over the 1260 bytes as the error arrives and under them as it comes
	// out: the error and its quote each lose the twenty bytes an IPv4
	// header is shorter, and the quote its hop-by-hop options as well.
	const hopByHop = 8
	const arrived = dontFragmentAbove + 20 + hopByHop - 3
	const payload = arrived - 40 - 8 - 40 - hopByHop - 8
	quote6 := slices.Concat(
		putIPv6(nil, uint16(hopByHop+8+payload), layers.IPProtocolIPv6HopByHop, quoteOuter6, quoteHost6),
		putExtensionHeader(nil, layers.IPProtocolUDP),
		udpWithoutChecksum(payload),
		make([]byte, payload),
	)
	input := slices.Concat(
		putEther(nil),
		putIPv6(nil, uint16(8+len(quote6)), layers.IPProtocolICMPv6, quoteHost6, quoteOuter6),
		putICMPv6Header(nil, layers.ICMPv6TypeTimeExceeded, layers.ICMPv6CodeHopLimitExceeded),
		quote6,
	)
	// The quote without its extension header, under an IPv4 header.
	header := ipv4(layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4)
	header.Length = uint16(20 + 8 + payload)
	quote4 := serializeAsSet(t, header, gopacket.Payload(slices.Concat(udpWithoutChecksum(payload), make([]byte, payload))))
	want := fromIPv6.timeExceededOverIPv4(t, quote4)
	require.Len(t, want, 14+arrived-20-20-hopByHop)

	requireTranslated(t, harness, input, want)
}

// Test_NAT64_NumbersTheIdentificationsAcrossWorkers verifies that two
// workers translating datagrams of one flow give them identifications of
// their own: a router may receive fragments of both, and take them for one
// datagram's where the workers count from zero apart.
func Test_NAT64_NumbersTheIdentificationsAcrossWorkers(t *testing.T) {
	harness, agent := newNAT64HarnessWithWorkers(t, 2)
	mustUpdateConfig(t, nat64.NewNAT64Service(newNAT64Backend(t, harness, agent)), "nat64-test", nat64EmbeddedConfig(t))
	wireNAT64Pipeline(t, harness, agent, "nat64-test")
	input := datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, udpHeader(), gopacket.Payload(translationPayload))
	const perWorker = 100

	frames := make([][]byte, perWorker)
	for idx := range frames {
		frames[idx] = input
	}
	seen := map[uint16]bool{}
	for worker := range 2 {
		for _, identification := range translatedIdentifications(t, harness, worker, frames) {
			require.False(t, seen[identification], "worker %d repeats the identification %d of another worker", worker, identification)
			seen[identification] = true
		}
	}
}

// Test_NAT64_NumbersTheIdentificationsAcrossConfigurations verifies that a
// new configuration generation gives its translations identifications of
// their own too, and does not start over at the ones the generation before
// gave: a router may still hold fragments of those.
func Test_NAT64_NumbersTheIdentificationsAcrossConfigurations(t *testing.T) {
	harness, service := setupNAT64EmbeddedHarness(t)
	input := datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, udpHeader(), gopacket.Payload(translationPayload))
	const perGeneration = 100

	frames := make([][]byte, perGeneration)
	for idx := range frames {
		frames[idx] = input
	}
	seen := map[uint16]bool{}
	for generation := range 2 {
		mustUpdateConfig(t, service, "nat64-test", nat64EmbeddedConfig(t))
		for _, identification := range translatedIdentifications(t, harness, 0, frames) {
			require.False(t, seen[identification], "generation %d repeats the identification %d of the generation before", generation, identification)
			seen[identification] = true
		}
	}
}

// Test_NAT64_NumbersTheIdentificationsOfUnfragmentedTranslations verifies
// that unfragmented packets translated to IPv4 carry identifications of their
// own: an IPv4 router fragmenting two of them must not take their fragments
// for one datagram's, as the identification zero for every packet let it.
func Test_NAT64_NumbersTheIdentificationsOfUnfragmentedTranslations(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	const packets = 1000
	input := datagram6(t, layers.IPProtocolUDP, quoteHost6, quoteOuter6, nil, udpHeader(), gopacket.Payload(translationPayload))

	frames := make([][]byte, packets)
	for idx := range frames {
		frames[idx] = input
	}

	result, err := harness.HandleFramesOnDevice(0, 0, frames...)
	require.NoError(t, err)
	require.Len(t, result.Output, packets, "the packets are put out")

	identifications := map[uint16]int{}
	for _, output := range result.Output {
		identifications[binary.BigEndian.Uint16(output[14+4:])]++
	}
	require.Len(t, identifications, packets, "distinct identifications")
}
