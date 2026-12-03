//go:build ignore

package main

import (
	"log"
	"net"
	"os"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

func main() {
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

func writePCAP(path string, packet []byte) {
	file, err := os.Create(path)
	if err != nil {
		log.Fatal(err)
	}
	defer file.Close()
	writer := pcapgo.NewWriter(file)
	if err := writer.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		log.Fatal(err)
	}
	if err := writer.WritePacket(gopacket.CaptureInfo{Timestamp: time.Unix(0, 0), CaptureLength: len(packet), Length: len(packet)}, packet); err != nil {
		log.Fatal(err)
	}
}
