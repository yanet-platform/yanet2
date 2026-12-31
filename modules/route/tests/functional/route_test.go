package route_test

import (
	"encoding/hex"
	"errors"
	"iter"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/bitset"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routeshm"
)

const (
	routeCPSize  = 16 * datasize.MB
	routeDPSize  = 4 * datasize.MB
	routeMemSize = 2 * datasize.MB
)

// FIBNexthop is a test-domain nexthop descriptor.
type FIBNexthop struct {
	DstMAC net.HardwareAddr
	SrcMAC net.HardwareAddr
	Device string
	// Counter is the per-nexthop dataplane counter name.
	//
	// applyFIB passes this straight to the backend, bypassing
	// RouteService.UpdateFIB, so nothing on this path auto-fills an empty
	// value.
	Counter string
}

// FIBEntry is a test-domain FIB prefix with associated nexthops.
type FIBEntry struct {
	Prefix   netip.Prefix
	Nexthops []FIBNexthop
}

// FIBHost is a test-domain directly connected host with its nexthop.
type FIBHost struct {
	Address netip.Addr
	Nexthop FIBNexthop
}

// routeNextHop is the shared nexthop used across single-hop tests.
//
// Packets forwarded via this hop will have their Ethernet header rewritten
// with these MACs and egress via "port0".
var routeNextHop = FIBNexthop{
	DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:01")),
	SrcMAC: xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:01")),
	Device: "port0",
}

// setupRouteHarness builds the harness, attaches a control-plane agent,
// and constructs the production route.Backend over the attached agent.
//
// The harness, agent, and backend are returned. Cleanup is wired via
// t.Cleanup in LIFO order. Pipeline wiring must follow after calling
// applyFIB, because the route module config must exist in shared memory
// before UpdatePlainDevices resolves chain module references.
func setupRouteHarness(
	tb testing.TB,
	devices ...string,
) (*nativetest.Dataplane, *nativeagent.Agent, route.Backend) {
	return setupRouteHarnessWithLimit(tb, 0, devices...)
}

// Builds a route harness with an explicit packet-lineage redirect limit.
func setupRouteHarnessWithLimit(
	tb testing.TB,
	packetRecircLimit uint16,
	devices ...string,
) (*nativetest.Dataplane, *nativeagent.Agent, route.Backend) {
	tb.Helper()

	config := nativetest.Config{
		CPMemory:          uint64(routeCPSize),
		DPMemory:          uint64(routeDPSize),
		Workers:           1,
		PacketRecircLimit: packetRecircLimit,
		Devices:           devices,
		Modules:           []string{"route"},
		ObjectTypes:       []string{fibObjectType},
	}
	h := nativetest.NewDataplane(tb, config)
	agent := h.AttachAgent(tb, "r-test", uint64(routeMemSize))

	backend := route.NewBackend(agent, cpconfig.WithDelivery(h.Deliver))
	return h, agent, backend
}

// wirePipeline wires a chain[route:configName] -> function -> pipeline -> plain
// device topology.
//
// Must be called after applyFIB so that the route module config named
// configName is already present in shared memory when the pipeline resolves
// its chain module references. Returns the device handles the caller owns
// from then on.
func wirePipeline(
	tb testing.TB,
	harness *nativetest.Dataplane,
	agent *nativeagent.Agent,
	deviceName, configName string,
) []*layout.CpDevice {
	tb.Helper()

	return harness.WireInput(tb, agent, deviceName, configName, []cpconfig.ChainModuleConfig{
		{Type: "route", Name: configName},
	})
}

func (m FIBNexthop) hardwareRoute() route.HardwareRoute {
	return route.HardwareRoute{SourceMAC: [6]byte(m.SrcMAC), DestinationMAC: [6]byte(m.DstMAC), Device: m.Device}
}

func (m FIBNexthop) native() routeshm.Nexthop {
	return routeshm.Nexthop{SrcMAC: [6]byte(m.SrcMAC), DstMAC: [6]byte(m.DstMAC), Device: m.Device, Counter: m.Counter}
}

// tableEntries expands the prefixes for direct backend tests.
func tableEntries(tb testing.TB, entries []FIBEntry) iter.Seq[routeshm.Entry] {
	tb.Helper()
	return func(yield func(routeshm.Entry) bool) {
		for _, entry := range entries {
			network, ok := xnetip.NetworkFromPrefix(entry.Prefix)
			require.True(tb, ok)
			row := routeshm.Entry{Start: entry.Prefix.Addr(), End: network.LastAddr()}
			for _, hop := range entry.Nexthops {
				row.Nexthops = append(row.Nexthops, hop.native())
			}
			if !yield(row) {
				return
			}
		}
	}
}

// tableHosts supplies uncounted hosts to the native builder.
func tableHosts(hosts []FIBHost) iter.Seq[routeshm.Host] {
	return func(yield func(routeshm.Host) bool) {
		for _, host := range hosts {
			if !yield(routeshm.Host{Address: host.Address, Nexthop: host.Nexthop.native()}) {
				return
			}
		}
	}
}

// fibRequest encodes the whole replacement at the service boundary.
func fibRequest(tb testing.TB, name string, entries []FIBEntry, hosts []FIBHost) *routefb.UpdateFIBRequest {
	tb.Helper()
	builder := routefb.NewFIBBuilder(len(entries), len(hosts))
	for _, entry := range entries {
		network, ok := xnetip.NetworkFromPrefix(entry.Prefix)
		require.True(tb, ok)
		for _, hop := range entry.Nexthops {
			builder.AddNexthop(hop.hardwareRoute(), hop.Counter)
		}
		require.NoError(tb, builder.AddEntry(entry.Prefix.Addr(), network.LastAddr()))
	}
	for _, host := range hosts {
		builder.AddHost(host.Address, host.Nexthop.hardwareRoute())
	}
	return fbtest.Receive(builder.FinishUpdate(name))
}

// deleteRequest targets a single published route module.
func deleteRequest(name string) *routefb.DeleteConfigRequest {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routefb.DeleteConfigRequestT{Name: name}).Pack(builder))
	return routefb.GetRootAsDeleteConfigRequest(builder.FinishedBytes(), 0)
}

// showRequest selects ranges and direct hosts of the requested families.
func showRequest(request routefb.ShowFIBRequestT) *routefb.ShowFIBRequest {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish(request.Pack(builder))
	return routefb.GetRootAsShowFIBRequest(builder.FinishedBytes(), 0)
}

// applyFIB publishes the initial table on a fresh harness without generating
// per-nexthop counters. Updates to a live table go through the service.
func applyFIB(tb testing.TB, backend route.Backend, name string, entries []FIBEntry, hosts ...FIBHost) route.FIBHandle {
	tb.Helper()
	var devices []string
	add := func(device string) {
		if !slices.Contains(devices, device) {
			devices = append(devices, device)
		}
	}
	for _, entry := range entries {
		for _, nexthop := range entry.Nexthops {
			add(nexthop.Device)
		}
	}
	for _, host := range hosts {
		add(host.Nexthop.Device)
	}
	module, table, err := backend.NewModule(name, devices)
	require.NoError(tb, err)
	tb.Cleanup(func() { freeTolerant(tb, module.Free) })
	fib, err := backend.NewFIB(name, table, tableEntries(tb, entries), tableHosts(hosts))
	require.NoError(tb, err)
	tb.Cleanup(func() { freeTolerant(tb, fib.Free) })
	require.NoError(tb, fib.Publish())
	require.NoError(tb, module.Publish())
	return fib
}

// freeTolerant frees a handle, accepting a refusal because a live
// configuration generation still references it: nothing in these tests
// supersedes that generation afterward, and the harness discards the
// whole shared-memory arena on its own teardown regardless.
func freeTolerant(tb testing.TB, free func() error) {
	tb.Helper()

	if err := free(); err != nil && !errors.Is(err, cpconfig.ErrStillReferenced) {
		require.NoError(tb, err)
	}
}

// testingEtherLayers returns a reusable set of Ethernet and IP layers for
// building route test packets.
func testingEtherLayers() (layers.Ethernet, layers.IPv4, layers.IPv6, layers.ICMPv4) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("10.0.0.1"),
		DstIP:    net.ParseIP("192.168.1.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      net.ParseIP("::1"),
		DstIP:      net.ParseIP("2001:db8::1"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	return eth, ip4, ip6, icmp
}

// TestRoute_IPv4_Forward verifies that an IPv4 packet destined for a known
// prefix is forwarded with Ethernet header rewritten and TTL decremented by
// one.
func TestRoute_IPv4_Forward(t *testing.T) {
	eth, ip4, _, icmp := testingEtherLayers()

	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	t.Log("Origin packet", pkt)

	prefix := netip.MustParsePrefix("192.168.1.0/24")

	h, agent, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
	})
	wirePipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "expected one forwarded packet")
	require.Empty(t, result.Drop, "expected no dropped packets")

	resultPkt := xpacket.ParseEtherPacket(result.Output[0].RawData)
	t.Log("Result packet", resultPkt)

	// Ethernet header must be rewritten with the nexthop MACs.
	ethOut := layers.Ethernet{
		SrcMAC:       routeNextHop.SrcMAC,
		DstMAC:       routeNextHop.DstMAC,
		EthernetType: layers.EthernetTypeIPv4,
	}
	// TTL must be decremented by one.
	ip4Out := ip4
	ip4Out.TTL = 63
	expectedPkt := xpacket.LayersToPacket(t, &ethOut, &ip4Out, &icmp)
	t.Log("Expected packet", expectedPkt)

	diff := cmp.Diff(
		expectedPkt.Layers(),
		resultPkt.Layers(),
		cmpopts.IgnoreUnexported(layers.ICMPv4{}),
	)
	require.Empty(t, diff)

	// Verify that the IPv4 layer parsed cleanly.
	ip4Layer := resultPkt.Layer(layers.LayerTypeIPv4)
	require.NotNil(t, ip4Layer, "IPv4 layer must be present in result")
}

// TestRoute_IPv6_Forward verifies that an IPv6 packet destined for a known
// prefix is forwarded with Ethernet header rewritten and HopLimit decremented
// by one.
func TestRoute_IPv6_Forward(t *testing.T) {
	_, _, ip6, _ := testingEtherLayers()

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv6,
	}
	icmp6 := layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
	}
	icmp6.SetNetworkLayerForChecksum(&ip6)

	pkt := xpacket.LayersToPacket(t, &eth, &ip6, &icmp6)
	t.Log("Origin packet", pkt)

	prefix := netip.MustParsePrefix("2001:db8::/32")

	h, agent, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
	})
	wirePipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "expected one forwarded packet")
	require.Empty(t, result.Drop, "expected no dropped packets")

	resultPkt := xpacket.ParseEtherPacket(result.Output[0].RawData)
	t.Log("Result packet", resultPkt)

	ethOut := layers.Ethernet{
		SrcMAC:       routeNextHop.SrcMAC,
		DstMAC:       routeNextHop.DstMAC,
		EthernetType: layers.EthernetTypeIPv6,
	}
	// HopLimit must be decremented by one.
	ip6Out := ip6
	ip6Out.HopLimit = 63
	expectedPkt := xpacket.LayersToPacket(t, &ethOut, &ip6Out, &icmp6)
	t.Log("Expected packet", expectedPkt)

	diff := cmp.Diff(
		expectedPkt.Layers(),
		resultPkt.Layers(),
		cmpopts.IgnoreUnexported(layers.IPv6{}, layers.ICMPv6{}),
	)
	require.Empty(t, diff)
}

