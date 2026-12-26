//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
)

// reverseICMPFrames pairs a client request with a router error quoting the reply.
func reverseICMPFrames(t *testing.T, client, vip, router netip.Addr, protocol layers.IPProtocol, clientPort, servicePort uint16) ([]byte, []byte) {
	t.Helper()
	return reverseICMPVariant(t, client, vip, router, protocol, clientPort, servicePort, "full")
}

// reverseICMPVariant varies the error independently of the original request.
func reverseICMPVariant(t *testing.T, client, vip, router netip.Addr, protocol layers.IPProtocol, clientPort, servicePort uint16, variant string) ([]byte, []byte) {
	t.Helper()
	require.Contains(t, []layers.IPProtocol{layers.IPProtocolTCP, layers.IPProtocolUDP}, protocol)
	require.Equal(t, vip.BitLen(), client.BitLen())
	require.Equal(t, vip.BitLen(), router.BitLen())
	request := nativeFrame(t, vip.Is6(), protocol, client.String(), vip.String(), clientPort, servicePort)
	carrierDestination := vip
	if variant == "other VIP" {
		carrierDestination = vip.Next()
	}
	if variant == "other client" {
		client = client.Next()
	}
	reply := nativeFrame(t, vip.Is6(), protocol, vip.String(), client.String(), servicePort, clientPort)
	quote := reply[14:]
	headerSize := 40
	if vip.Is4() {
		headerSize = 20
		// Short UDP replies include Ethernet padding outside the IP datagram.
		quote = quote[:binary.BigEndian.Uint16(quote[2:4])]
	}
	switch variant {
	case "full", "other VIP", "other client":
	case "partial second port":
		quote = quote[:headerSize+3]
	case "both ports":
		quote = quote[:headerSize+4]
	case "first fragment":
		// Quote only the ports of an offset-zero fragment with more to follow.
		fragmentSize := (len(quote) - headerSize) &^ 7
		if vip.Is4() {
			binary.BigEndian.PutUint16(quote[2:4], uint16(headerSize+fragmentSize))
			binary.BigEndian.PutUint16(quote[6:8], 0x2000)
			clear(quote[10:12])
			binary.BigEndian.PutUint16(quote[10:12], reverseChecksum(quote[:headerSize]))
			quote = quote[:headerSize+4]
		} else {
			ports := [4]byte(quote[headerSize : headerSize+4])
			binary.BigEndian.PutUint16(quote[4:6], uint16(8+fragmentSize))
			quote[6] = 44
			quote = append(quote[:headerSize], byte(protocol), 0, 0, 1, 0, 0, 0, 1)
			quote = append(quote, ports[:]...)
		}
	default:
		t.Fatalf("unknown quote variant %q", variant)
	}
	ethernet := &layers.Ethernet{SrcMAC: request[6:12], DstMAC: request[:6]}
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if vip.Is4() {
		ethernet.EthernetType = layers.EthernetTypeIPv4
		header := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4, SrcIP: router.AsSlice(), DstIP: carrierDestination.AsSlice()}
		message := &layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodeFragmentationNeeded),
			Seq:      1280,
		}
		require.NoError(t, gopacket.SerializeLayers(buffer, options, ethernet, header, message, gopacket.Payload(quote)))
	} else {
		ethernet.EthernetType = layers.EthernetTypeIPv6
		header := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolICMPv6, SrcIP: router.AsSlice(), DstIP: carrierDestination.AsSlice()}
		message := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypePacketTooBig, 0)}
		require.NoError(t, message.SetNetworkLayerForChecksum(header))
		payload := append(binary.BigEndian.AppendUint32(nil, 1280), quote...)
		require.NoError(t, gopacket.SerializeLayers(buffer, options, ethernet, header, message, gopacket.Payload(payload)))
	}
	return request, buffer.Bytes()
}

