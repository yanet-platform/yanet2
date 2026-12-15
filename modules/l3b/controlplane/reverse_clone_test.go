//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"net/netip"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
)

// reverseICMPClone wraps the declared IP datagram of an untagged error frame.
func reverseICMPClone(t *testing.T, frame []byte, source, peer netip.Addr) []byte {
	t.Helper()
	require.True(t, peer.IsValid())
	require.Equal(t, peer.BitLen(), source.BitLen())
	require.GreaterOrEqual(t, len(frame), 14+20)
	inner := frame[14:]
	var protocol layers.IPProtocol
	var length int
	switch layers.EthernetType(binary.BigEndian.Uint16(frame[12:14])) {
	case layers.EthernetTypeIPv4:
		protocol = layers.IPProtocolIPv4
		length = int(binary.BigEndian.Uint16(inner[2:4]))
		require.GreaterOrEqual(t, length, 20)
	case layers.EthernetTypeIPv6:
		protocol = layers.IPProtocolIPv6
		length = 40 + int(binary.BigEndian.Uint16(inner[4:6]))
	default:
		t.Fatal("expected an IPv4 or IPv6 error frame")
	}
	require.LessOrEqual(t, length, len(inner))
	ethernet := &layers.Ethernet{SrcMAC: frame[6:12], DstMAC: frame[:6]}
	var outer gopacket.SerializableLayer
	if peer.Is4() {
		require.LessOrEqual(t, 20+length, math.MaxUint16)
		ethernet.EthernetType = layers.EthernetTypeIPv4
		outer = &layers.IPv4{Version: 4, Id: 1, TTL: 64, Protocol: protocol, SrcIP: source.AsSlice(), DstIP: peer.AsSlice()}
	} else {
		require.LessOrEqual(t, length, math.MaxUint16)
		ethernet.EthernetType = layers.EthernetTypeIPv6
		outer = &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: protocol, SrcIP: source.AsSlice(), DstIP: peer.AsSlice()}
	}
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, ethernet, outer, gopacket.Payload(inner[:length])))
	return buffer.Bytes()
}

// Test_L3B_ReverseICMPCloneHeaders checks the peer envelope independently of the quoted transport.
func Test_L3B_ReverseICMPCloneHeaders(t *testing.T) {
	for _, inner := range []struct {
		family, client, vip, router string
		protocol                    byte
	}{
		{"IPv4", "198.51.100.7", "192.0.2.20", "203.0.113.9", 4},
		{"IPv6", "2001:db8:c::7", "2001:db8:a::20", "2001:db8:d::1", 41},
	} {
		client := netip.MustParseAddr(inner.client)
		vip := netip.MustParseAddr(inner.vip)
		router := netip.MustParseAddr(inner.router)
		for _, outer := range []struct{ family, source, peer string }{
			{"IPv4", "203.0.113.1", "203.0.113.2"},
			{"IPv6", "2001:db8:e:1:2:3:4:5", "2001:db8:f::2"},
		} {
			source := netip.MustParseAddr(outer.source)
			peer := netip.MustParseAddr(outer.peer)
			for _, transport := range []layers.IPProtocol{layers.IPProtocolTCP, layers.IPProtocolUDP} {
				t.Run(inner.family+"_in_"+outer.family+"/"+transport.String(), func(t *testing.T) {
					_, frame := reverseICMPFrames(t, client, vip, router, transport, 53001, 443)
					padded := append(bytes.Clone(frame), 0xaa, 0x55)
					clone := reverseICMPClone(t, padded, source, peer)
					require.Equal(t, frame[:12], clone[:12])
					header := clone[14:]
					if peer.Is4() {
						require.Equal(t, []byte{0x08, 0x00}, clone[12:14])
						require.Equal(t, []byte{0x45, 0}, header[:2])
						require.EqualValues(t, len(header), binary.BigEndian.Uint16(header[2:4]))
						require.Equal(t, []byte{0, 1, 0, 0, 64, inner.protocol}, header[4:10])
						requireReverseChecksum(t, header[:20])
						require.Equal(t, source.AsSlice(), header[12:16])
						require.Equal(t, peer.AsSlice(), header[16:20])
						require.Equal(t, frame[14:], header[20:])
					} else {
						require.Equal(t, []byte{0x86, 0xdd}, clone[12:14])
						require.Equal(t, []byte{0x60, 0, 0, 0}, header[:4])
						require.EqualValues(t, len(frame)-14, binary.BigEndian.Uint16(header[4:6]))
						require.Equal(t, []byte{inner.protocol, 64}, header[6:8])
						require.Equal(t, source.AsSlice(), header[8:24])
						require.Equal(t, peer.AsSlice(), header[24:40])
						require.Equal(t, frame[14:], header[40:])
					}
				})
			}
		}
	}
}