// TestRoute_TTL_Drop verifies that IPv4 packets with TTL ≤ 1 are dropped and
// packets with TTL ≥ 2 are forwarded with the TTL decremented.
func TestRoute_TTL_Drop(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.1.0/24")

	cases := []struct {
		name            string
		ttl             uint8
		expectForwarded bool
	}{
		{name: "ttl_zero_drop", ttl: 0, expectForwarded: false},
		{name: "ttl_one_drop", ttl: 1, expectForwarded: false},
		{name: "ttl_two_forward", ttl: 2, expectForwarded: true},
		{name: "ttl_64_forward", ttl: 64, expectForwarded: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eth, ip4, _, icmp := testingEtherLayers()
			ip4.TTL = tc.ttl

			pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)

			h, agent, backend := setupRouteHarness(t, "port0")
			applyFIB(t, backend, "test", []FIBEntry{
				{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
			})
			wirePipeline(t, h, agent, "port0", "test")

			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)

			if tc.expectForwarded {
				require.Len(t, result.Output, 1, "expected forwarded packet")
				require.Empty(t, result.Drop, "expected no dropped packets")
				resultPkt := xpacket.ParseEtherPacket(result.Output[0].RawData)
				ip4Layer := resultPkt.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
				require.Equal(t, uint8(tc.ttl-1), ip4Layer.TTL)
			} else {
				require.Empty(t, result.Output, "expected no forwarded packets")
				require.Len(t, result.Drop, 1, "expected dropped packet")
			}
		})
	}
}

// TestRoute_HopLimit_Drop verifies that IPv6 packets with HopLimit ≤ 1 are
// dropped and packets with HopLimit ≥ 2 are forwarded with HopLimit
// decremented.
func TestRoute_HopLimit_Drop(t *testing.T) {
	prefix := netip.MustParsePrefix("2001:db8::/32")

	cases := []struct {
		name            string
		hopLimit        uint8
		expectForwarded bool
	}{
		{name: "hop_limit_zero_drop", hopLimit: 0, expectForwarded: false},
		{name: "hop_limit_one_drop", hopLimit: 1, expectForwarded: false},
		{name: "hop_limit_two_forward", hopLimit: 2, expectForwarded: true},
		{name: "hop_limit_64_forward", hopLimit: 64, expectForwarded: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eth := layers.Ethernet{
				SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
				DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
				EthernetType: layers.EthernetTypeIPv6,
			}
			_, _, ip6, _ := testingEtherLayers()
			ip6.HopLimit = tc.hopLimit
			icmp6 := layers.ICMPv6{
				TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
			}
			icmp6.SetNetworkLayerForChecksum(&ip6)

			pkt := xpacket.LayersToPacket(t, &eth, &ip6, &icmp6)

			h, agent, backend := setupRouteHarness(t, "port0")
			applyFIB(t, backend, "test", []FIBEntry{
				{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
			})
			wirePipeline(t, h, agent, "port0", "test")

			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)

			if tc.expectForwarded {
				require.Len(t, result.Output, 1, "expected forwarded packet")
				require.Empty(t, result.Drop, "expected no dropped packets")
				resultPkt := xpacket.ParseEtherPacket(result.Output[0].RawData)
				ip6Layer := resultPkt.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
				require.Equal(t, uint8(tc.hopLimit-1), ip6Layer.HopLimit)
			} else {
				require.Empty(t, result.Output, "expected no forwarded packets")
				require.Len(t, result.Drop, 1, "expected dropped packet")
			}
		})
	}
}

// TestRoute_NoMatch_Drop verifies that a packet whose destination address is
// not covered by any installed prefix is dropped.
func TestRoute_NoMatch_Drop(t *testing.T) {
	eth, ip4, _, icmp := testingEtherLayers()
	// Destination is not covered by any prefix in the LPM.
	ip4.DstIP = net.ParseIP("10.99.99.99")

	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	t.Log("Origin packet", pkt)

	prefix := netip.MustParsePrefix("192.168.1.0/24")

	h, agent, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
	})
	wirePipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "unrouted packet must be dropped")
	require.Len(t, result.Drop, 1, "expected exactly one dropped packet")
}

// TestRoute_NonIP_Drop verifies that non-IP Ethernet frames (e.g. ARP) are
// dropped by the route module.
func TestRoute_NonIP_Drop(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.1.0/24")

	h, agent, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
	})
	wirePipeline(t, h, agent, "port0", "test")

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("ff:ff:ff:ff:ff:ff")),
		EthernetType: layers.EthernetTypeARP,
	}
	arp := layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   eth.SrcMAC,
		SourceProtAddress: net.ParseIP("10.0.0.1").To4(),
		DstHwAddress:      net.HardwareAddr{0, 0, 0, 0, 0, 0},
		DstProtAddress:    net.ParseIP("10.0.0.2").To4(),
	}

	pkt := xpacket.LayersToPacket(t, &eth, &arp)
	t.Log("Origin packet", pkt)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "non-IP packet must be dropped")
	require.Len(t, result.Drop, 1, "expected exactly one dropped packet")
}

// TestRoute_ECMP_HashSelection verifies ECMP nexthop selection based on
// per-packet hash values.
//
// Two nexthops share one prefix. The route module scales the 32-bit packet
// hash by the nexthop count and takes the high word of the product, so a
// hash in the lower half of the 32-bit space selects hop0 and a hash in
// the upper half selects hop1.
func TestRoute_ECMP_HashSelection(t *testing.T) {
	const (
		// hashForFirstHop has the high bit clear: (0 * 2) >> 32 = 0.
		hashForFirstHop uint32 = 0
		// hashForSecondHop has the high bit set: (0x80000000 * 2) >> 32 = 1.
		hashForSecondHop uint32 = 0x80000000
	)

	hop0 := FIBNexthop{
		DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:00:00:00:01")),
		SrcMAC: xerror.Unwrap(net.ParseMAC("ca:fe:00:00:00:01")),
		Device: "port0",
	}
	hop1 := FIBNexthop{
		DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:00:00:00:02")),
		SrcMAC: xerror.Unwrap(net.ParseMAC("ca:fe:00:00:00:02")),
		Device: "port1",
	}

	prefix := netip.MustParsePrefix("192.168.1.0/24")

	h, _ := setupTwoPortFIB(t, []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{hop0, hop1}},
	})

	// Build four identical packets and inject explicit hashes: two packets
	// with a lower-half hash must hit hop0 and two with an upper-half hash
	// must hit hop1.
	eth, ip4, _, icmp := testingEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	hashes := []uint32{hashForFirstHop, hashForSecondHop, hashForFirstHop, hashForSecondHop}

	result, err := h.HandlePacketsWithHashes(hashes, pkt, pkt, pkt, pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 4, "all packets must be forwarded")
	require.Empty(t, result.Drop, "no packets should be dropped")

	// Identify which nexthop each packet used by inspecting its destination MAC.
	hop0Count, hop1Count := 0, 0
	for _, info := range result.Output {
		resultPkt := xpacket.ParseEtherPacket(info.RawData)
		ethLayer := resultPkt.Layer(layers.LayerTypeEthernet).(*layers.Ethernet)
		switch ethLayer.DstMAC.String() {
		case hop0.DstMAC.String():
			hop0Count++
		case hop1.DstMAC.String():
			hop1Count++
		}
	}
	t.Logf("ECMP distribution: hop0=%d hop1=%d", hop0Count, hop1Count)
	require.Equal(t, 2, hop0Count, "hop0 must be selected for lower-half hashes")
	require.Equal(t, 2, hop1Count, "hop1 must be selected for upper-half hashes")
}

