package l3b_test

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

const (
	baseSource    = -1
	omittedLength = -2
)

// Test_L3b_TunnelMatrix verifies that IPIP and GRE preserve the inner packet
// and use the real server's address family for the outer header.
func Test_L3b_TunnelMatrix(t *testing.T) {
	for _, mode := range []struct {
		name  string
		flags uint32
	}{{"IPIP", 0}, {"GRE", objectshm.GRE}} {
		for _, inner := range []int{4, 6} {
			for _, real := range []int{4, 6} {
				for _, transport := range []struct {
					name     string
					protocol byte
				}{{"TCP", 6}, {"UDP", 17}} {
					t.Run(fmt.Sprintf("%s/inner%d/real%d/%s", mode.name, inner, real, transport.name), func(t *testing.T) {
						checkTunnel(t, mode.flags, inner, real, transport.protocol, baseSource)
					})
				}
			}
		}
	}
}

// Test_L3b_TunnelSource verifies that the generated IPv6 source respects
// the configured prefix even when it ends inside a byte.
func Test_L3b_TunnelSource(t *testing.T) {
	for _, prefix := range []int{64, 66, 77, 80, 81, 95, 103, 119, 120, 121, 126, 128, omittedLength} {
		for _, inner := range []int{4, 6} {
			name := fmt.Sprintf("p%d", prefix)
			if prefix == omittedLength {
				name = "omitted"
			}
			t.Run(fmt.Sprintf("%s/inner%d", name, inner), func(t *testing.T) {
				checkTunnel(t, objectshm.GRE, inner, 6, 17, prefix)
			})
		}
	}
}

// Test_L3b_TunnelRejectedSource verifies that invalid IPv6 source templates
// fail validation before publication.
func Test_L3b_TunnelRejectedSource(t *testing.T) {
	member := &pb.RealT{Key: &pb.RealKeyT{DestinationAddress: netip.MustParseAddr("2001:db8:2::10").AsSlice()}}
	template := &pb.Ipv6SourceTemplateT{Address: netip.MustParseAddr("2001:db8::1").AsSlice()}
	service := &pb.VirtualServiceT{
		Name: "svc", Parent: &pb.ObjectRefT{Name: "parent", Incarnation: []byte("parent")},
		Key:                &pb.VsKeyT{Vip: netip.MustParseAddr("192.168.1.1").AsSlice(), Port: new(uint32(80))},
		Scheduler:          new(pb.SchedulerHash),
		Reals:              &pb.RealListT{Members: []*pb.RealT{member}},
		SourceTemplateIpv6: template,
	}
	require.NoError(t, service.Validate())
	for _, prefix := range []uint32{0, 129} {
		template.PrefixLength = &prefix
		require.ErrorContains(t, service.Validate(), "source_template_ipv6")
	}
	template.PrefixLength = nil
	clear(template.Address)
	require.ErrorContains(t, service.Validate(), "source_template_ipv6")
	service.SourceTemplateIpv6 = nil
	member.Key.DestinationAddress = netip.MustParseAddr("172.16.0.10").AsSlice()
	service.SourceBaseIpv4 = netip.MustParseAddr("198.51.100.37").AsSlice()
	require.NoError(t, service.Validate())
	service.SourceOverrideIpv4 = make([]byte, 4)
	require.ErrorContains(t, service.Validate(), "source_override_ipv4")
}