// Test_L3B_ReverseICMPQuotes verifies that each error quotes the opposite
// direction of the same flow and covers the complete quote with its checksum.
func Test_L3B_ReverseICMPQuotes(t *testing.T) {
	for _, tc := range []struct{ family, client, vip, router string }{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9"},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1"},
	} {
		for _, protocol := range []layers.IPProtocol{layers.IPProtocolUDP, layers.IPProtocolTCP} {
			t.Run(tc.family+"/"+protocol.String(), func(t *testing.T) {
				client := netip.MustParseAddr(tc.client)
				vip := netip.MustParseAddr(tc.vip)
				router := netip.MustParseAddr(tc.router)
				request, frame := reverseICMPFrames(t, client, vip, router, protocol, 53001, 443)
				header, addresses, transport := 20, 12, 9
				if vip.Is6() {
					header, addresses, transport = 40, 8, 6
				}
				carrier := frame[14:]
				message := carrier[header:]
				quote := message[8:]
				require.Equal(t, append(router.AsSlice(), vip.AsSlice()...), carrier[addresses:header])
				require.Equal(t, append(client.AsSlice(), vip.AsSlice()...), request[14+addresses:14+header])
				require.Equal(t, append(vip.AsSlice(), client.AsSlice()...), quote[addresses:header])
				require.Equal(t, byte(protocol), request[14+transport])
				require.Equal(t, byte(protocol), quote[transport])
				require.Equal(t, []byte{0xcf, 0x09, 0x01, 0xbb}, request[14+header:14+header+4])
				require.Equal(t, []byte{0x01, 0xbb, 0xcf, 0x09}, quote[header:header+4])
				require.EqualValues(t, 1280, binary.BigEndian.Uint32(message[4:8]))
				if vip.Is4() {
					require.EqualValues(t, 1, carrier[transport])
					require.Equal(t, []byte{3, 4}, message[:2])
					require.EqualValues(t, len(quote), binary.BigEndian.Uint16(quote[2:4]))
					requireReverseChecksum(t, carrier[:header])
					requireReverseChecksum(t, quote[:header])
					requireReverseChecksum(t, message)
				} else {
					require.EqualValues(t, 58, carrier[transport])
					require.Equal(t, []byte{2, 0}, message[:2])
					require.EqualValues(t, len(quote)-header, binary.BigEndian.Uint16(quote[4:6]))
					pseudo := binary.BigEndian.AppendUint32(nil, uint32(len(message)))
					pseudo = binary.BigEndian.AppendUint32(pseudo, 58)
					requireReverseChecksum(t, carrier[addresses:header], pseudo, message)
				}
				for _, variant := range []string{"other VIP", "other client", "partial second port", "both ports", "first fragment"} {
					t.Run(variant, func(t *testing.T) {
						original, changed := reverseICMPVariant(t, client, vip, router, protocol, 53001, 443, variant)
						require.Equal(t, request, original)
						outer := changed[14:]
						errorBytes := outer[header:]
						inner := errorBytes[8:]
						destination, receiver := vip, client
						if variant == "other VIP" {
							destination = vip.Next()
						}
						if variant == "other client" {
							receiver = client.Next()
						}
						require.Equal(t, append(router.AsSlice(), destination.AsSlice()...), outer[addresses:header])
						require.Equal(t, append(vip.AsSlice(), receiver.AsSlice()...), inner[addresses:header])
						if vip.Is4() {
							require.EqualValues(t, len(outer), binary.BigEndian.Uint16(outer[2:]))
							requireReverseChecksum(t, outer[:header])
							requireReverseChecksum(t, inner[:header])
							requireReverseChecksum(t, errorBytes)
						} else {
							require.EqualValues(t, len(errorBytes), binary.BigEndian.Uint16(outer[4:]))
							pseudo := binary.BigEndian.AppendUint32(nil, uint32(len(errorBytes)))
							requireReverseChecksum(t, outer[addresses:header], binary.BigEndian.AppendUint32(pseudo, 58), errorBytes)
						}
						switch variant {
						case "other VIP":
							require.Equal(t, quote, inner)
						case "other client":
							require.Equal(t, quote[header:header+4], inner[header:header+4])
						case "partial second port":
							require.Equal(t, quote[:header+3], inner)
						case "both ports":
							require.Equal(t, quote[:header+4], inner)
						case "first fragment":
							offset := header
							if vip.Is4() {
								require.EqualValues(t, 0x2000, binary.BigEndian.Uint16(inner[6:]))
							} else {
								require.EqualValues(t, 44, inner[6])
								require.Equal(t, []byte{byte(protocol), 0, 0, 1}, inner[40:44])
								offset += 8
							}
							require.Equal(t, quote[header:header+4], inner[offset:])
						}
					})
				}
			})
		}
	}
}

// requireReverseChecksum verifies the complete message including its checksum.
func requireReverseChecksum(t *testing.T, blocks ...[]byte) {
	t.Helper()
	require.Zero(t, reverseChecksum(blocks...))
}

// reverseChecksum pads an odd final byte only for the checksum calculation.
func reverseChecksum(blocks ...[]byte) uint16 {
	var sum uint32
	for _, block := range blocks {
		for len(block) >= 2 {
			sum += uint32(binary.BigEndian.Uint16(block))
			block = block[2:]
		}
		if len(block) != 0 {
			sum += uint32(block[0]) << 8
		}
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}