// TestRoute_Counters verifies that the pipeline increments per-direction packet
// and byte counters correctly for both forwarded and dropped packets.
func TestRoute_Counters(t *testing.T) {
	prefix := netip.MustParsePrefix("10.0.0.0/24")

	t.Run("pass", func(t *testing.T) {
		eth, ip4, _, icmp := testingEtherLayers()
		ip4.DstIP = net.ParseIP("10.0.0.5")

		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
		pktSize := uint64(len(pkt.Data()))

		h, agent, backend := setupRouteHarness(t, "port0")
		applyFIB(t, backend, "test", []FIBEntry{
			{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
		})
		wirePipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Len(t, result.Output, 1, "expected one forwarded packet")
		require.Empty(t, result.Drop, "expected no dropped packets")

		byName := nativetest.ValueCounters(h.Counters(
			t,
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "pipeline", Value: "test"},
				{Key: "kind", Value: "pipeline"},
			},
			nil,
		))

		// The route module dispatches forwarded packets to the device output
		// queue inside the pipeline, so packet_front->output is empty at the
		// end of pipeline_ectx_process.
		//
		// The pipeline "output" counter therefore reflects packets that
		// remained in the output list — zero for a routed packet.
		//
		// The distinguishing property of a forwarded packet is that
		// drop == 0 while input == 1.
		require.Equal(t, uint64(1), byName["input"][0], "input counter must equal 1")
		require.Equal(t, uint64(0), byName["output"][0], "routed packet leaves via device queue, not pipeline output list")
		require.Equal(t, uint64(0), byName["drop"][0], "drop counter must equal 0")
		require.Equal(t, pktSize, byName["input"][1], "input_bytes must equal packet size")
		require.Equal(t, uint64(0), byName["output"][1], "output_bytes must equal 0 for device-dispatched packet")
		require.Equal(t, uint64(0), byName["drop"][1], "drop_bytes must equal 0")
		require.Equal(t, uint64(1), byName["reschedule"][0], "pipeline reschedule must equal 1 — route defers packet to output path")
		require.Equal(t, pktSize, byName["reschedule"][1], "pipeline reschedule bytes must equal packet size")

		// size-2 vector: [0] = packets, [1] = bytes.
		byDevName := nativetest.ValueCounters(h.Counters(
			t,
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		))
		require.Equal(t, uint64(1), byDevName["input_rx"][0], "device input_rx must equal 1")
		require.Equal(t, uint64(1), byDevName["input_entry"][0], "device input_entry (handler output) must equal 1")
		require.Equal(t, uint64(0), byDevName["input_tx"][0], "device input_tx (survived input handler) must equal 0")
		require.Equal(t, uint64(0), byDevName["input_drop"][0], "device input_drop must equal 0")
		require.Equal(t, uint64(1), byDevName["output_rx"][0], "device output_rx must equal 1")
		require.Equal(t, uint64(1), byDevName["output_entry"][0], "device output_entry (handler output) must equal 1")
		require.Equal(t, uint64(1), byDevName["output_tx"][0], "device output_tx (pass) must equal 1")
		require.Equal(t, uint64(0), byDevName["output_drop"][0], "device output_drop must equal 0")
		require.Equal(t, pktSize, byDevName["input_rx"][1], "device input_rx bytes must equal packet size")
		require.Equal(t, pktSize, byDevName["input_entry"][1], "device input_entry bytes must equal packet size")
		require.Equal(t, uint64(0), byDevName["input_tx"][1], "device input_tx bytes must equal 0")
		require.Equal(t, uint64(0), byDevName["input_drop"][1], "device input_drop bytes must equal 0")
		require.Equal(t, pktSize, byDevName["output_rx"][1], "device output_rx bytes must equal packet size")
		require.Equal(t, pktSize, byDevName["output_entry"][1], "device output_entry bytes must equal packet size")
		require.Equal(t, pktSize, byDevName["output_tx"][1], "device output_tx bytes (pass) must equal packet size")
		require.Equal(t, uint64(0), byDevName["output_drop"][1], "device output_drop bytes must equal 0")
		require.Equal(t, uint64(1), byDevName["input_reschedule"][0], "device input_reschedule must equal 1 — route defers packet to output path")
		require.Equal(t, uint64(0), byDevName["output_reschedule"][0], "device output_reschedule must equal 0")

		// The route module forwards a matched packet, so its own drop
		// counter stays zero (the module-level drop uses a per-module
		// delta, so it reflects only what this module dropped).
		routeModulePath := zone.ModulePosition{
			Device: "port0", Pipeline: "test", Function: "test",
			Chain: "test_chain", ModuleType: "route", ModuleName: "test",
		}
		h.RequireModuleCounter(t, routeModulePath, "rx", 1, pktSize)
		h.RequireModuleCounter(t, routeModulePath, "tx", 0, 0)
		h.RequireModuleCounter(t, routeModulePath, "drop", 0, 0)
	})

	t.Run("drop", func(t *testing.T) {
		eth, ip4, _, icmp := testingEtherLayers()
		ip4.DstIP = net.ParseIP("192.168.99.99")

		pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
		pktSize := uint64(len(pkt.Data()))

		h, agent, backend := setupRouteHarness(t, "port0")
		applyFIB(t, backend, "test", []FIBEntry{
			{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
		})
		wirePipeline(t, h, agent, "port0", "test")

		result, err := h.HandlePackets(pkt)
		require.NoError(t, err)
		require.Empty(t, result.Output, "expected no forwarded packets")
		require.Len(t, result.Drop, 1, "expected one dropped packet")

		byName := nativetest.ValueCounters(h.Counters(
			t,
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "pipeline", Value: "test"},
				{Key: "kind", Value: "pipeline"},
			},
			nil,
		))
		require.Equal(t, uint64(1), byName["input"][0], "input counter must equal 1")
		require.Equal(t, uint64(0), byName["output"][0], "output counter must equal 0")
		require.Equal(t, uint64(1), byName["drop"][0], "drop counter must equal 1")
		require.Equal(t, pktSize, byName["input"][1], "input_bytes must equal packet size")
		require.Equal(t, uint64(0), byName["output"][1], "output_bytes must equal 0")
		require.Equal(t, pktSize, byName["drop"][1], "drop_bytes must equal packet size")
		require.Equal(t, uint64(0), byName["reschedule"][0], "pipeline reschedule must equal 0")

		// size-2 vector: [0] = packets, [1] = bytes.
		byDevName := nativetest.ValueCounters(h.Counters(
			t,
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		))
		require.Equal(t, uint64(1), byDevName["input_rx"][0], "device input_rx must equal 1")
		require.Equal(t, uint64(1), byDevName["input_entry"][0], "device input_entry (handler output) must equal 1")
		require.Equal(t, uint64(0), byDevName["input_tx"][0], "device input_tx must equal 0")
		require.Equal(t, uint64(1), byDevName["input_drop"][0], "device input_drop must equal 1")
		require.Equal(t, uint64(0), byDevName["output_rx"][0], "device output_rx must equal 0 — packet never reached output handler")
		require.Equal(t, uint64(0), byDevName["output_entry"][0], "device output_entry must equal 0 — packet never reached output handler")
		require.Equal(t, uint64(0), byDevName["output_tx"][0], "device output_tx must equal 0 — packet dropped")
		require.Equal(t, uint64(0), byDevName["output_drop"][0], "device output_drop must equal 0")
		require.Equal(t, pktSize, byDevName["input_rx"][1], "device input_rx bytes must equal packet size")
		require.Equal(t, pktSize, byDevName["input_entry"][1], "device input_entry bytes must equal packet size")
		require.Equal(t, uint64(0), byDevName["input_tx"][1], "device input_tx bytes must equal 0")
		require.Equal(t, pktSize, byDevName["input_drop"][1], "device input_drop bytes must equal packet size")
		require.Equal(t, uint64(0), byDevName["output_rx"][1], "device output_rx bytes must equal 0")
		require.Equal(t, uint64(0), byDevName["output_entry"][1], "device output_entry bytes must equal 0")
		require.Equal(t, uint64(0), byDevName["output_tx"][1], "device output_tx bytes must equal 0")
		require.Equal(t, uint64(0), byDevName["output_drop"][1], "device output_drop bytes must equal 0")
		require.Equal(t, uint64(0), byDevName["input_reschedule"][0], "device input_reschedule must equal 0")
		require.Equal(t, uint64(0), byDevName["output_reschedule"][0], "device output_reschedule must equal 0")

		// The route module drops an unmatched packet itself, so its own
		// drop counter records it (rx in, drop out, tx stays zero).
		routeModulePath := zone.ModulePosition{
			Device: "port0", Pipeline: "test", Function: "test",
			Chain: "test_chain", ModuleType: "route", ModuleName: "test",
		}
		h.RequireModuleCounter(t, routeModulePath, "rx", 1, pktSize)
		h.RequireModuleCounter(t, routeModulePath, "tx", 0, 0)
		h.RequireModuleCounter(t, routeModulePath, "drop", 1, pktSize)
	})
}

// TestRoute_DeviceTranslation_Drop verifies that a route referencing an
// unregistered output device causes the packet to be dropped.
//
// When a nexthop names a device ("phantom") that is not registered as a
// cp_device, the mc_index slot for that module-device stays at the sentinel
// value (-1).
//
// The route handler calls module_ectx_encode_device which returns the
// sentinel, then drops the packet.
func TestRoute_DeviceTranslation_Drop(t *testing.T) {
	eth, ip4, _, icmp := testingEtherLayers()
	pkt := xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
	t.Log("Origin packet", pkt)

	prefix := netip.MustParsePrefix("192.168.1.0/24")

	// The nexthop references "phantom" — a device name that will never
	// appear in UpdatePlainDevices, leaving mc_index at the sentinel.
	phantomHop := FIBNexthop{
		DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:00:00:00:ff")),
		SrcMAC: xerror.Unwrap(net.ParseMAC("ca:fe:00:00:00:ff")),
		Device: "phantom",
	}

	h, agent, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{phantomHop}},
	})

	// Wire only "port0" through UpdatePlainDevices.
	//
	// The "phantom" device referenced by the nexthop has no matching
	// cp_device, so its mc_index slot remains at the sentinel (-1) after
	// the link step.
	wirePipeline(t, h, agent, "port0", "test")

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output, "packet with unregistered device must be dropped")
	require.Len(t, result.Drop, 1, "expected exactly one dropped packet")
}

// verifies that equal-length TTL updates can use the full redirect budget
// before the target entry accounts the drop.
func Test_Route_OutputSelfLoopStopsAtTotalLimit(t *testing.T) {
	h, agent, backend := setupRouteHarnessWithLimit(t, 5, "port0")
	applyFIB(t, backend, "loop", []FIBEntry{{
		Prefix:   netip.MustParsePrefix("10.0.0.0/24"),
		Nexthops: []FIBNexthop{routeNextHop},
	}})
	require.NoError(t, h.UpdateFunction(cpconfig.FunctionConfig{
		Name: "loop",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name: "loop_chain",
				Modules: []cpconfig.ChainModuleConfig{{
					Type: "route",
					Name: "loop",
				}},
			},
		}},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      "loop",
		Functions: []string{"loop"},
	}))
	require.NoError(t, h.UpdatePipeline(cpconfig.PipelineConfig{
		Name:      "feeder",
		Functions: []string{"loop"},
	}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "feeder", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "loop", Weight: 1}},
	})

	packet := buildRouteIPv4Packet(t, "10.0.0.5", 64)
	packetSize := uint64(len(packet.Data()))
	result, err := h.HandlePackets(packet)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	deviceCounters := nativetest.ValueCounters(
		h.Counters(
			t,
			[]zone.CounterTag{
				{Key: "device", Value: "port0"},
				{Key: "kind", Value: "device"},
			},
			nil,
		),
	)
	require.Equal(
		t,
		[]uint64{1, packetSize},
		deviceCounters["output_recirc_drop"],
	)
	require.Equal(t, []uint64{5, 5 * packetSize}, deviceCounters["output_rx"])
}

// routeCounterNames lists every per-outcome counter every route module
// registers.
//
// TestRoute_PerOutcomeCounters asserts the target counter for each outcome
// moved by exactly one packet while every sibling stayed at zero.
var routeCounterNames = []string{
	"route_forwarded_v4",
	"route_forwarded_v6",
	"route_drop_no_route_v4",
	"route_drop_no_route_v6",
	"route_drop_ttl_expired_v4",
	"route_drop_ttl_expired_v6",
	"route_drop_non_ip",
	"route_drop_empty_route_list_v4",
	"route_drop_empty_route_list_v6",
	"route_drop_device_unresolved_v4",
	"route_drop_device_unresolved_v6",
}

// buildRouteIPv4Packet builds an ICMPv4 echo-request Ethernet frame with the
// given destination address and TTL.
func buildRouteIPv4Packet(t *testing.T, dstIP string, ttl uint8) gopacket.Packet {
	t.Helper()

	eth, ip4, _, icmp := testingEtherLayers()
	ip4.DstIP = net.ParseIP(dstIP)
	ip4.TTL = ttl
	return xpacket.LayersToPacket(t, &eth, &ip4, &icmp)
}

// buildRouteIPv6Packet builds an ICMPv6 echo-request Ethernet frame with the
// given destination address and hop limit.
func buildRouteIPv6Packet(t *testing.T, dstIP string, hopLimit uint8) gopacket.Packet {
	t.Helper()

	_, _, ip6, _ := testingEtherLayers()
	ip6.DstIP = net.ParseIP(dstIP)
	ip6.HopLimit = hopLimit
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv6,
	}
	icmp6 := layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
	}
	icmp6.SetNetworkLayerForChecksum(&ip6)
	return xpacket.LayersToPacket(t, &eth, &ip6, &icmp6)
}

