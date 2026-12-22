package route_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
)

// routeHostsBenchPackets keeps whole bursts and exact shares in each round.
const routeHostsBenchPackets = 5 * 32

// routeHostsBenchTransitSet is the number of distinct transit destinations
// the transit traffic rotates through, so it touches as many addresses as
// the largest host working set.
const routeHostsBenchTransitSet = 1 << 16

// routeHostsFamily names an address family of the host benchmarks with the
// frame offset of its destination address.
type routeHostsFamily struct {
	name string
	ipv6 bool
	// dstOffset is where the destination address starts in the frame.
	dstOffset int
}

var routeHostsFamilies = []routeHostsFamily{
	{name: "v4", dstOffset: 14 + 16},
	{name: "v6", ipv6: true, dstOffset: 14 + 24},
}

// routeHostsCounts are the host counts swept by the benchmarks.
var routeHostsCounts = []int{0, 40, 64, 128, 1 << 10, 1 << 16}

// BenchmarkRouteHosts measures forwarding as the number of directly
// connected hosts grows, in both address families.
//
// Transit packets use the default route. Direct packets rotate through
// all hosts to exercise the full working set. Both paths use one LPM
// lookup and rewrite the destinations on every round.
func BenchmarkRouteHosts(b *testing.B) {
	for _, family := range routeHostsFamilies {
		b.Run("family="+family.name, func(b *testing.B) {
			for _, hostCount := range routeHostsCounts {
				b.Run(fmt.Sprintf("hosts=%d", hostCount), func(b *testing.B) {
					for _, direct := range []int{0, 20, 40, 50, 60, 80, 100} {
						if hostCount == 0 && direct != 0 {
							continue
						}
						b.Run(fmt.Sprintf("direct=%d/transit=%d", direct, 100-direct), func(b *testing.B) {
							runRouteHostsBench(b, family, hostCount, direct)
						})
					}
				})
			}
		})
	}
}

// runRouteHostsBench builds a harness whose config holds a default route
// and the given number of hosts, then times rounds whose destinations
// rotate through the hosts or through transit addresses.
//
// Nexthop counters are disabled. The timed round includes address rewrites.
func runRouteHostsBench(b *testing.B, family routeHostsFamily, hostCount, directPercent int) {
	b.Helper()

	h := nativetest.NewDataplane(b, nativetest.Config{
		CPMemory:    uint64(256 * datasize.MB),
		DPMemory:    uint64(routeDPSize),
		Workers:     1,
		Devices:     []string{"port0"},
		Modules:     []string{"route"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{fibObjectType},
	})
	agent := h.AttachAgent(b, "r-bench-hosts", uint64(128*datasize.MB))
	service := route.NewRouteService(route.NewBackend(agent, cpconfig.WithDelivery(h.Deliver)), route.WithNexthopCountersDisabled())

	defaultRoute := netip.MustParsePrefix("0.0.0.0/0")
	if family.ipv6 {
		defaultRoute = netip.MustParsePrefix("::/0")
	}
	hosts := make([]FIBHost, 0, hostCount)
	for idx := range hostCount {
		hosts = append(hosts, FIBHost{
			Address: routeHostsBenchHost(family, idx),
			Nexthop: FIBNexthop{
				DstMAC: net.HardwareAddr{0x02, 0x00, 0x00, byte(idx >> 16), byte(idx >> 8), byte(idx)},
				SrcMAC: routeNextHop.SrcMAC,
				Device: "port0",
			},
		})
	}
	_, err := service.UpdateFIB(b.Context(), &routepb.UpdateFIBRequest{
		ModuleName: "bench",
		Entries:    toFIBEntries(b, []FIBEntry{{Prefix: defaultRoute, Nexthops: []FIBNexthop{routeNextHop}}}),
		Hosts:      toFIBHosts(hosts),
	})
	require.NoError(b, err)

	wirePipeline(b, h, agent, "port0", "bench")

	// Advance each stream independently so a 50/50 split still visits
	// every host, including when the host count is even.
	direct := make([][]byte, len(hosts))
	for idx, host := range hosts {
		direct[idx] = host.Address.AsSlice()
	}
	transit := make([][]byte, routeHostsBenchTransitSet)
	for idx := range transit {
		transit[idx] = routeHostsBenchTransit(family, idx).AsSlice()
	}
	type destination struct {
		addresses     [][]byte
		first, stride int
	}
	packets := buildRouteHostsBenchPackets(b, family)
	plan := make([]destination, len(packets))
	directCount := len(packets) * directPercent / 100
	for idx := range plan {
		before := idx * directPercent / 100
		if (idx+1)*directPercent/100 > before {
			plan[idx] = destination{direct, before, directCount}
		} else {
			plan[idx] = destination{transit, idx - before, len(packets) - directCount}
		}
	}
	rewrite := func(round int, frames [][]byte) {
		for idx, frame := range frames {
			target := plan[idx]
			address := target.addresses[(round*target.stride+target.first)%len(target.addresses)]
			copy(frame[family.dstOffset:], address)
		}
	}

	// Verify a complete round against the actual egress MACs before timing.
	frames := make([][]byte, len(packets))
	for idx, packet := range packets {
		frames[idx] = packet.Data()
	}
	rewrite(0, frames)
	result, err := h.HandlePackets(packets...)
	require.NoError(b, err)
	require.Len(b, result.Output, len(packets))
	hits := 0
	for _, packet := range result.Output {
		if !bytes.Equal(packet.RawData[:6], routeNextHop.DstMAC) {
			require.Less(b, hits, directCount)
			require.Equal(b, hosts[hits%len(hosts)].Nexthop.DstMAC, net.HardwareAddr(packet.RawData[:6]))
			hits++
		}
	}
	require.Equal(b, directCount, hits)

	elapsed := h.BenchRewriting(b, packets, rewrite, nativetest.BenchConfig{ResetPayload: true})
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N*len(packets)), "ns/packet")
}