// checkTunnel covers two reals; IPv6 sources use a base or a template prefix.
//
// It exercises IPIP or GRE across IPv4/IPv6 inner and outer families, fixed
// IPv4 sources specific to each tunnel type, IPv6 base or template sources
// including an omitted prefix length, and ring transitions with the second
// real initially disabled.
func checkTunnel(t *testing.T, flags uint32, inner, real int, protocol byte, prefix int) {
	t.Helper()
	client, vip := "192.0.2.1", "192.168.1.1"
	contribution := []byte{0xc0, 0, 2, 1}
	if inner == 6 {
		client, vip = "2001:db8:5:6:1234:5678:ab89:cdfe", "2001:db8:1::1"
		contribution = []byte{0xb9, 0xbd, 0x9b, 0x86}
	}
	family := objectshm.IPv4
	destinations := []string{"172.16.0.10", "172.16.0.11"}
	source := netip.MustParseAddr("198.51.100.37")
	if flags == objectshm.GRE {
		source = netip.MustParseAddr("123.0.12.0")
	}
	expected := source.AsSlice()
	var offset int
	if real == 6 {
		family = objectshm.IPv6
		destinations = []string{"2001:db8:2::10", "2001:db8:2::11"}
		base := netip.MustParseAddr("2001:db8:1:2:1111:2222:3333:1234").AsSlice()
		expected = append([]byte(nil), base...)
		var template *pb.Ipv6SourceTemplateT
		start := 8
		if prefix != baseSource {
			template = &pb.Ipv6SourceTemplateT{Address: netip.MustParseAddr("2001:db8:aaaa:bbbb:ccdd:eeff:1122:3344").AsSlice()}
			copy(expected, template.Address)
			start = 16
			if prefix >= 0 {
				template.PrefixLength = new(uint32(prefix))
				start = (prefix + 7) / 8
				if prefix <= 80 {
					copy(expected[14:], base[14:])
				}
			}
		}
		copy(expected[start:], contribution)
		address, position := pb.IPv6Source(base, template)
		source, offset = netip.AddrFrom16(address), position
	}
	network, err := xnetip.NetworkFromAddr(source)
	require.NoError(t, err)
	config := objectshm.VirtualServiceConfig{
		Flags: flags, RingCapacity: 2,
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		}},
	}
	for _, destination := range destinations {
		config.RealServers = append(config.RealServers, objectshm.RealServer{
			Type: family, DestinationAddress: netip.MustParseAddr(destination),
			SourceNet: network, SourceOffset: uint8(offset),
		})
	}
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	service, _ := newVirtualService(t, agent, "svc", config)
	require.NoError(t, service.SetRealServerState(1, false))
	require.NoError(t, service.Publish())
	publishClassifyModule(t, agent, "test", []moduleshm.DestinationFilterRule{{
		Net4s:          []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.168.1.1/32")},
		Net6s:          []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::1/128")},
		ProtoRanges:    filter.ProtoRanges{filter.NewProtoRange(protocol, filter.AnySubtype())},
		VirtualService: "svc",
	}})
	check := func(port uint16, index int, tcpFlags byte) {
		t.Helper()
		frame := classifyFrame(client, vip, port, 80, protocol, tcpFlags, []byte("tunnel"))
		packet := frame[ethHeaderLen:]
		const traffic = 0xab
		const hops = 37
		next, label, id := byte(4), uint32(0), uint32(0x57310000)
		transport := packet[20:]
		if inner == 4 {
			if protocol == 6 {
				id |= 0x4000
			}
			packet[1], packet[8] = traffic, hops
			binary.BigEndian.PutUint32(packet[4:], id)
			if protocol == 17 {
				packet[6] |= 0x80
			}
			clear(packet[10:12])
			binary.BigEndian.PutUint16(packet[10:], echoChecksum(packet[:20]))
		} else {
			next, label, id = 41, 0xabcde, 1<<16
			binary.BigEndian.PutUint32(packet, 0x60000000|traffic<<20|label)
			packet[7] = hops
			transport = packet[40:]
		}
		pseudo := append(netip.MustParseAddr(client).AsSlice(), netip.MustParseAddr(vip).AsSlice()...)
		pseudo = append(pseudo, 0, protocol, 0, byte(len(transport)))
		checksumOffset := 6
		if protocol == 6 {
			checksumOffset = 16
		}
		binary.BigEndian.PutUint16(transport[checksumOffset:], echoChecksum(append(pseudo, transport...)))
		result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
		require.NoError(t, err)
		if index < 0 {
			require.Empty(t, result.Output)
			require.Len(t, result.Drop, 1)
			count, _ := counterOf(t, harness, "svc", "ring_empty")
			require.Equal(t, uint64(1), count)
			return
		}
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		payload := packet
		if flags == objectshm.GRE {
			next = 47
			payload = append([]byte{0, 0, frame[12], frame[13]}, packet...)
		}
		header := make([]byte, 20)
		etherType := []byte{8, 0}
		if real == 4 {
			header[0], header[1], header[8], header[9] = 0x45, traffic, hops, next
			binary.BigEndian.PutUint16(header[2:], uint16(20+len(payload)))
			binary.BigEndian.PutUint32(header[4:], id)
			copy(header[12:], expected)
			copy(header[16:], config.RealServers[index].DestinationAddress.AsSlice())
			binary.BigEndian.PutUint16(header[10:], echoChecksum(header))
		} else {
			etherType = []byte{0x86, 0xdd}
			header = make([]byte, 40)
			binary.BigEndian.PutUint32(header, 0x60000000|traffic<<20|label)
			binary.BigEndian.PutUint16(header[4:], uint16(len(payload)))
			header[6], header[7] = next, hops
			copy(header[8:], expected)
			copy(header[24:], config.RealServers[index].DestinationAddress.AsSlice())
		}
		require.Equal(t, append(append(etherType, header...), payload...), result.Output[0][12:])
	}
	const syn, ack = 2, 16
	check(12345, -1, syn)
	require.NoError(t, service.UpdateRing([]uint32{0}))
	check(12345, 0, syn)
	require.NoError(t, service.SetRealServerState(1, true))
	require.NoError(t, service.UpdateRing([]uint32{1, 0}))
	check(12345, 0, ack)
	require.NoError(t, service.UpdateRing([]uint32{1}))
	check(12345, 0, ack)
	check(12346, 1, syn)
}