// buildRouteARPPacket builds a non-IP (ARP) Ethernet frame.
func buildRouteARPPacket(t *testing.T) gopacket.Packet {
	t.Helper()

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("ff:ff:ff:ff:ff:ff")),
		EthernetType: layers.EthernetTypeARP,
	}
	arp := layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   eth.SrcMAC,
		SourceProtAddress: net.ParseIP("10.0.0.1").To4(),
		DstHwAddress:      net.HardwareAddr{0, 0, 0, 0, 0, 0},
		DstProtAddress:    net.ParseIP("10.0.0.2").To4(),
	}
	return xpacket.LayersToPacket(t, &eth, &arp)
}

// TestRoute_PerOutcomeCounters verifies the full dataplane counter chain for
// each reachable route outcome.
//
// A matching packet flows through route_handle_packets, increments the real
// per-outcome counter_storage slot, and is read back under the exact registered
// name via DPConfig.ModuleCounters. For every case the target counter must move
// by exactly one packet and the injected byte length, while every sibling
// per-outcome counter stays at zero — proving both non-vacuity (the asserted
// byte count is the real frame length, not merely > 0) and cross-counter
// isolation.
//
// Two of the eleven counters are intentionally uncovered:
// route_drop_empty_route_list_{v4,v6} is unreachable because the backend skips
// prefixes with no nexthops, so no packet can ever reach that outcome.
func TestRoute_PerOutcomeCounters(t *testing.T) {
	// The phantomNextHop name refers to a device that is never wired via
	// UpdatePlainDevices, leaving mc_index at the sentinel (-1) so
	// module_ectx_encode_device fails and the packet is dropped — the same
	// construction as TestRoute_DeviceTranslation_Drop.
	phantomNextHop := FIBNexthop{
		DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:00:00:00:ff")),
		SrcMAC: xerror.Unwrap(net.ParseMAC("ca:fe:00:00:00:ff")),
		Device: "phantom",
	}

	// FIB installed so matching packets reach a nexthop. A TTL check fires
	// before the lookup, so ttl-expired cases still target a real prefix.
	fib := []FIBEntry{
		{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{routeNextHop}},
		{Prefix: netip.MustParsePrefix("2001:db8::/32"), Nexthops: []FIBNexthop{routeNextHop}},
		{Prefix: netip.MustParsePrefix("172.16.0.0/24"), Nexthops: []FIBNexthop{phantomNextHop}},
		{Prefix: netip.MustParsePrefix("2001:db8:beef::/32"), Nexthops: []FIBNexthop{phantomNextHop}},
	}

	cases := []struct {
		name          string
		packet        func(t *testing.T) gopacket.Packet
		wantCounter   string
		wantForwarded bool
	}{
		{
			name:          "forwarded_v4",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv4Packet(t, "10.0.0.5", 64) },
			wantCounter:   "route_forwarded_v4",
			wantForwarded: true,
		},
		{
			name:          "forwarded_v6",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv6Packet(t, "2001:db8::1", 64) },
			wantCounter:   "route_forwarded_v6",
			wantForwarded: true,
		},
		{
			name:          "ttl_expired_v4",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv4Packet(t, "10.0.0.5", 1) },
			wantCounter:   "route_drop_ttl_expired_v4",
			wantForwarded: false,
		},
		{
			name:          "ttl_expired_v6",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv6Packet(t, "2001:db8::1", 1) },
			wantCounter:   "route_drop_ttl_expired_v6",
			wantForwarded: false,
		},
		{
			name:          "no_route_v4",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv4Packet(t, "10.99.99.99", 64) },
			wantCounter:   "route_drop_no_route_v4",
			wantForwarded: false,
		},
		{
			name:          "no_route_v6",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv6Packet(t, "2002::1", 64) },
			wantCounter:   "route_drop_no_route_v6",
			wantForwarded: false,
		},
		{
			name:          "non_ip",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteARPPacket(t) },
			wantCounter:   "route_drop_non_ip",
			wantForwarded: false,
		},
		{
			name:          "device_unresolved_v4",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv4Packet(t, "172.16.0.5", 64) },
			wantCounter:   "route_drop_device_unresolved_v4",
			wantForwarded: false,
		},
		{
			name:          "device_unresolved_v6",
			packet:        func(t *testing.T) gopacket.Packet { return buildRouteIPv6Packet(t, "2001:db8:beef::1", 64) },
			wantCounter:   "route_drop_device_unresolved_v6",
			wantForwarded: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkt := tc.packet(t)
			pktSize := uint64(len(pkt.Data()))

			h, agent, backend := setupRouteHarness(t, "port0")
			applyFIB(t, backend, "test", fib)
			wirePipeline(t, h, agent, "port0", "test")

			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			if tc.wantForwarded {
				require.Len(t, result.Output, 1, "expected one forwarded packet")
				require.Empty(t, result.Drop, "expected no dropped packets")
			} else {
				require.Empty(t, result.Output, "expected no forwarded packets")
				require.Len(t, result.Drop, 1, "expected one dropped packet")
			}

			path := zone.ModulePosition{
				Device: "port0", Pipeline: "test", Function: "test",
				Chain: "test_chain", ModuleType: "route", ModuleName: "test",
			}

			for _, name := range routeCounterNames {
				if name == tc.wantCounter {
					h.RequireModuleCounter(t, path, name, 1, pktSize)
				} else {
					h.RequireModuleCounter(t, path, name, 0, 0)
				}
			}
		})
	}
}

// TestRoute_NexthopCounter verifies that a nexthop carrying an explicit
// counter name reaches the shared-memory counter registry: a matching packet
// increments the named counter by exactly one packet and its own byte
// length.
func TestRoute_NexthopCounter(t *testing.T) {
	const counterName = "nexthop_port0_deadbeef0001"

	countedHop := FIBNexthop{
		DstMAC:  xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:01")),
		SrcMAC:  xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:01")),
		Device:  "port0",
		Counter: counterName,
	}

	h, agent, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{countedHop}},
	})
	wirePipeline(t, h, agent, "port0", "test")

	pkt := buildRouteIPv4Packet(t, "10.0.0.5", 64)
	pktSize := uint64(len(pkt.Data()))

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "expected one forwarded packet")
	require.Empty(t, result.Drop, "expected no dropped packets")

	path := zone.ModulePosition{
		Device: "port0", Pipeline: "test", Function: "test",
		Chain: "test_chain", ModuleType: "route", ModuleName: "test",
	}
	requireNexthopCounter(t, h, path, counterName, 1, pktSize)

	// Close the round trip: ShowFIB's DumpFIB path must resolve the same
	// name back out of the shared-memory counter registry, not just accept it
	// on write.
	fib, err := backend.DumpFIB("test")
	require.NoError(t, err)
	require.Len(t, fib.Entries, 1)
	require.Len(t, fib.Entries[0].Nexthops, 1)
	require.Equal(t, counterName, fib.Entries[0].Nexthops[0].Counter)
}

// TestRoute_ECMPSameIdentitySameCounterDedupesToOneMember verifies that
// listing the same (src_mac, dst_mac, device) nexthop twice under the same
// counter name resolves to a single route-list member, not two.
//
// A duplicated member takes 2/N of the ECMP hash space instead of 1/N: this
// exercises the real backend.NewFIB dedup against shared memory and
// inspects the resulting nexthop set via DumpFIB, since a fake backend
// cannot observe route-list membership at all.
func TestRoute_ECMPSameIdentitySameCounterDedupesToOneMember(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.4.0/24")
	hop := FIBNexthop{
		DstMAC:  xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:04")),
		SrcMAC:  xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:04")),
		Device:  "port0",
		Counter: "nexthop_dup",
	}

	_, _, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{hop, hop}},
	})

	fib, err := backend.DumpFIB("test")
	require.NoError(t, err)
	require.Len(t, fib.Entries, 1)
	require.Len(t, fib.Entries[0].Nexthops, 1, "a duplicated hardware route must collapse to one route-list member")
}

// TestRoute_ECMPDistinctSourceMACRemainsSeparate verifies that two nexthops
// sharing a destination MAC and device but differing in source MAC remain
// distinct route-list members, since source MAC is part of the forwarding
// identity.
func TestRoute_ECMPDistinctSourceMACRemainsSeparate(t *testing.T) {
	prefix := netip.MustParsePrefix("192.168.5.0/24")
	dstMAC := xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:05"))
	hopA := FIBNexthop{
		DstMAC:  dstMAC,
		SrcMAC:  xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:05")),
		Device:  "port0",
		Counter: "nexthop_a",
	}
	hopB := FIBNexthop{
		DstMAC:  dstMAC,
		SrcMAC:  xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:06")),
		Device:  "port0",
		Counter: "nexthop_b",
	}

	_, _, backend := setupRouteHarness(t, "port0")
	applyFIB(t, backend, "test", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{hopA, hopB}},
	})

	fib, err := backend.DumpFIB("test")
	require.NoError(t, err)
	require.Len(t, fib.Entries, 1)
	require.Len(t, fib.Entries[0].Nexthops, 2, "nexthops differing only in src_mac must remain distinct routes")
}

// Test_UpdateFIB_MoreThan1024DistinctNexthops verifies that a FIB with more
// distinct nexthops than one config can index is refused, not panicked on.
//
// Thirty refusals in a row on the 2 MB agent arena prove every refused
// object is freed, since a leaked one would exhaust the arena. The fake
// backend never builds the route-list key, so this runs on the real one.
func Test_UpdateFIB_MoreThan1024DistinctNexthops(t *testing.T) {
	const nexthopCount = bitset.MaxBits + 1

	_, _, backend := setupRouteHarness(t, "port0")

	entries := make([]FIBEntry, 0, nexthopCount)
	for idx := range nexthopCount {
		entries = append(entries, FIBEntry{
			Prefix: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, byte(idx >> 8), byte(idx)}), 32),
			Nexthops: []FIBNexthop{{
				DstMAC: net.HardwareAddr{0xde, 0xad, 0xbe, 0xef, byte(idx >> 8), byte(idx)},
				SrcMAC: routeNextHop.SrcMAC,
				Device: "port0",
			}},
		})
	}

	for range 30 {
		_, err := backend.NewFIB("cfg", []string{"port0"}, tableEntries(t, entries), nil)
		require.ErrorIs(t, err, route.ErrTooManyNexthops)
	}

	applyFIB(t, backend, "cfg", entries[:bitset.MaxBits])
	fib, err := backend.DumpFIB("cfg")
	require.NoError(t, err)
	require.Len(t, fib.Entries, bitset.MaxBits)
}

// TestUpdateFIB_EmptyNexthopEntryDoesNotDisplaceEarlierEntry verifies the
// UpdateFIBRequest doc comment's claim that an entry with no nexthops is
// skipped rather than overwriting an earlier overlapping entry.
//
// It exercises the real backend.NewFIB against shared memory, since
// the fake backend used by the unit tests in modules/route/controlplane
// only records the entries handed to it and cannot observe the
// dataplane-visible skip.
func TestUpdateFIB_EmptyNexthopEntryDoesNotDisplaceEarlierEntry(t *testing.T) {
	prefix := netip.MustParsePrefix("10.0.0.0/24")

	_, _, backend := setupRouteHarness(t, "port0")

	applyFIB(t, backend, "cfg", []FIBEntry{
		{Prefix: prefix, Nexthops: []FIBNexthop{routeNextHop}},
		// Later entry covers the same range but carries no nexthops, so
		// it must be skipped rather than blackholing or removing the
		// earlier entry's route.
		{Prefix: prefix},
	})

	fib, err := backend.DumpFIB("cfg")
	require.NoError(t, err)

	require.Len(t, fib.Entries, 1, "expected the earlier nexthop-bearing entry to survive alone")
	require.Len(t, fib.Entries[0].Nexthops, 1)
	require.Equal(t, "port0", fib.Entries[0].Nexthops[0].Device)
	require.Empty(t, fib.Entries[0].Nexthops[0].Counter, "uncounted nexthop must round-trip as empty, not a stale or garbage name")
}