// routeHostsBenchHost returns the address of the host at the index:
// 10.0.0.0/8 for IPv4 and fd00::/64 for IPv6.
func routeHostsBenchHost(family routeHostsFamily, idx int) netip.Addr {
	if family.ipv6 {
		var addr [16]byte
		addr[0] = 0xfd
		binary.BigEndian.PutUint32(addr[12:], uint32(idx))
		return netip.AddrFrom16(addr)
	}
	var addr [4]byte
	binary.BigEndian.PutUint32(addr[:], 10<<24|uint32(idx))
	return netip.AddrFrom4(addr)
}

// routeHostsBenchTransit returns the transit destination at the index,
// outside every host address: 198.18.0.0/15 for IPv4 and 2001:db8::/64 for
// IPv6.
func routeHostsBenchTransit(family routeHostsFamily, idx int) netip.Addr {
	if family.ipv6 {
		var addr [16]byte
		binary.BigEndian.PutUint32(addr[:], 0x20010db8)
		binary.BigEndian.PutUint32(addr[12:], uint32(idx))
		return netip.AddrFrom16(addr)
	}
	var addr [4]byte
	binary.BigEndian.PutUint32(addr[:], 198<<24|18<<16|uint32(idx))
	return netip.AddrFrom4(addr)
}

// buildRouteHostsBenchPackets builds the UDP packets of one round in the
// family; their destinations are placeholders each round rewrites.
func buildRouteHostsBenchPackets(tb testing.TB, family routeHostsFamily) []gopacket.Packet {
	tb.Helper()

	packets := make([]gopacket.Packet, routeHostsBenchPackets)
	for idx := range packets {
		eth := layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
			EthernetType: layers.EthernetTypeIPv4,
		}
		udp := layers.UDP{
			SrcPort: layers.UDPPort(1024 + idx),
			DstPort: 443,
		}

		var network gopacket.SerializableLayer
		if family.ipv6 {
			eth.EthernetType = layers.EthernetTypeIPv6
			ip6 := &layers.IPv6{
				Version:    6,
				HopLimit:   64,
				NextHeader: layers.IPProtocolUDP,
				SrcIP:      net.ParseIP(fmt.Sprintf("2001:db8:1::%x", idx+1)),
				DstIP:      routeHostsBenchTransit(family, idx).AsSlice(),
			}
			require.NoError(tb, udp.SetNetworkLayerForChecksum(ip6))
			network = ip6
		} else {
			ip4 := &layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolUDP,
				SrcIP:    net.IP{10, 255, 0, byte(idx + 1)},
				DstIP:    routeHostsBenchTransit(family, idx).AsSlice(),
			}
			require.NoError(tb, udp.SetNetworkLayerForChecksum(ip4))
			network = ip4
		}

		packet, err := xpacket.LayersToPacketChecked(&eth, network, &udp)
		require.NoError(tb, err)
		packets[idx] = packet
	}
	return packets
}
