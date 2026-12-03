//go:build ignore

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// checkMode set by -check makes writePCAP compare the freshly serialized
// bytes against the committed file read-only instead of writing: the check
// never opens a target for writing, so a failure cannot corrupt or restore
// a fixture.
var checkMode bool

// checkReport accumulates the -check findings; every list is sorted before
// printing because the frame maps iterate in a random order.
var checkReport struct {
	Produced   map[string]bool
	Mismatch   []string
	Missing    []string
	Extra      []string
	ReadErrors []string
}

func main() {
	flag.BoolVar(&checkMode, "check", false, "compare the generator output against the committed fixtures read-only, change nothing, exit non-zero on any mismatch, missing or extra fixture")
	flag.Parse()
	checkReport.Produced = map[string]bool{}
	input := routedPacket(framework.SrcMAC, framework.DstMAC, 64)
	expected := routedPacket(framework.DstMAC, framework.SrcMAC, 63)
	writePCAP("lab/scenarios/forward-route/input.pcap", input)
	writePCAP("lab/scenarios/forward-route/expected.pcap", expected)

	decapInput, decapExpected := decapPackets()
	writePCAP("lab/scenarios/decap/input.pcap", decapInput)
	writePCAP("lab/scenarios/decap/expected.pcap", decapExpected)

	nat64Input, nat64Expected := nat64Packets()
	writePCAP("lab/scenarios/nat64/input.pcap", nat64Input)
	writePCAP("lab/scenarios/nat64/expected.pcap", nat64Expected)

	a7Mismatch, a7Match, a7Expected := unrdupA7Packets()
	writePCAP("lab/scenarios/unrdup-a7/mismatch.pcap", a7Mismatch)
	writePCAP("lab/scenarios/unrdup-a7/matching.pcap", a7Match)
	writePCAP("lab/scenarios/unrdup-a7/expected-peer-egress.pcap", a7Expected)
	// The samepath scenario reuses the deterministic A7 carriers; write
	// them from here too so a fixture change can never leave the copies
	// stale.
	writePCAP("lab/scenarios/unrdup-a7-samepath/mismatch.pcap", a7Mismatch)
	writePCAP("lab/scenarios/unrdup-a7-samepath/matching.pcap", a7Match)

	samepathPlain, samepathLSRR := samepathPackets()
	// forward routes the egress copy one hop, so the expected frame is
	// the echo with the TTL decremented, the IPv4 checksum resealed, and
	// the Ethernet addresses swapped for the reverse hop.
	expectedPlain := routedEgress(samepathPlain)
	writePCAP("lab/scenarios/unrdup-a7-samepath/plain-echo.pcap", samepathPlain)
	writePCAP("lab/scenarios/unrdup-a7-samepath/expected-plain-echo.pcap", expectedPlain)
	writePCAP("lab/scenarios/unrdup-a7-samepath/lsrr-echo.pcap", samepathLSRR)

	optionFrames := l3bOptionVectorPackets()
	for name := range optionFrames {
		if _, ok := l3bOptionVectorDrops[name]; !ok {
			log.Fatalf("the %s vector has no verdict in l3bOptionVectorDrops", name)
		}
	}
	for name := range l3bOptionVectorDrops {
		if _, ok := optionFrames[name]; !ok {
			log.Fatalf(
				"l3bOptionVectorDrops names the %s vector, which the generator does not build",
				name,
			)
		}
	}
	for name, frame := range optionFrames {
		writePCAP("lab/scenarios/l3b-options/"+name+".pcap", frame)
		if v := l3bOptionVectorDrops[name]; !v {
			writePCAP(
				"lab/scenarios/l3b-options/expected-"+name+".pcap",
				routedEgress(frame),
			)
		}
	}

	for name, frame := range f22PolicyProbes() {
		writePCAP("lab/scenarios/l3b-policy-f22/"+name+".pcap", frame)
	}
	for name, frame := range f22PolicyExpectedEgress() {
		writePCAP("lab/scenarios/l3b-policy-f22/expected-"+name+".pcap", frame)
	}
	finishCheck()
}