// scrapedNexthops returns the "counter" label value of every
// route_nexthop_packets series a scrape with the tags reports.
func scrapedNexthops(t *testing.T, service *route.RouteService, tags ...metrics.Label) []string {
	t.Helper()
	all, err := service.Metrics(tags...)
	require.NoError(t, err)
	var names []string
	for _, metric := range all {
		if metric.Name != "route_nexthop_packets" {
			continue
		}
		for _, label := range metric.Labels {
			if label.Name == "counter" {
				names = append(names, label.Value)
			}
		}
	}
	return names
}

// TestUpdateFIB_ShadowedNexthopCounterExcludedFromMetrics verifies that a
// nexthop entirely shadowed by a later, overlapping entry never surfaces a
// route_nexthop_* series, while the surviving nexthop's series does.
//
// It goes through RouteService.UpdateFIB and Metrics with the real backend:
// only the real LPM resolves the overlap, and only the real read selects
// names. A tag naming the shadowed nexthop's counter or one the module
// counts elsewhere reads none.
func TestUpdateFIB_ShadowedNexthopCounterExcludedFromMetrics(t *testing.T) {
	shadowedHop := FIBNexthop{
		DstMAC:  xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:07")),
		SrcMAC:  xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:07")),
		Device:  "port0",
		Counter: "nexthop_shadowed",
	}
	survivingHop := FIBNexthop{
		DstMAC:  xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:08")),
		SrcMAC:  xerror.Unwrap(net.ParseMAC("ca:fe:ba:be:00:08")),
		Device:  "port0",
		Counter: "nexthop_surviving",
	}

	h, agent, backend := setupRouteHarness(t, "port0")
	service := route.NewRouteService(backend)

	_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", []FIBEntry{
		{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{shadowedHop}},
		// Applied later, so it wins the whole range above plus more.
		{Prefix: netip.MustParsePrefix("10.0.0.0/23"), Nexthops: []FIBNexthop{survivingHop}},
	}, nil))
	require.NoError(t, err)

	wirePipeline(t, h, agent, "port0", "test")

	require.Equal(t, []string{"nexthop_surviving"}, scrapedNexthops(t, service))
	require.Equal(t, []string{"nexthop_surviving"}, scrapedNexthops(t, service, metrics.Label{Name: "counter", Value: "nexthop_surviving"}))
	for _, name := range []string{"nexthop_shadowed", "route_forwarded_v4"} {
		require.Empty(t, scrapedNexthops(t, service, metrics.Label{Name: "counter", Value: name}))
	}
}

// Test_RouteService_Metrics_FollowPublishedTable verifies that a scrape
// between an update's publication and the service's own record of it
// reports the nexthops of the published table and none it replaced.
func Test_RouteService_Metrics_FollowPublishedTable(t *testing.T) {
	replaced, published := routeNextHop, hostHop
	replaced.Counter = "nexthop_replaced"
	published.Counter = "nexthop_published"
	published.Device = replaced.Device
	entry := func(nexthop FIBNexthop) []FIBEntry {
		return []FIBEntry{{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{nexthop}}}
	}

	h, agent, backend := setupRouteHarness(t, "port0")
	service := route.NewRouteService(backend)
	_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", entry(replaced), nil))
	require.NoError(t, err)
	wirePipeline(t, h, agent, "port0", "test")
	require.Equal(t, []string{"nexthop_replaced"}, scrapedNexthops(t, service))

	fib, err := backend.NewFIB("test", []string{"", "port0"}, tableEntries(t, entry(published)), tableHosts(nil))
	require.NoError(t, err)
	t.Cleanup(func() { freeTolerant(t, fib.Free) })
	require.NoError(t, fib.Publish())

	require.Equal(t, []string{"nexthop_published"}, scrapedNexthops(t, service))
}

// nexthopCounterPrefix mirrors the unexported prefix constant in service.go
// without depending on it, so the generated-name check and the disabled
// arm's "no per-nexthop counter registered" check cannot drift apart.
const nexthopCounterPrefix = "nexthop_"

// fibObjectType mirrors the unexported object-type constant in mod.go: the
// table object a config's module links is always published under the
// config's own name, of this type.
const fibObjectType = "route_fib"

// nexthopCounters reads the route module's per-nexthop counters at the
// given path off its link to the "route_fib" object of the same name, from
// the current generation, optionally filtered by name.
//
// A table that counts no nexthop links no counters, so the read has
// nothing to report.
func nexthopCounters(tb testing.TB, harness *nativetest.Dataplane, path zone.ModulePosition, names []string) []zone.Counter {
	tb.Helper()

	generation, err := harness.Instance().Pin()
	require.NoError(tb, err)
	defer generation.Release()

	counters, err := generation.ModuleObjectLinkCounters(path, fibObjectType, path.ModuleName, names)
	require.NoError(tb, err)
	return counters
}

// requireNexthopCounter asserts that the named per-nexthop counter at the
// given path holds wantPackets and wantBytes.
//
// The counter is expected to be size 2: [packets, bytes]. Reads worker 0.
func requireNexthopCounter(
	tb testing.TB,
	harness *nativetest.Dataplane,
	path zone.ModulePosition,
	counterName string,
	wantPackets, wantBytes uint64,
) {
	tb.Helper()

	counters := nexthopCounters(tb, harness, path, []string{counterName})

	byName := nativetest.ValueCounters(counters)

	vals, ok := byName[counterName]
	require.True(tb, ok, "counter %q not found in nexthop counters", counterName)
	require.GreaterOrEqual(tb, len(vals), 2, "counter %q must have at least two values (packets, bytes)", counterName)
	require.Equal(tb, wantPackets, vals[0], "counter %q packet count mismatch", counterName)
	require.Equal(tb, wantBytes, vals[1], "counter %q byte count mismatch", counterName)
}

