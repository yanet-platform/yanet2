//go:build linux && (amd64 || arm64)

package routeshm_test

import (
	"net"
	"testing"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

// routePosition is where the topology of the packet test runs route0.
var routePosition = zone.ModulePosition{
	Device:     "port0",
	Pipeline:   "route",
	Function:   "route",
	Chain:      "route",
	ModuleType: "route",
	ModuleName: "route0",
}

// publishTopology publishes the devices: port0 runs route0 on its input,
// every other entry runs an empty pipeline of its own.
func (m *routeDataplane) publishTopology(t *testing.T) {
	t.Helper()
	instance := m.Instance()
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "route",
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: "route", Modules: []cpconfig.ChainModuleConfig{{Type: "route", Name: "route0"}}},
			Weight: 1,
		}},
	}}, m.deliver()))
	pipelines := []cpconfig.PipelineConfig{{Name: "route", Functions: []string{"route"}}}
	for _, name := range routeDevices {
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: name + "_in"}, cpconfig.PipelineConfig{Name: name + "_out"})
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, pipelines, m.deliver()))
	var published []*layout.CpDevice
	for _, name := range routeDevices {
		input := name + "_in"
		if name == "port0" {
			input = "route"
		}
		device, err := cpconfig.NewPlainDevice(m.owner, cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: name + "_out", Weight: 1}},
		})
		require.NoError(t, err)
		published = append(published, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(instance, published, m.deliver()))
}

// routeCounts returns the packets route0 counted at its position, by
// counter name, its module counters and its nexthop counters together,
// summed over the workers.
func (m *routeDataplane) routeCounts(t *testing.T) map[string]uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	module, err := pinned.ModuleCounters(routePosition, routeshm.ModuleCounters)
	require.NoError(t, err)
	nexthops, err := pinned.ModuleObjectLinkCounters(routePosition, "route_fib", "route0", nil)
	require.NoError(t, err)
	out := map[string]uint64{}
	for _, counter := range append(module, nexthops...) {
		for _, values := range counter.Values {
			out[counter.Name] += values[0]
		}
	}
	return out
}

// outputs returns the packets each device's output entry received, by
// device name.
func (m *routeDataplane) outputs(t *testing.T) map[string]uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	out := map[string]uint64{}
	for _, name := range routeDevices {
		groups, err := pinned.Counters([]zone.CounterTag{{Key: "device", Value: name}, {Key: "kind", Value: "device"}})
		require.NoError(t, err)
		for _, group := range groups {
			for _, counter := range group.Counters {
				if counter.Name == "output_rx" {
					for _, values := range counter.Values {
						out[name] += values[0]
					}
				}
			}
		}
	}
	return out
}

// serialize returns the bytes of the layers, with their lengths and
// checksums computed.
func serialize(t *testing.T, frame ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// ethernet returns the Ethernet header of a frame of the type arriving
// from a peer.
func ethernet(etherType layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: etherType,
	}
}

// udp4 returns an IPv4 UDP datagram to the address with the TTL.
func udp4(t *testing.T, dst string, ttl uint8) []byte {
	t.Helper()
	ip := &layers.IPv4{Version: 4, TTL: ttl, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP("172.16.0.1"), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: 1000, DstPort: 2000}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(layers.EthernetTypeIPv4), ip, udp, gopacket.Payload("datagram"))
}

// udp6 returns an IPv6 UDP datagram to the address with the hop limit.
func udp6(t *testing.T, dst string, hopLimit uint8) []byte {
	t.Helper()
	ip := &layers.IPv6{Version: 6, HopLimit: hopLimit, NextHeader: layers.IPProtocolUDP, SrcIP: net.ParseIP("2001:db8:ffff::1"), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: 1000, DstPort: 2000}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(layers.EthernetTypeIPv6), ip, udp, gopacket.Payload("datagram"))
}

// arpRequest returns an ARP request, a frame of no IP family.
func arpRequest(t *testing.T) []byte {
	t.Helper()
	arp := &layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		SourceProtAddress: []byte{172, 16, 0, 1},
		DstHwAddress:      make([]byte, 6),
		DstProtAddress:    []byte{172, 16, 0, 2},
	}
	return serialize(t, ethernet(layers.EthernetTypeARP), arp)
}