// etherHeaderTTL and etherHeaderChecksum sit in the IPv4 header of an
// Ethernet frame with no VLAN tags.
const (
	etherHeaderTTL      = 14 + 8
	etherHeaderChecksum = 14 + 10
)

// resealIPv4 recomputes the IPv4 header checksum in place after a fixture
// edit, so the expected frame stays wire-valid. The checksum covers the
// whole header, options included, sized by the IHL field.
func resealIPv4(frame []byte) {
	headerLen := int(frame[14]&0x0f) * 4
	frame[etherHeaderChecksum] = 0
	frame[etherHeaderChecksum+1] = 0
	sum := uint32(0)
	for idx := 14; idx < 14+headerLen; idx += 2 {
		sum += uint32(frame[idx])<<8 | uint32(frame[idx+1])
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	checksum := ^uint16(sum)
	frame[etherHeaderChecksum] = byte(checksum >> 8)
	frame[etherHeaderChecksum+1] = byte(checksum)
}

// routedEgress renders the frame a one-hop forward route emits: TTL
// decremented, IPv4 checksum resealed, Ethernet addresses swapped.
func routedEgress(frame []byte) []byte {
	egress := append([]byte(nil), frame...)
	egress[0], egress[6] = egress[6], egress[0]
	for idx := 1; idx < 6; idx++ {
		egress[idx], egress[6+idx] = egress[6+idx], egress[idx]
	}
	egress[etherHeaderTTL]--
	resealIPv4(egress)
	return egress
}

// l3bOptionVectorDrops names the option vectors the admission contract
// drops before dispatch (true) versus the non-drop controls (false).
var l3bOptionVectorDrops = map[string]bool{
	"lsrr-len11-ptr4":       true,
	"lsrr-len11-ptr8":       true,
	"ssrr-len11-ptr4":       true,
	"ssrr-len11-ptr8":       true,
	"pointer-3":             true,
	"misaligned-ptr5-len11": true,
	"short-len4-ptr5":       true,
	"option-len-overhang":   true,
	"exhausted-ptr12":       false,
	"record-route":          false,
	"timestamp":             false,
	"plain-echo":            false,
	// Record Route and Internet Timestamp keep their handling unchanged
	// (the contract leaves them non-drop controls), so only the general
	// option framing applies to them: the length octet counts the type
	// and the length octets, so the minimum admitted length is two. A
	// length below two, or one that leaves the option area, is malformed
	// for every option type.
	"record-route-len3":          false,
	"record-route-len11":         false,
	"record-route-len39":         false,
	"record-route-len2":          false,
	"record-route-len10":         false,
	"record-route-ptr3":          false,
	"record-route-len1":          true,
	"record-route-overhang":      true,
	"record-route-trailing-byte": true,
	"timestamp-len8":             false,
	"timestamp-len12":            false,
	"timestamp-len3":             false,
	"timestamp-len2":             false,
	"timestamp-len40":            false,
	"timestamp-ptr4":             false,
	"timestamp-len1":             true,
	"timestamp-overhang":         true,
	"timestamp-trailing-byte":    true,
}

// l3bOptionVectorPackets builds the IPv4 source-route acceptance vectors
// against the agreed lab route (l3b -> forward): echo requests to the
// service VIP carrying each LSRR/SSRR variant, the malformed pointer and
// length cases, the exhausted-route/Record Route/Timestamp non-drop
// controls, and the plain positive control without an option.
func l3bOptionVectorPackets() map[string][]byte {
	frames := map[string][]byte{}
	echo := func(options []layers.IPv4Option) []byte {
		return optionEcho(options)
	}
	eol := layers.IPv4Option{OptionType: 0, OptionLength: 1}
	sourceRoute := func(kind byte, pointer byte) layers.IPv4Option {
		return layers.IPv4Option{
			OptionType: kind, OptionLength: 11,
			OptionData: append([]byte{pointer}, 1, 2, 3, 4, 5, 6, 7, 8),
		}
	}
	frames["lsrr-len11-ptr4"] = echo([]layers.IPv4Option{sourceRoute(131, 4), eol})
	frames["lsrr-len11-ptr8"] = echo([]layers.IPv4Option{sourceRoute(131, 8), eol})
	frames["ssrr-len11-ptr4"] = echo([]layers.IPv4Option{sourceRoute(137, 4), eol})
	frames["ssrr-len11-ptr8"] = echo([]layers.IPv4Option{sourceRoute(137, 8), eol})
	frames["pointer-3"] = echo([]layers.IPv4Option{sourceRoute(131, 3), eol})
	frames["misaligned-ptr5-len11"] = echo([]layers.IPv4Option{sourceRoute(131, 5), eol})
	frames["short-len4-ptr5"] = echo([]layers.IPv4Option{
		{OptionType: 131, OptionLength: 4, OptionData: []byte{5, 0}},
		{OptionType: 1, OptionLength: 1},
		{OptionType: 1, OptionLength: 1},
		{OptionType: 1, OptionLength: 1},
		eol,
	})
	frames["option-len-overhang"] = optionAreaEcho(
		[]byte{131, 20, 4, 1, 2, 3, 4, 0, 0, 0, 0, 0},
	)
	frames["exhausted-ptr12"] = echo([]layers.IPv4Option{sourceRoute(131, 12), eol})
	frames["record-route"] = echo([]layers.IPv4Option{
		{OptionType: 7, OptionLength: 7, OptionData: []byte{4, 0, 0, 0, 0}},
		eol,
	})
	frames["timestamp"] = echo([]layers.IPv4Option{
		{OptionType: 68, OptionLength: 4, OptionData: []byte{0, 0}},
		{OptionType: 1, OptionLength: 1},
		{OptionType: 1, OptionLength: 1},
		{OptionType: 1, OptionLength: 1},
		eol,
	})
	// The Record Route and Internet Timestamp vectors stay opaque: the
	// contract leaves their handling unchanged, so only the general
	// option framing applies to them. The per-type minimum length of
	// these two types is not enforced (an open decision item).
	//
	// The set covers both geometries and the length boundaries of each
	// type, and the option areas are the same bytes the functional
	// admission table carries.
	frames["record-route-len3"] = echo([]layers.IPv4Option{
		{OptionType: 7, OptionLength: 3, OptionData: []byte{4}},
		eol,
	})
	frames["record-route-len11"] = echo([]layers.IPv4Option{
		{
			OptionType:   7,
			OptionLength: 11,
			OptionData:   []byte{4, 1, 2, 3, 4, 5, 6, 7, 8},
		},
		eol,
	})
	frames["record-route-len39"] = echo([]layers.IPv4Option{
		{
			OptionType:   7,
			OptionLength: 39,
			OptionData:   append([]byte{4}, fourByteSlots(9)...),
		},
		eol,
	})
	frames["record-route-len2"] = echo([]layers.IPv4Option{
		{OptionType: 7, OptionLength: 2},
		eol,
	})
	// A length of ten is above the Record Route minimum but is not 3+4n,
	// and a pointer of three is below the RFC 791 minimum of four: the
	// per-type rules of this option type are not checked.
	frames["record-route-len10"] = echo([]layers.IPv4Option{
		{
			OptionType:   7,
			OptionLength: 10,
			OptionData:   []byte{4, 1, 2, 3, 4, 5, 6, 7},
		},
		eol,
	})
	frames["record-route-ptr3"] = echo([]layers.IPv4Option{
		{
			OptionType:   7,
			OptionLength: 11,
			OptionData:   []byte{3, 1, 2, 3, 4, 5, 6, 7, 8},
		},
		eol,
	})
	// A length of one is below the general option-format minimum, and a
	// length of nine leaves the eight-byte option area: both are malformed.
	frames["record-route-len1"] = optionAreaEcho(
		[]byte{7, 1, 0, 0, 0, 0, 0, 0},
	)
	frames["record-route-overhang"] = optionAreaEcho(
		[]byte{7, 9, 4, 1, 2, 3, 4, 0},
	)
	// The option area ends in the middle of an option: the Record Route
	// ends one octet before the area does and a stray type octet follows
	// it. The scanner reads that octet as an option type and finds no
	// length octet left to read, so it drops the packet — a stray
	// end-of-list or no-op octet would end the scan instead.
	frames["record-route-trailing-byte"] = optionAreaEcho(
		[]byte{7, 3, 4, 7},
	)
	// A timestamp of length eight holds one 32-bit timestamp (flag 0), and
	// a timestamp of length twelve holds one address and one 32-bit
	// timestamp (flag 1). Both carry the smallest legal pointer. A
	// timestamp of length three carries the pointer without the
	// overflow/flag octet, and a timestamp of length forty is the
	// longest one an IPv4 option area can carry.
	frames["timestamp-len8"] = echo([]layers.IPv4Option{
		{
			OptionType:   68,
			OptionLength: 8,
			OptionData:   []byte{5, 0, 1, 2, 3, 4},
		},
		eol,
	})
	frames["timestamp-len12"] = echo([]layers.IPv4Option{
		{
			OptionType:   68,
			OptionLength: 12,
			OptionData:   []byte{5, 1, 1, 2, 3, 4, 5, 6, 7, 8},
		},
		eol,
	})
	frames["timestamp-len3"] = echo([]layers.IPv4Option{
		{OptionType: 68, OptionLength: 3, OptionData: []byte{5}},
		eol,
	})
	frames["timestamp-len2"] = echo([]layers.IPv4Option{
		{OptionType: 68, OptionLength: 2},
		eol,
	})
	// A pointer of four is below the RFC 791 minimum of five: the pointer
	// of this option type is not checked.
	frames["timestamp-ptr4"] = echo([]layers.IPv4Option{
		{
			OptionType:   68,
			OptionLength: 8,
			OptionData:   []byte{4, 0, 1, 2, 3, 4},
		},
		eol,
	})
	// The option fills the whole forty-byte area, so it carries no
	// end-of-list octet.
	frames["timestamp-len40"] = echo([]layers.IPv4Option{
		{
			OptionType:   68,
			OptionLength: 40,
			OptionData:   append([]byte{5, 0}, fourByteSlots(9)...),
		},
	})
	frames["timestamp-len1"] = optionAreaEcho(
		[]byte{68, 1, 0, 0, 0, 0, 0, 0},
	)
	frames["timestamp-overhang"] = optionAreaEcho(
		[]byte{68, 9, 5, 0, 1, 2, 3, 4},
	)
	// The option area ends in the middle of an option: the timestamp ends
	// one octet before the area does and a stray type octet follows it.
	// The scanner reads that octet as an option type and finds no length
	// octet left to read, so it drops the packet — a stray end-of-list or
	// no-op octet would end the scan instead.
	frames["timestamp-trailing-byte"] = optionAreaEcho(
		[]byte{68, 3, 5, 68},
	)
	frames["plain-echo"] = echo(nil)
	return frames
}

// fourByteSlots returns count four-byte slots filled with the successive
// octets 1, 2, 3, ...
func fourByteSlots(count int) []byte {
	if count < 0 || count > 9 {
		// An option area holds at most forty bytes, so the slots of
		// one option carry at most thirty-six bytes.
		log.Fatalf("fourByteSlots: the slot count must be between 0 and 9, got %d", count)
	}
	slots := make([]byte, 0, count*4)
	for value := 1; len(slots) < count*4; value++ {
		slots = append(slots, byte(value))
	}
	return slots
}

// f22PolicyProbes builds the four ordinary-TCP probes for the F22
// service-policy scene (lab/scenarios/l3b-policy-f22). The echo path is
// exempt from ordinary policy evaluation by contract, so the probes are TCP
// SYNs: P1/P2/P4 match the shared COUNT+PASS rule in the vs_http / vs_https
// counter contexts (two https probes give the contexts different nonzero
// deltas), P3 falls into the catch-all DENY.
func f22PolicyProbes() map[string][]byte {
	syn := func(source string, sourcePort uint16, destination string, destinationPort uint16) []byte {
		ethernet := &layers.Ethernet{
			SrcMAC:       framework.MustParseMAC(framework.SrcMAC),
			DstMAC:       framework.MustParseMAC(framework.DstMAC),
			EthernetType: layers.EthernetTypeIPv4,
		}
		ipv4 := &layers.IPv4{
			Version: 4, TTL: 64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.ParseIP(source),
			DstIP:    net.ParseIP(destination),
		}
		tcp := &layers.TCP{
			SrcPort: layers.TCPPort(sourcePort),
			DstPort: layers.TCPPort(destinationPort),
			SYN:     true,
			Window:  64240,
		}
		if err := tcp.SetNetworkLayerForChecksum(ipv4); err != nil {
			log.Fatal(err)
		}
		return serialize(ethernet, ipv4, tcp)
	}
	return map[string][]byte{
		"http-allowed":    syn("198.51.100.7", 40000, "192.0.2.1", 80),
		"https-allowed":   syn("198.51.100.8", 40001, "192.0.2.1", 443),
		"https-allowed-2": syn("198.51.100.9", 40002, "192.0.2.1", 443),
		"http-outsider":   syn("203.0.113.9", 40003, "192.0.2.1", 80),
	}
}

// f22PolicyExpectedEgress renders the byte-exact egress for the allowed
// probes: Ethernet addresses swapped, outer IPv4 (src = real address via
// the /32 source network, dst = real address, IPPROTO_IPV4, TTL 64, ID 1,
// frag 0 — the l3b encap contract), inner frame unchanged.
func f22PolicyExpectedEgress() map[string][]byte {
	probes := f22PolicyProbes()
	real := map[string]string{
		"http-allowed":    "10.111.0.1",
		"https-allowed":   "10.111.0.2",
		"https-allowed-2": "10.111.0.2",
	}
	expected := map[string][]byte{}
	for name, realAddr := range real {
		inner := probes[name]
		ethernet := &layers.Ethernet{
			SrcMAC:       framework.MustParseMAC(framework.DstMAC),
			DstMAC:       framework.MustParseMAC(framework.SrcMAC),
			EthernetType: layers.EthernetTypeIPv4,
		}
		outer := &layers.IPv4{
			Version: 4, TTL: 64, Id: 1, FragOffset: 0,
			Protocol: layers.IPProtocolIPv4,
			SrcIP:    net.ParseIP(realAddr),
			DstIP:    net.ParseIP(realAddr),
		}
		expected[name] = serialize(ethernet, outer, gopacket.Payload(inner))
	}
	return expected
}

// optionEcho builds the echo request to the service VIP that carries the
// IPv4 option vectors on the l3b -> forward route.
func optionEcho(options []layers.IPv4Option) []byte {
	ethernet := &layers.Ethernet{
		SrcMAC:       framework.MustParseMAC(framework.SrcMAC),
		DstMAC:       framework.MustParseMAC(framework.DstMAC),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ipv4 := &layers.IPv4{
		Version: 4, TTL: 64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("192.0.2.10"),
		DstIP:    net.ParseIP("192.0.2.1"),
		Options:  options,
	}
	icmp := &layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	return serialize(ethernet, ipv4, icmp, gopacket.Payload("yanet2-lab-options"))
}

// optionAreaEcho hand-assembles the echo frame with a raw IPv4 option
// area; a serializer always reconciles the declared length with the area it
// writes, so the vectors whose declared length does not match the area (one
// below the general minimum, one past the area, one that ends before the
// area does) are spliced into a plain echo. The area must be a multiple of
// four bytes (the IHL field counts four-byte units) and must fit the IPv4
// option area of at most forty bytes.
func optionAreaEcho(options []byte) []byte {
	if len(options)%4 != 0 {
		log.Fatalf("optionAreaEcho: the option area must be a multiple of four bytes, got %d", len(options))
	}
	if len(options) > 40 {
		log.Fatalf("optionAreaEcho: the option area exceeds the IPv4 maximum of 40 bytes, got %d", len(options))
	}
	base := optionEcho(nil)
	const ipOffset = 14
	frame := make([]byte, 0, len(base)+len(options))
	frame = append(frame, base[:ipOffset+20]...)
	frame = append(frame, options...)
	frame = append(frame, base[ipOffset+20:]...)
	frame[ipOffset] = 0x40 | byte((20+len(options))/4)
	binary.BigEndian.PutUint16(
		frame[ipOffset+2:ipOffset+4],
		binary.BigEndian.Uint16(frame[ipOffset+2:ipOffset+4])+uint16(len(options)),
	)
	resealIPv4(frame)
	// Reseal covers the IPv4 header only; the ICMP message starts after
	// the enlarged header and its checksum is payload-independent here.
	return frame
}

// samepathPackets builds the controls for the unrdup -> l3b chain: a plain
// echo that must transit both modules unchanged and an echo with a remaining
// LSRR route that l3b admission must drop.
func samepathPackets() ([]byte, []byte) {
	ethernet := &layers.Ethernet{
		SrcMAC:       framework.MustParseMAC(framework.SrcMAC),
		DstMAC:       framework.MustParseMAC(framework.DstMAC),
		EthernetType: layers.EthernetTypeIPv4,
	}
	echo := func(options []layers.IPv4Option) []byte {
		ipv4 := &layers.IPv4{
			Version: 4, IHL: 5, Id: 1, TTL: 64,
			Protocol: layers.IPProtocolICMPv4,
			SrcIP:    net.ParseIP("192.0.2.10"),
			DstIP:    net.ParseIP("192.0.2.1"),
			Options:  options,
		}
		icmp := &layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
		}
		return serialize(ethernet, ipv4, icmp, gopacket.Payload("yanet2-lab-samepath"))
	}
	plain := echo(nil)
	// LSRR option length 7 with pointer 4: one unvisited route entry
	// remains, so l3b admission must drop the packet.
	lsrr := echo([]layers.IPv4Option{
		{OptionType: 131, OptionLength: 7, OptionData: []byte{4, 1, 2, 3, 4}},
		{OptionType: 0, OptionLength: 1},
	})
	return plain, lsrr
}

func routedPacket(sourceMAC, destinationMAC string, ttl uint8) []byte {
	ethernet := &layers.Ethernet{
		SrcMAC:       framework.MustParseMAC(sourceMAC),
		DstMAC:       framework.MustParseMAC(destinationMAC),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ipv4 := &layers.IPv4{
		Version: 4, IHL: 5, Id: 1, TTL: ttl, Protocol: layers.IPProtocolUDP,
		SrcIP: net.ParseIP("192.0.2.10"), DstIP: net.ParseIP("198.51.100.20"),
	}
	udp := &layers.UDP{SrcPort: 12345, DstPort: 8080}
	if err := udp.SetNetworkLayerForChecksum(ipv4); err != nil {
		log.Fatal(err)
	}
	return serialize(ethernet, ipv4, udp, gopacket.Payload("yanet2-lab"))
}

func decapPackets() ([]byte, []byte) {
	inputEthernet := &layers.Ethernet{SrcMAC: framework.MustParseMAC(framework.SrcMAC), DstMAC: framework.MustParseMAC(framework.DstMAC), EthernetType: layers.EthernetTypeIPv4}
	outer := &layers.IPv4{Version: 4, IHL: 5, Id: 2, TTL: 64, Protocol: layers.IPProtocolIPv4, SrcIP: net.ParseIP("192.0.2.1"), DstIP: net.ParseIP("4.5.6.7")}
	inner := &layers.IPv4{Version: 4, IHL: 5, Id: 3, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP("192.0.2.10"), DstIP: net.ParseIP("198.51.100.20")}
	inputUDP := &layers.UDP{SrcPort: 12345, DstPort: 8080}
	if err := inputUDP.SetNetworkLayerForChecksum(inner); err != nil {
		log.Fatal(err)
	}
	input := serialize(inputEthernet, outer, inner, inputUDP, gopacket.Payload("yanet2-decap"))

	expectedEthernet := &layers.Ethernet{SrcMAC: framework.MustParseMAC(framework.DstMAC), DstMAC: framework.MustParseMAC(framework.SrcMAC), EthernetType: layers.EthernetTypeIPv4}
	expectedIP := *inner
	expectedIP.TTL--
	expectedUDP := &layers.UDP{SrcPort: 12345, DstPort: 8080}
	if err := expectedUDP.SetNetworkLayerForChecksum(&expectedIP); err != nil {
		log.Fatal(err)
	}
	return input, serialize(expectedEthernet, &expectedIP, expectedUDP, gopacket.Payload("yanet2-decap"))
}

func nat64Packets() ([]byte, []byte) {
	inputEthernet := &layers.Ethernet{SrcMAC: framework.MustParseMAC(framework.SrcMAC), DstMAC: framework.MustParseMAC(framework.DstMAC), EthernetType: layers.EthernetTypeIPv4}
	inputIP := &layers.IPv4{Version: 4, IHL: 5, Id: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP("192.0.2.34"), DstIP: net.ParseIP("198.51.100.2")}
	inputUDP := &layers.UDP{SrcPort: 12345, DstPort: 53}
	if err := inputUDP.SetNetworkLayerForChecksum(inputIP); err != nil {
		log.Fatal(err)
	}
	input := serialize(inputEthernet, inputIP, inputUDP, gopacket.Payload("yanet2-nat64"))

	expectedEthernet := &layers.Ethernet{SrcMAC: framework.MustParseMAC(framework.DstMAC), DstMAC: framework.MustParseMAC(framework.SrcMAC), EthernetType: layers.EthernetTypeIPv6}
	expectedIP := &layers.IPv6{Version: 6, HopLimit: 63, NextHeader: layers.IPProtocolUDP, SrcIP: net.ParseIP("2001:db8::c000:222"), DstIP: net.ParseIP("2001:db8::3")}
	expectedUDP := &layers.UDP{SrcPort: 12345, DstPort: 53}
	if err := expectedUDP.SetNetworkLayerForChecksum(expectedIP); err != nil {
		log.Fatal(err)
	}
	return input, serialize(expectedEthernet, expectedIP, expectedUDP, gopacket.Payload("yanet2-nat64"))
}

func unrdupA7Packets() ([]byte, []byte, []byte) {
	quote := []byte{0x01, 0xbb, 0x30, 0x39, 0, 0, 0, 1}
	quotedIP := &layers.IPv4{
		Version: 4, IHL: 5, Length: 40, TTL: 64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP("192.0.2.1"), DstIP: net.ParseIP("198.51.100.7"),
	}
	quoted := serializeWithOptions(gopacket.SerializeOptions{ComputeChecksums: true}, quotedIP, gopacket.Payload(quote))

	carrier := func(destination string) []byte {
		ethernet := &layers.Ethernet{SrcMAC: framework.MustParseMAC(framework.SrcMAC), DstMAC: framework.MustParseMAC(framework.DstMAC), EthernetType: layers.EthernetTypeIPv4}
		outer := &layers.IPv4{
			Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolICMPv4,
			SrcIP: net.ParseIP("203.0.113.1"), DstIP: net.ParseIP(destination),
		}
		icmp := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(3, 3)}
		return serialize(ethernet, outer, icmp, gopacket.Payload(quoted))
	}

	mismatch := carrier("192.0.2.9")
	matching := carrier("192.0.2.1")
	outputEthernet := &layers.Ethernet{SrcMAC: framework.MustParseMAC(framework.DstMAC), DstMAC: framework.MustParseMAC(framework.SrcMAC), EthernetType: layers.EthernetTypeIPv4}
	peer := &layers.IPv4{
		Version: 4, IHL: 5, Id: 1, TTL: 63, Protocol: layers.IPProtocolIPv4,
		SrcIP: net.ParseIP("203.0.113.2"), DstIP: net.ParseIP("198.51.100.20"),
	}
	return mismatch, matching, serialize(outputEthernet, peer, gopacket.Payload(matching[14:]))
}

func serialize(serializableLayers ...gopacket.SerializableLayer) []byte {
	return serializeWithOptions(gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, serializableLayers...)
}

func serializeWithOptions(options gopacket.SerializeOptions, serializableLayers ...gopacket.SerializableLayer) []byte {
	buffer := gopacket.NewSerializeBuffer()
	if err := gopacket.SerializeLayers(buffer, options, serializableLayers...); err != nil {
		log.Fatal(err)
	}
	return buffer.Bytes()
}

// serializePCAP renders the packet exactly the way writePCAP commits it, so
// the -check comparison sees the on-disk format byte for byte.
func serializePCAP(packet []byte) []byte {
	buffer := new(bytes.Buffer)
	writer := pcapgo.NewWriter(buffer)
	if err := writer.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		log.Fatal(err)
	}
	if err := writer.WritePacket(gopacket.CaptureInfo{Timestamp: time.Unix(0, 0), CaptureLength: len(packet), Length: len(packet)}, packet); err != nil {
		log.Fatal(err)
	}
	return buffer.Bytes()
}