// nexthopCounterNames computes the per-nexthop counter names a counted arm
// must materialize for fib, deduplicated since several nexthops can share
// a (device, DstMAC) pair.
//
// A renamed materializer in service.go still gets caught by a name mismatch.
func nexthopCounterNames(fib []FIBEntry) []string {
	seen := map[string]bool{}
	names := make([]string, 0)
	for _, entry := range fib {
		for _, nexthop := range entry.Nexthops {
			name := nexthopCounterPrefix + nexthop.Device + "_" + hex.EncodeToString(nexthop.DstMAC)
			if seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// applyRouteForwardArm pushes fib through service.UpdateFIB under module
// name "arms" and wires the pipeline topology on top of it.
//
// Shared by both counter arms so their only difference is the service's
// nexthop-counter option.
func applyRouteForwardArm(
	t *testing.T,
	harness *nativetest.Dataplane,
	service *route.RouteService,
	agent *nativeagent.Agent,
	fib []FIBEntry,
) {
	t.Helper()

	_, err := service.UpdateFIB(t.Context(), fibRequest(t, "arms", fib, nil))
	require.NoError(t, err)

	wirePipeline(t, harness, agent, "port0", "arms")
}

// requireCounterModesDistinct guards the table this test derives its own
// expectations from: it fails if modes collapses to one kind instead of
// covering both.
//
// The test's assertions branch on the same mode.disabled field the service
// wiring branches on, so a table with only counted rows or only disabled
// rows would pass every sub-test while asserting nothing about the arm the
// row name claims to be.
func requireCounterModesDistinct(t *testing.T, modes []routeForwardCounterMode) {
	t.Helper()

	var haveCounted, haveDisabled bool
	for _, mode := range modes {
		if mode.disabled {
			haveDisabled = true
		} else {
			haveCounted = true
		}
	}
	require.True(t, haveCounted, "the counter axis must keep a counted mode")
	require.True(t, haveDisabled, "the counter axis must keep a disabled mode")
}

// TestRoute_NexthopCounterArms verifies that BenchmarkRouteForward's two
// counter modes exercise genuinely distinct dataplane paths.
//
// It ranges over routeForwardCounterModes, the same table the benchmark
// builds its arms from: the counted mode must materialize and increment a
// per-nexthop counter for every packet forwarded, and the disabled mode
// must never register one.
func TestRoute_NexthopCounterArms(t *testing.T) {
	requireCounterModesDistinct(t, routeForwardCounterModes)
	require.NotEmpty(t, routeForwardShapes, "the shape table must keep at least one shape")

	path := zone.ModulePosition{
		Device: "port0", Pipeline: "arms", Function: "arms",
		Chain: "arms_chain", ModuleType: "route", ModuleName: "arms",
	}

	for _, shape := range routeForwardShapes {
		t.Run(shape.name, func(t *testing.T) {
			fib := buildRouteForwardFIB(shape)
			names := nexthopCounterNames(fib)
			require.NotEmpty(t, names, "shape must materialize at least one nexthop counter name")

			for _, mode := range routeForwardCounterModes {
				t.Run(mode.name, func(t *testing.T) {
					h, agent, backend := setupRouteHarness(t, "port0")
					service := route.NewRouteService(backend, mode.serviceOptions()...)
					applyRouteForwardArm(t, h, service, agent, fib)

					packets := buildRouteForwardPackets(t)
					result, err := h.HandlePackets(packets...)
					require.NoError(t, err)
					require.Len(t, result.Output, len(packets), "all packets must be forwarded")
					require.Empty(t, result.Drop)

					if mode.disabled {
						// Unfiltered on purpose: a filtered query would only
						// prove the *expected* names are absent, not that no
						// per-nexthop counter exists under any name.
						for _, counter := range nexthopCounters(t, h, path, nil) {
							require.False(t, strings.HasPrefix(counter.Name, nexthopCounterPrefix),
								"disabled arm must register no per-nexthop counter, found %q", counter.Name)
						}
						return
					}

					// Positive control for the disabled arm's unfiltered
					// query above: asserts the unfiltered result is a
					// superset of names, so a nil sentinel that degraded to a
					// filter excluding per-nexthop counters fails here.
					unfiltered := nexthopCounters(t, h, path, nil)
					unfilteredNames := make(map[string]bool, len(unfiltered))
					for _, counter := range unfiltered {
						unfilteredNames[counter.Name] = true
					}
					for _, name := range names {
						require.True(t, unfilteredNames[name],
							"unfiltered query must include per-nexthop counter %q", name)
					}

					counters := nexthopCounters(t, h, path, names)

					var wantBytes uint64
					for _, packet := range packets {
						wantBytes += uint64(len(packet.Data()))
					}

					byName := map[string][]uint64{}
					for _, counter := range counters {
						require.NotEmpty(t, counter.Values)
						_, dup := byName[counter.Name]
						require.False(t, dup, "counter name %q must not repeat in the query result", counter.Name)
						byName[counter.Name] = counter.Values[0]
					}

					var gotPackets, gotBytes uint64
					for _, name := range names {
						values, ok := byName[name]
						require.True(t, ok, "materialized counter %q must be registered", name)
						require.GreaterOrEqual(t, len(values), 2, "counter %q must have at least two values (packets, bytes)", name)
						gotPackets += values[0]
						gotBytes += values[1]
					}
					require.Equal(t, uint64(len(packets)), gotPackets, "per-nexthop counters must sum to every forwarded packet")
					require.Equal(t, wantBytes, gotBytes, "per-nexthop counters must sum to every forwarded byte")
				})
			}
		})
	}
}

// requireForwardedVia verifies that the harness forwards an IPv4 packet to
// the destination through the nexthop of the destination MAC.
func requireForwardedVia(t *testing.T, h *nativetest.Dataplane, dstIP string, dstMAC net.HardwareAddr) {
	t.Helper()

	result, err := h.HandlePackets(buildRouteIPv4Packet(t, dstIP, 64))
	require.NoError(t, err)
	require.Empty(t, result.Drop, "a packet to %s must not drop", dstIP)
	require.Len(t, result.Output, 1, "a packet to %s must be forwarded", dstIP)
	eth := xpacket.ParseEtherPacket(result.Output[0].RawData).Layer(layers.LayerTypeEthernet).(*layers.Ethernet)
	require.Equal(t, dstMAC, eth.DstMAC, "the nexthop a packet to %s leaves through", dstIP)
}

// attachRouteService attaches a native agent of the name to the harness's
// instance and returns a route service publishing through it to the
// harness's workers under the options.
//
// A second attach under one name supersedes the first, as a restarted
// control plane does.
func attachRouteService(
	t *testing.T,
	h *nativetest.Dataplane,
	instance *zone.Instance,
	name string,
	options ...cpconfig.UpdateOption,
) (*route.RouteService, *nativeagent.Agent) {
	t.Helper()

	owner, err := nativeagent.Attach(instance, name, uint64(routeMemSize))
	require.NoError(t, err)
	options = append(options, cpconfig.WithDelivery(h.Deliver))
	return route.NewRouteService(route.NewBackend(owner, options...)), owner
}

// Test_RouteService_UpdateFIB_ReportsRefusalStatuses verifies that an
// update the real backend refuses reports the status of the refusal's
// kind and leaves the published table forwarding.
//
// An over-long counter name and more distinct nexthops than a table
// indexes are invalid arguments; exhausted agent memory is a resource
// exhausted. Each refused update gives the agent back every byte.
func Test_RouteService_UpdateFIB_ReportsRefusalStatuses(t *testing.T) {
	tooMany := make([]FIBEntry, 0, bitset.MaxBits+1)
	for idx := range bitset.MaxBits + 1 {
		tooMany = append(tooMany, FIBEntry{
			Prefix: netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 1, byte(idx >> 8), byte(idx)}), 32),
			Nexthops: []FIBNexthop{{
				DstMAC: net.HardwareAddr{0xde, 0xad, 0xbe, 0xef, byte(idx >> 8), byte(idx)},
				SrcMAC: routeNextHop.SrcMAC,
				Device: "port0",
			}},
		})
	}
	overlong := routeNextHop
	overlong.Counter = nexthopCounterPrefix + strings.Repeat("c", len(layout.Counter{}.Name))

	cases := []struct {
		name    string
		entries []FIBEntry
		hosts   []FIBHost
		exhaust bool
		code    codes.Code
	}{
		{
			name:    "over-long counter name",
			entries: []FIBEntry{{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{overlong}}},
			code:    codes.InvalidArgument,
		},
		{
			name:    "more distinct nexthops than a table indexes",
			entries: tooMany,
			code:    codes.InvalidArgument,
		},
		{
			name: "duplicate host address",
			hosts: []FIBHost{
				{Address: netip.MustParseAddr("10.0.0.5"), Nexthop: routeNextHop},
				{Address: netip.MustParseAddr("10.0.0.5"), Nexthop: hostHop},
			},
			code: codes.InvalidArgument,
		},
		{
			name:    "agent memory exhausted",
			entries: []FIBEntry{{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{routeNextHop}}},
			exhaust: true,
			code:    codes.ResourceExhausted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, agent, backend := setupRouteHarness(t, "port0")
			service := route.NewRouteService(backend)
			_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", []FIBEntry{{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{routeNextHop}}}, nil))
			require.NoError(t, err)
			wirePipeline(t, h, agent, "port0", "test")
			free := agent.FreeSize()

			restore := func() {}
			if tc.exhaust {
				restore = nativetest.LeaveOnly(t, &agent.Agent.BlockAllocator)
			}
			_, err = service.UpdateFIB(t.Context(), fibRequest(t, "test", tc.entries, tc.hosts))
			restore()

			require.Equal(t, tc.code, status.Code(err), "%v", err)
			require.Equal(t, free, agent.FreeSize(), "the agent's free bytes")
			requireForwardedVia(t, h, "10.0.0.5", routeNextHop.DstMAC)
		})
	}
}

// Test_RouteService_DeleteConfig_RefusedWhileChained verifies that a
// config a chain runs refuses deletion as a failed precondition and keeps
// forwarding, and that once no chain runs it, it is deleted.
func Test_RouteService_DeleteConfig_RefusedWhileChained(t *testing.T) {
	h, agent, backend := setupRouteHarness(t, "port0")
	service := route.NewRouteService(backend)
	_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", []FIBEntry{{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{routeNextHop}}}, nil))
	require.NoError(t, err)
	wirePipeline(t, h, agent, "port0", "test")
	remove := deleteRequest("test")
	show := fbtest.Receive(routefb.NewShowFIBRequest("test"))

	_, err = service.DeleteConfig(t.Context(), remove)

	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	_, err = service.ShowFIB(t.Context(), show)
	require.NoError(t, err, "the refused delete keeps the config")
	requireForwardedVia(t, h, "10.0.0.5", routeNextHop.DstMAC)

	unwireRouteInput(t, h, agent, "port0", "test")
	_, err = service.DeleteConfig(t.Context(), remove)
	require.NoError(t, err, "delete once unchained")
	_, err = service.ShowFIB(t.Context(), show)
	require.Equal(t, codes.NotFound, status.Code(err), "%v", err)
}

// Test_RouteService_ShowFIB_ReadsMaximalRanges verifies that the service
// shows a published table as maximal runs of one nexthop set, IPv4 first,
// and measures its gauges by the same walk.
//
// Adjacent prefixes of one set merge across the tree's pages, a nested
// more-specific prefix splits its covering one in three, and an address
// no prefix maps parts runs of one set.
func Test_RouteService_ShowFIB_ReadsMaximalRanges(t *testing.T) {
	hopA := FIBNexthop{DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:0a")), SrcMAC: routeNextHop.SrcMAC, Device: "port0"}
	hopB := FIBNexthop{DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:0b")), SrcMAC: routeNextHop.SrcMAC, Device: "port0"}
	_, _, backend := setupRouteHarness(t, "port0")
	service := route.NewRouteService(backend)
	_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", []FIBEntry{
		{Prefix: netip.MustParsePrefix("2001:db8::/64"), Nexthops: []FIBNexthop{hopB}},
		{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{hopA}},
		{Prefix: netip.MustParsePrefix("10.0.1.0/24"), Nexthops: []FIBNexthop{hopA}},
		{Prefix: netip.MustParsePrefix("10.1.0.0/16"), Nexthops: []FIBNexthop{hopA}},
		{Prefix: netip.MustParsePrefix("10.1.5.0/24"), Nexthops: []FIBNexthop{hopB}},
	}, nil))
	require.NoError(t, err)

	response, err := service.ShowFIB(t.Context(), fbtest.Receive(routefb.NewShowFIBRequest("test")))

	require.NoError(t, err)
	var ranges []string
	view := fbtest.Receive(response)
	var entry routefb.FIBEntry
	for idx := range view.EntriesLength() {
		view.Entries(&entry, idx)
		start, end, err := entry.Range(nil).ToRange()
		require.NoError(t, err)
		var hops []string
		var nexthop routefb.FIBNexthop
		for member := range entry.NexthopsLength() {
			entry.Nexthops(&nexthop, member)
			mac := nexthop.DstMac(nil).EUI48()
			hops = append(hops, net.HardwareAddr(mac[:]).String())
		}
		ranges = append(ranges, start.String()+"-"+end.String()+" "+strings.Join(hops, ","))
	}
	require.Equal(t, []string{
		"10.0.0.0-10.0.1.255 de:ad:be:ef:00:0a",
		"10.1.0.0-10.1.4.255 de:ad:be:ef:00:0a",
		"10.1.5.0-10.1.5.255 de:ad:be:ef:00:0b",
		"10.1.6.0-10.1.255.255 de:ad:be:ef:00:0a",
		"2001:db8::-2001:db8::ffff:ffff:ffff:ffff de:ad:be:ef:00:0b",
	}, ranges)
	all, err := service.Metrics()
	require.NoError(t, err)
	v4 := requireGauge(t, all, "route_fib_entries", "v4")
	v6 := requireGauge(t, all, "route_fib_entries", "v6")
	require.Equal(t, []float64{4, 1}, []float64{v4, v6}, "the ranges counted per family")
}

// requireGauge returns the value of the one gauge of the name and family.
func requireGauge(t *testing.T, all []metrics.Sample, name, family string) float64 {
	t.Helper()

	var values []float64
	for _, metric := range all {
		if metric.Name != name {
			continue
		}
		for _, label := range metric.Labels {
			if label.Name == "family" && label.Value == family {
				values = append(values, metric.Gauge)
			}
		}
	}
	require.Len(t, values, 1, "gauges %s of family %s", name, family)
	return values[0]
}