// Test_NewFIB_DataplaneRoutesByTable verifies that the dataplane routes
// packets by a table and module Go built: a packet leaves through the
// device of the nexthop its destination's most specific range selects,
// with the nexthop's MAC addresses and its TTL or hop limit one lower,
// counted as forwarded and under the nexthop's counter.
//
// A destination no range maps, an expiring TTL, a frame of no IP family
// and a nexthop on a device the dataplane lacks are dropped, each counted
// under its reason.
func Test_NewFIB_DataplaneRoutesByTable(t *testing.T) {
	dataplane := newRouteDataplane(t)
	dataplane.publish(t, "route0", []string{"port1", "port2", "ghost"},
		prefixEntry("10.0.0.0/8", hop(0x0a, "port1", "nexthop_a")),
		prefixEntry("10.1.0.0/16", hop(0x0b, "port2", "nexthop_b")),
		prefixEntry("2001:db8::/32", hop(0x0b, "port2", "nexthop_b")),
		prefixEntry("198.51.100.0/24", hop(0x0c, "ghost", "")),
	)
	dataplane.publishTopology(t)

	cases := []struct {
		name  string
		frame []byte
		// counters are the counters that count the frame.
		counters []string
		// device is the device the frame leaves through, none for a drop.
		device string
		// neighbour is the number of the neighbour the frame leaves to.
		neighbour byte
	}{
		{"ipv4 by the less specific range", udp4(t, "10.2.3.4", 64), []string{"route_forwarded_v4", "nexthop_a"}, "port1", 0x0a},
		{"ipv4 by the more specific range", udp4(t, "10.1.2.3", 64), []string{"route_forwarded_v4", "nexthop_b"}, "port2", 0x0b},
		{"ipv6", udp6(t, "2001:db8::1", 64), []string{"route_forwarded_v6", "nexthop_b"}, "port2", 0x0b},
		{"ipv4 to no range", udp4(t, "192.0.2.1", 64), []string{"route_drop_no_route_v4"}, "", 0},
		{"ipv6 to no range", udp6(t, "2001:db9::1", 64), []string{"route_drop_no_route_v6"}, "", 0},
		{"ipv4 of an expiring ttl", udp4(t, "10.2.3.4", 1), []string{"route_drop_ttl_expired_v4"}, "", 0},
		{"ipv6 of an expiring hop limit", udp6(t, "2001:db8::1", 1), []string{"route_drop_ttl_expired_v6"}, "", 0},
		{"frame of no ip family", arpRequest(t), []string{"route_drop_non_ip"}, "", 0},
		{"nexthop on a device the dataplane lacks", udp4(t, "198.51.100.1", 64), []string{"route_drop_device_unresolved_v4"}, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counts := dataplane.routeCounts(t)
			outputs := dataplane.outputs(t)

			result, err := dataplane.Round(0, 0, tc.frame)

			require.NoError(t, err)
			for _, name := range tc.counters {
				counts[name]++
			}
			require.Equal(t, counts, dataplane.routeCounts(t), "the route counters")
			if tc.device == "" {
				require.Empty(t, result.Output, "the frames put out")
				require.Len(t, result.Drop, 1, "the frames dropped")
				require.Equal(t, outputs, dataplane.outputs(t), "the device outputs")
				return
			}
			outputs[tc.device]++
			require.Equal(t, outputs, dataplane.outputs(t), "the device outputs")
			require.Len(t, result.Output, 1, "the frames put out")
			sent := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
			want := gopacket.NewPacket(tc.frame, layers.LayerTypeEthernet, gopacket.Default)
			destination := neighbour(tc.neighbour)
			eth := sent.Layer(layers.LayerTypeEthernet).(*layers.Ethernet)
			require.Equal(t, net.HardwareAddr(destination[:]), eth.DstMAC)
			require.Equal(t, net.HardwareAddr(local[:]), eth.SrcMAC)
			if ip, ok := sent.Layer(layers.LayerTypeIPv4).(*layers.IPv4); ok {
				require.Equal(t, want.Layer(layers.LayerTypeIPv4).(*layers.IPv4).TTL-1, ip.TTL)
				checked := *ip
				require.NoError(t, checked.SerializeTo(gopacket.NewSerializeBuffer(), gopacket.SerializeOptions{ComputeChecksums: true}))
				require.Equal(t, checked.Checksum, ip.Checksum, "the header checksum after the ttl")
				return
			}
			ip := sent.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
			require.Equal(t, want.Layer(layers.LayerTypeIPv6).(*layers.IPv6).HopLimit-1, ip.HopLimit)
		})
	}
}