// finishCheck reports the -check result: extra committed fixtures the run
// did not produce, then the mismatches, missing files and read errors, all
// sorted. Any finding exits non-zero.
func finishCheck() {
	if !checkMode {
		return
	}
	root := "lab/scenarios"
	walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			checkReport.ReadErrors = append(checkReport.ReadErrors, fmt.Sprintf("%s: %v", path, err))
			return nil
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".pcap") {
			return nil
		}
		if !checkReport.Produced[path] {
			checkReport.Extra = append(checkReport.Extra, path)
		}
		return nil
	})
	if walkErr != nil {
		checkReport.ReadErrors = append(checkReport.ReadErrors, fmt.Sprintf("%s: %v", root, walkErr))
	}
	sort.Strings(checkReport.Mismatch)
	sort.Strings(checkReport.Missing)
	sort.Strings(checkReport.Extra)
	sort.Strings(checkReport.ReadErrors)
	for _, line := range checkReport.Mismatch {
		fmt.Printf("MISMATCH  %s\n", line)
	}
	for _, line := range checkReport.Missing {
		fmt.Printf("MISSING   %s\n", line)
	}
	for _, line := range checkReport.Extra {
		fmt.Printf("EXTRA     %s\n", line)
	}
	for _, line := range checkReport.ReadErrors {
		fmt.Printf("ERROR     %s\n", line)
	}
	if len(checkReport.Mismatch)+len(checkReport.Missing)+len(checkReport.Extra)+len(checkReport.ReadErrors) > 0 {
		os.Exit(1)
	}
	fmt.Printf("%d fixtures match\n", len(checkReport.Produced))
}

func writePCAP(path string, packet []byte) {
	if checkMode {
		checkFixture(path, packet)
		return
	}
	if err := os.WriteFile(path, serializePCAP(packet), 0o644); err != nil {
		log.Fatal(err)
	}
}

// checkFixture compares the freshly serialized bytes against the committed
// file. Only fs.ErrNotExist means missing; every other read error keeps its
// cause and still fails the check.
func checkFixture(path string, packet []byte) {
	checkReport.Produced[path] = true
	committed, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		checkReport.Missing = append(checkReport.Missing, path)
	case err != nil:
		checkReport.ReadErrors = append(checkReport.ReadErrors, fmt.Sprintf("%s: %v", path, err))
	case !bytes.Equal(serializePCAP(packet), committed):
		checkReport.Mismatch = append(checkReport.Mismatch, path)
	}
}