// Test_RouteService_UpdateFIB_RestartRepublishesOverEarlierAgent verifies
// that a control plane restarted under the same agent name serves and
// updates what the earlier one published, and that the earlier agent is
// reclaimed once nothing of it is published.
//
// The restarted service shows the earlier table; the superseded one can
// no longer publish. An update naming known devices publishes a table
// alone under the earlier module, one naming a new device publishes a
// module of its own, and a config only the earlier process published is
// deleted.
func Test_RouteService_UpdateFIB_RestartRepublishesOverEarlierAgent(t *testing.T) {
	hopA := FIBNexthop{DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:0a")), SrcMAC: routeNextHop.SrcMAC, Device: "port0"}
	hopB := FIBNexthop{DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:0b")), SrcMAC: routeNextHop.SrcMAC, Device: "port0"}
	hopC := FIBNexthop{DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:be:ef:00:0c")), SrcMAC: routeNextHop.SrcMAC, Device: "port1"}
	prefix := netip.MustParsePrefix("10.0.0.0/24")
	update := func(service *route.RouteService, name string, entries ...FIBEntry) error {
		_, err := service.UpdateFIB(t.Context(), fibRequest(t, name, entries, nil))
		return err
	}
	h, agent, _ := setupRouteHarness(t, "port0")
	instance := agent.Instance
	publishedModule := func() *layout.CpModule {
		generation, err := instance.Pin()
		require.NoError(t, err)
		defer generation.Release()
		return generation.LookupModule("route", "test")
	}
	superseded := func() int {
		for _, entry := range instance.Agents() {
			if entry.Name == "route" {
				return entry.Superseded
			}
		}
		t.Fatal("no route agent is attached")
		return 0
	}

	earlier, _ := attachRouteService(t, h, instance, "route")
	require.NoError(t, update(earlier, "test", FIBEntry{Prefix: prefix, Nexthops: []FIBNexthop{hopA}}))
	require.NoError(t, update(earlier, "other", FIBEntry{Prefix: prefix, Nexthops: []FIBNexthop{hopA}}))
	wirePipeline(t, h, agent, "port0", "test")
	earlierModule := publishedModule()
	shown, err := earlier.ShowFIB(t.Context(), fbtest.Receive(routefb.NewShowFIBRequest("test")))
	require.NoError(t, err)

	restarted, owner := attachRouteService(t, h, instance, "route")
	require.Equal(t, 1, superseded(), "the restart supersedes the earlier agent")

	restartedShown, err := restarted.ShowFIB(t.Context(), fbtest.Receive(routefb.NewShowFIBRequest("test")))
	require.NoError(t, err)
	require.Equal(t, fbtest.Receive(shown).UnPack(), fbtest.Receive(restartedShown).UnPack(), "the restarted service shows the earlier table")
	err = update(earlier, "test", FIBEntry{Prefix: prefix, Nexthops: []FIBNexthop{hopB}})
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "the superseded service publishes nothing: %v", err)
	requireForwardedVia(t, h, "10.0.0.5", hopA.DstMAC)

	require.NoError(t, update(restarted, "test", FIBEntry{Prefix: prefix, Nexthops: []FIBNexthop{hopB}}))
	require.Same(t, earlierModule, publishedModule(), "a table naming known devices goes out alone")
	requireForwardedVia(t, h, "10.0.0.5", hopB.DstMAC)

	require.NoError(t, update(restarted, "test",
		FIBEntry{Prefix: prefix, Nexthops: []FIBNexthop{hopB}},
		FIBEntry{Prefix: netip.MustParsePrefix("10.0.1.0/24"), Nexthops: []FIBNexthop{hopC}},
	))
	grown := publishedModule()
	require.NotSame(t, earlierModule, grown, "a table naming a new device goes out with a module of its own")
	require.Same(t, owner.Agent, grown.Entity.Agent.Get(), "the restarted agent owns the grown module")
	requireForwardedVia(t, h, "10.0.0.5", hopB.DstMAC)

	_, err = restarted.DeleteConfig(t.Context(), deleteRequest("other"))
	require.NoError(t, err, "delete a config only the earlier process published")
	_, err = restarted.ShowFIB(t.Context(), fbtest.Receive(routefb.NewShowFIBRequest("other")))
	require.Equal(t, codes.NotFound, status.Code(err), "%v", err)

	require.Zero(t, superseded(), "the earlier agent is reclaimed")
}

// scrapedNexthopTotals returns the packets and bytes a scrape reports for
// each per-nexthop counter, added up if it reports one more than once.
func scrapedNexthopTotals(t *testing.T, service *route.RouteService) map[string][2]uint64 {
	t.Helper()
	all, err := service.Metrics()
	require.NoError(t, err)
	totals := map[string][2]uint64{}
	for word, family := range []string{"route_nexthop_packets", "route_nexthop_bytes"} {
		for _, metric := range all {
			for _, label := range metric.Labels {
				if metric.Name == family && label.Name == "counter" {
					total := totals[label.Value]
					total[word] += metric.Counter
					totals[label.Value] = total
				}
			}
		}
	}
	return totals
}

// Test_RouteService_Metrics_RestartKeepsEarlierTable verifies that a
// restarted control plane whose first update publishes a grown module but
// not the table exports exactly the counters the earlier process's table
// reaches, with their totals, and that the next update goes on with them.
//
// The earlier table is one of a build that left every route its counter.
// Later entries cover two of its nexthops, and a direct host alone still
// reaches one of those.
func Test_RouteService_Metrics_RestartKeepsEarlierTable(t *testing.T) {
	nexthop := func(number byte, counter string) FIBNexthop {
		return FIBNexthop{DstMAC: net.HardwareAddr{0xde, 0xad, 0xbe, 0xef, 0, number}, SrcMAC: routeNextHop.SrcMAC, Device: "port0", Counter: counter}
	}
	covered, hosted, covering := nexthop(0x0a, "nexthop_covered"), nexthop(0x0b, "nexthop_hosted"), nexthop(0x0c, "nexthop_covering")
	h, agent, _ := setupRouteHarness(t, "port0")
	instance := agent.Instance
	earlier, err := nativeagent.Attach(instance, "route", uint64(routeMemSize))
	require.NoError(t, err)
	module, devices, err := routeshm.NewModule(earlier, "test", []string{"port0"})
	require.NoError(t, err)
	table, _, err := routeshm.NewFIB(earlier, "test", devices, tableEntries(t, []FIBEntry{
		{Prefix: netip.MustParsePrefix("10.0.0.0/24"), Nexthops: []FIBNexthop{covered}},
		{Prefix: netip.MustParsePrefix("10.0.1.0/24"), Nexthops: []FIBNexthop{hosted}},
		{Prefix: netip.MustParsePrefix("10.0.0.0/23"), Nexthops: []FIBNexthop{covering}},
	}), tableHosts([]FIBHost{{Address: netip.MustParseAddr("192.0.2.1"), Nexthop: nexthop(0x0b, "")}}))
	require.NoError(t, err)
	coveredRoute := (*layout.RouteFibObject)(unsafe.Pointer(table)).Fib.Routes.Get()
	require.Equal(t, layout.CounterInvalid, coveredRoute.CounterId)
	coveredRoute.CounterId = 0
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{table}, cpconfig.WithDelivery(h.Deliver)))
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, cpconfig.WithDelivery(h.Deliver)))
	wirePipeline(t, h, agent, "port0", "test")

	// The grown module goes out first, so the table is the second.
	publications := 0
	restarted, owner := attachRouteService(t, h, instance, "route", cpconfig.WithInstallCheck(func() error {
		if publications++; publications == 2 {
			return errors.New("the table is refused")
		}
		return nil
	}))
	moved := covering
	moved.Device = "port1"
	update := func() error {
		_, err := restarted.UpdateFIB(t.Context(), fibRequest(t, "test", []FIBEntry{
			{Prefix: netip.MustParsePrefix("10.0.0.0/23"), Nexthops: []FIBNexthop{moved}},
		}, nil))
		return err
	}
	require.ErrorContains(t, update(), "the table is refused")
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	require.Same(t, owner.Agent, generation.LookupModule("route", "test").Entity.Agent.Get(), "the grown module is published")
	require.Same(t, table, generation.LookupObject(fibObjectType, "test"), "the earlier table stays published")

	requireForwardedVia(t, h, "10.0.0.5", covering.DstMAC)
	requireForwardedVia(t, h, "10.0.1.5", covering.DstMAC)
	requireForwardedVia(t, h, "192.0.2.1", hosted.DstMAC)

	size := uint64(len(buildRouteIPv4Packet(t, "10.0.0.5", 64).Data()))
	require.Equal(t, map[string][2]uint64{
		"nexthop_covering": {2, 2 * size},
		"nexthop_hosted":   {1, size},
	}, scrapedNexthopTotals(t, restarted))
	require.Zero(t, coveredRoute.CounterId, "the published table is not written")

	require.NoError(t, update())
	require.Equal(t, map[string][2]uint64{"nexthop_covering": {2, 2 * size}}, scrapedNexthopTotals(t, restarted))
}

// wireTwoPorts routes both inputs through the same module.
func wireTwoPorts(tb testing.TB, h *nativetest.Dataplane, agent *nativeagent.Agent) {
	tb.Helper()
	h.WireChain(tb, "test", "test", []cpconfig.ChainModuleConfig{{Type: "route", Name: "test"}})
	require.NoError(tb, h.UpdatePipeline(cpconfig.PipelineConfig{Name: "dummy"}))
	device := func(name string) cpconfig.DeviceConfig {
		return cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
		}
	}
	h.UpdatePlainDevices(tb, agent, device("port0"), device("port1"))
}

// hostHop is the nexthop of the directly connected hosts in the host tests:
// it egresses through port1, apart from routeNextHop on port0, so the
// egress device tells a host hit from a range hit.
var hostHop = FIBNexthop{
	DstMAC: xerror.Unwrap(net.ParseMAC("de:ad:00:00:00:77")),
	SrcMAC: xerror.Unwrap(net.ParseMAC("ca:fe:00:00:00:77")),
	Device: "port1",
}

// Test_Route_DestinationArena verifies that a refused FIB replacement preserves
// forwarding and a successful replacement refreshes destinations and counters.
func Test_Route_DestinationArena(t *testing.T) {
	h, owner, backend := setupRouteHarness(t, "port0", "port1")
	original, replacement := routeNextHop, hostHop
	original.Counter = "original"
	replacement.Counter = "replacement"
	entries := func(first, second FIBNexthop) []FIBEntry {
		return []FIBEntry{
			{Prefix: netip.MustParsePrefix("192.0.2.0/24"), Nexthops: []FIBNexthop{first}},
			{Prefix: netip.MustParsePrefix("198.51.100.0/24"), Nexthops: []FIBNexthop{second}},
		}
	}
	applyFIB(t, backend, "test", entries(original, hostHop))
	wireTwoPorts(t, h, owner)
	published, err := backend.Published("test")
	require.NoError(t, err)
	publish := func() error {
		table, err := backend.NewFIB("test", published.Devices, tableEntries(t, entries(replacement, routeNextHop)), tableHosts(nil))
		require.NoError(t, err)
		t.Cleanup(func() { freeTolerant(t, table.Free) })
		return table.Publish()
	}
	arena := &owner.Instance.Dp.MemoryContext
	live := func() uint64 { return arena.BallocSize - arena.BfreeSize }
	before := live()
	// Leave room for just one of the two input contexts. The second
	// allocation must fail and release the first context's table.
	func() {
		allocator := arena.BlockAllocator.Get()
		const tableSize = 64
		reserved := shmalloc.Alloc(allocator, tableSize)
		require.NotNil(t, reserved)
		for size := uintptr(datasize.MB); size >= tableSize; size /= 2 {
			for {
				block := shmalloc.Alloc(allocator, size)
				if block == nil {
					break
				}
				defer shmalloc.Free(allocator, block, size)
			}
		}
		shmalloc.Free(allocator, reserved, tableSize)
		allocated := arena.BallocCount
		err := publish()
		var refusal *cpconfig.PrepareError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, "route", refusal.Type)
		require.ErrorIs(t, err, syscall.ENOMEM)
		require.Greater(t, arena.BallocCount, allocated)
		require.Equal(t, before, live())
	}()
	check := func(hop FIBNexthop) {
		t.Helper()
		packet := buildRouteIPv4Packet(t, "192.0.2.7", 64)
		requireHostForwardedVia(t, h, packet, hop)
		path := zone.ModulePosition{
			Device: "port0", Pipeline: "test", Function: "test", Chain: "test_chain", ModuleType: "route", ModuleName: "test",
		}
		requireNexthopCounter(t, h, path, hop.Counter, 1, uint64(len(packet.Data())))
	}
	check(original)
	require.NoError(t, publish())
	require.Equal(t, before, live())
	check(replacement)
}

// setupTwoPortFIB publishes one table with independently observable egress ports.
func setupTwoPortFIB(tb testing.TB, entries []FIBEntry, hosts ...FIBHost) (*nativetest.Dataplane, route.FIBHandle) {
	tb.Helper()

	h, agent, backend := setupRouteHarness(tb, "port0", "port1")
	fib := applyFIB(tb, backend, "test", entries, hosts...)
	wireTwoPorts(tb, h, agent)
	return h, fib
}

// egressPackets returns how many packets left through the device.
func egressPackets(tb testing.TB, h *nativetest.Dataplane, device string) uint64 {
	tb.Helper()

	counters := nativetest.ValueCounters(h.Counters(tb, []zone.CounterTag{
		{Key: "device", Value: device}, {Key: "kind", Value: "device"},
	}, nil))
	require.NotEmpty(tb, counters["output_rx"], "device %q must count its output", device)
	return counters["output_rx"][0]
}

// requireHostForwardedVia checks the rewritten MACs and the egress counter
// changes for one packet, even when earlier packets used the same port.
func requireHostForwardedVia(t *testing.T, h *nativetest.Dataplane, packet gopacket.Packet, nexthop FIBNexthop) {
	t.Helper()

	other := "port0"
	if nexthop.Device == "port0" {
		other = "port1"
	}
	before, otherBefore := egressPackets(t, h, nexthop.Device), egressPackets(t, h, other)
	result, err := h.HandlePackets(packet)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	require.Empty(t, result.Drop)
	eth := xpacket.ParseEtherPacket(result.Output[0].RawData).Layer(layers.LayerTypeEthernet).(*layers.Ethernet)
	require.Equal(t, nexthop.DstMAC, eth.DstMAC)
	require.Equal(t, nexthop.SrcMAC, eth.SrcMAC)
	require.Equal(t, before+1, egressPackets(t, h, nexthop.Device))
	require.Equal(t, otherBefore, egressPackets(t, h, other))
}

var hostFamilies = []struct {
	name         string
	address      netip.Addr
	defaultRoute string
	subnet       string
	build        func(*testing.T, string, uint8) gopacket.Packet
}{
	{"IPv4", netip.MustParseAddr("192.0.2.9"), "0.0.0.0/0", "192.0.2.0/24", buildRouteIPv4Packet},
	{"IPv6", netip.MustParseAddr("2001:db8::9"), "::/0", "2001:db8::/64", buildRouteIPv6Packet},
}

// Test_Route_Host_Forwarding verifies that only the exact host bypasses
// the covering route and that an expired packet cannot reach it.
func Test_Route_Host_Forwarding(t *testing.T) {
	for _, family := range hostFamilies {
		t.Run(family.name, func(t *testing.T) {
			host := FIBHost{Address: family.address, Nexthop: hostHop}
			neighbor := family.address.Next()
			for _, tc := range []struct {
				name        string
				prefix      string
				destination netip.Addr
				ttl         uint8
				want        *FIBNexthop
			}{
				{name: "host wins over default", prefix: family.defaultRoute, destination: host.Address, ttl: 64, want: &hostHop},
				{name: "host wins over exact route", prefix: netip.PrefixFrom(host.Address, host.Address.BitLen()).String(), destination: host.Address, ttl: 64, want: &hostHop},
				{name: "adjacent address uses subnet", prefix: family.subnet, destination: neighbor, ttl: 64, want: &routeNextHop},
				{name: "host without covering route", destination: host.Address, ttl: 64, want: &hostHop},
				{name: "adjacent address without route drops", destination: neighbor, ttl: 64},
				{name: "expired packet to host drops", destination: host.Address, ttl: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var entries []FIBEntry
					if tc.prefix != "" {
						entries = []FIBEntry{{Prefix: netip.MustParsePrefix(tc.prefix), Nexthops: []FIBNexthop{routeNextHop}}}
					}
					h, agent, backend := setupRouteHarness(t, "port0", "port1")
					service := route.NewRouteService(backend, route.WithNexthopCountersDisabled())
					_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", entries, []FIBHost{host}))
					require.NoError(t, err)
					wireTwoPorts(t, h, agent)
					packet := family.build(t, tc.destination.String(), tc.ttl)
					if tc.want != nil {
						requireHostForwardedVia(t, h, packet, *tc.want)
						return
					}
					result, err := h.HandlePackets(packet)
					require.NoError(t, err)
					require.Empty(t, result.Output)
					require.Len(t, result.Drop, 1)
				})
			}
		})
	}
}

// Test_Route_Host_NexthopsBeyondRouteListLimit verifies that hosts may
// reach more distinct nexthops than a route list can index, and that each
// host keeps its own.
func Test_Route_Host_NexthopsBeyondRouteListLimit(t *testing.T) {
	const hostCount = bitset.MaxBits + 500

	hosts := make([]FIBHost, 0, hostCount)
	for idx := range hostCount {
		hosts = append(hosts, FIBHost{
			Address: netip.AddrFrom4([4]byte{10, 1, byte(idx >> 8), byte(idx)}),
			Nexthop: FIBNexthop{
				DstMAC: net.HardwareAddr{0x02, 0x00, 0x00, 0x00, byte(idx >> 8), byte(idx)},
				SrcMAC: hostHop.SrcMAC,
				Device: "port1",
			},
		})
	}

	h, fib := setupTwoPortFIB(t,
		[]FIBEntry{{Prefix: netip.MustParsePrefix("0.0.0.0/0"), Nexthops: []FIBNexthop{routeNextHop}}},
		hosts...,
	)
	require.Equal(t, uint64(hostCount), fib.HostCountV4())
	require.Equal(t, uint64(hostCount+1), fib.RouteCount())
	for _, host := range []FIBHost{hosts[0], hosts[hostCount-1]} {
		t.Run(host.Address.String(), func(t *testing.T) {
			requireHostForwardedVia(t, h, buildRouteIPv4Packet(t, host.Address.String(), 64), host.Nexthop)
		})
	}
}

// Test_Route_Host_SharesEntryNexthop verifies that a host keeps the shared
// nexthop and its counter counting even when it covers the entire route.
func Test_Route_Host_SharesEntryNexthop(t *testing.T) {
	counted := hostHop
	counted.Counter = "nexthop_shared"
	host := FIBHost{Address: netip.MustParseAddr("192.168.1.1"), Nexthop: hostHop}
	h, fib := setupTwoPortFIB(t,
		[]FIBEntry{{Prefix: netip.PrefixFrom(host.Address, 32), Nexthops: []FIBNexthop{counted}}},
		host,
	)
	require.Equal(t, uint64(1), fib.RouteCount())
	packet := buildRouteIPv4Packet(t, host.Address.String(), 64)
	requireHostForwardedVia(t, h, packet, hostHop)
	path := zone.ModulePosition{
		Device: "port0", Pipeline: "test", Function: "test", Chain: "test_chain", ModuleType: "route", ModuleName: "test",
	}
	requireNexthopCounter(t, h, path, counted.Counter, 1, uint64(len(packet.Data())))
}

// Test_RouteService_ShowFIB_ReturnsHosts verifies that ShowFIB returns the
// current nexthops after a MAC change and respects address family filters.
func Test_RouteService_ShowFIB_ReturnsHosts(t *testing.T) {
	_, _, backend := setupRouteHarness(t, "port0")
	service := route.NewRouteService(backend, route.WithNexthopCountersDisabled())

	_, err := service.UpdateFIB(t.Context(), fibRequest(t, "test", nil, []FIBHost{{Address: netip.MustParseAddr("192.168.1.1"), Nexthop: hostHop}}))
	require.NoError(t, err)
	hostV6 := routeNextHop
	hostV6.Device = "port1"
	_, err = service.UpdateFIB(t.Context(), fibRequest(t, "test", []FIBEntry{
		{Prefix: netip.MustParsePrefix("192.168.1.0/24"), Nexthops: []FIBNexthop{routeNextHop}},
	}, []FIBHost{
		{Address: netip.MustParseAddr("2001:db8::1"), Nexthop: hostV6},
		{Address: netip.MustParseAddr("192.168.1.1"), Nexthop: routeNextHop},
	}))
	require.NoError(t, err)

	wantV4 := []FIBHost{{Address: netip.MustParseAddr("192.168.1.1"), Nexthop: routeNextHop}}
	wantV6 := []FIBHost{{Address: netip.MustParseAddr("2001:db8::1"), Nexthop: hostV6}}

	cases := []struct {
		name    string
		request routefb.ShowFIBRequestT
		want    []FIBHost
	}{
		{name: "both families", request: routefb.ShowFIBRequestT{Name: "test"}, want: append(wantV4, wantV6...)},
		{name: "IPv4 only", request: routefb.ShowFIBRequestT{Name: "test", Ipv4Only: true}, want: wantV4},
		{name: "IPv6 only", request: routefb.ShowFIBRequestT{Name: "test", Ipv6Only: true}, want: wantV6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, err := service.ShowFIB(t.Context(), showRequest(tc.request))
			require.NoError(t, err)
			view := fbtest.Receive(response)
			var hosts []FIBHost
			var host routefb.FIBHost
			for idx := range view.HostsLength() {
				view.Hosts(&host, idx)
				address, err := host.Address(nil).ToAddr()
				require.NoError(t, err)
				hop := host.Nexthop(nil)
				source, destination := hop.SrcMac(nil).EUI48(), hop.DstMac(nil).EUI48()
				hosts = append(hosts, FIBHost{Address: address, Nexthop: FIBNexthop{
					SrcMAC: net.HardwareAddr(source[:]), DstMAC: net.HardwareAddr(destination[:]),
					Device: string(hop.Device()), Counter: string(hop.Counter()),
				}})
			}
			require.ElementsMatch(t, tc.want, hosts)
			if tc.request.Ipv6Only {
				require.Zero(t, view.EntriesLength())
				return
			}
			require.Equal(t, 2, view.EntriesLength())
			for idx, bounds := range [][2]string{
				{"192.168.1.0", "192.168.1.0"},
				{"192.168.1.2", "192.168.1.255"},
			} {
				var entry routefb.FIBEntry
				require.True(t, view.Entries(&entry, idx))
				from, to, err := entry.Range(nil).ToRange()
				require.NoError(t, err)
				require.Equal(t, netip.MustParseAddr(bounds[0]), from)
				require.Equal(t, netip.MustParseAddr(bounds[1]), to)
			}
		})
	}
}
