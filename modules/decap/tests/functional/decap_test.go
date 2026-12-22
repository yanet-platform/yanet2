package decap_test

import (
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

const (
	decapCPSize  = 64 * datasize.MB
	decapDPSize  = 4 * datasize.MB
	decapMemSize = 8 * datasize.MB
)

// setupDecapHarness attaches a native agent with the default redirect limit.
func setupDecapHarness(t testing.TB) (*nativetest.Dataplane, *agent.Agent, decap.Backend) {
	t.Helper()
	return setupDecapHarnessWithLimit(t, 0)
}

// setupDecapHarnessWithLimit starts a single worker with the requested limit.
func setupDecapHarnessWithLimit(
	t testing.TB,
	packetRecircLimit uint16,
) (*nativetest.Dataplane, *agent.Agent, decap.Backend) {
	t.Helper()

	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:          uint64(decapCPSize),
		DPMemory:          uint64(decapDPSize),
		Workers:           1,
		PacketRecircLimit: packetRecircLimit,
		Devices:           []string{"port0"},
		Modules:           []string{"decap", "forward"},
		DeviceTypes:       []string{"plain"},
	})
	owner, err := agent.Attach(harness.Instance(), "decap-test", uint64(decapMemSize))
	require.NoError(t, err)

	return harness, owner, newBackend(t, harness, owner)
}

// newBackend publishes decap configurations and delivers them to the worker.
func newBackend(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent) decap.Backend {
	t.Helper()
	return decap.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
}

// newForwardBackend publishes forward configurations on the same native agent.
func newForwardBackend(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent) forward.Backend {
	t.Helper()
	return forward.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
}

// updatePlainDevice publishes the single port's input and output pipelines.
func updatePlainDevice(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent, config cpconfig.DeviceConfig) {
	t.Helper()
	device, err := cpconfig.NewPlainDevice(owner, config)
	require.NoError(t, err)
	err = cpconfig.UpdateDevices(harness.Instance(), []*layout.CpDevice{device}, cpconfig.WithDelivery(harness.Deliver))
	require.NoError(t, err)
}

// handlePackets runs the serialized frames through the shared dataplane helper.
func handlePackets(harness *nativetest.Dataplane, packets ...gopacket.Packet) (*nativetest.RoundResult, error) {
	frames := make([][]byte, len(packets))
	for idx, packet := range packets {
		frames[idx] = packet.Data()
	}
	return harness.Round(0, 0, frames...)
}

// deviceCounterValues reads the sole worker's counters for the ingress port.
func deviceCounterValues(t *testing.T, harness *nativetest.Dataplane) map[string][]uint64 {
	t.Helper()
	pinned, err := harness.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters([]zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}})
	require.NoError(t, err)
	require.Len(t, groups, 1)
	values := map[string][]uint64{}
	for _, counter := range groups[0].Counters {
		require.Len(t, counter.Values, 1)
		values[counter.Name] = counter.Values[0]
	}
	return values
}

// wireDecapPipeline connects the published decap configuration to the output sink.
func wireDecapPipeline(t testing.TB, harness *nativetest.Dataplane, owner *agent.Agent, configName string) {
	t.Helper()

	sinkName := configName + "-sink"
	sinkRules := []forwardshm.ForwardRule{
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeOut,
			Counter:    "sink4",
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeOut,
			Counter:    "sink6",
			Src6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeOut,
			Counter:    "sink_l2",
			Devices:    filter.Devices{{Name: "port0"}},
		},
	}
	sinkHandle, err := newForwardBackend(t, harness, owner).Update(sinkName, forward.RuleSet{Compiled: sinkRules})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	err = cpconfig.UpdateFunctions(
		harness.Instance(), []cpconfig.FunctionConfig{{
			Name: configName,
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: configName + "_chain",
					Modules: []cpconfig.ChainModuleConfig{
						{Type: "decap", Name: configName},
						{Type: "forward", Name: sinkName},
					},
				},
			}},
		}}, cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(
		harness.Instance(), []cpconfig.PipelineConfig{{
			Name:      configName,
			Functions: []string{configName},
		}}, cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(harness.Instance(), []cpconfig.PipelineConfig{{Name: "dummy"}}, cpconfig.WithDelivery(harness.Deliver))
	require.NoError(t, err)
	updatePlainDevice(t, harness, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// prefixSets splits a flat prefix list into its family sets.
func prefixSets(prefixes []netip.Prefix) decap.PrefixSets {
	sets := decap.PrefixSets{}
	for _, prefix := range prefixes {
		if prefix.Addr().Is4() {
			sets.Prefixes4 = append(sets.Prefixes4, prefix)
		} else {
			sets.Prefixes6 = append(sets.Prefixes6, prefix)
		}
	}
	return sets
}

// applyDecapConfig publishes the prefixes and connects their packet path.
func applyDecapConfig(
	t testing.TB,
	harness *nativetest.Dataplane,
	backend decap.Backend,
	owner *agent.Agent,
	name string,
	prefixes []netip.Prefix,
) {
	t.Helper()

	handle, err := backend.Update(name, prefixSets(prefixes))
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Free() })
	wireDecapPipeline(t, harness, owner, name)
}

// requireSingleOutputEquals compares parsed layers and rejects any drops.
func requireSingleOutputEquals(t *testing.T, result *nativetest.RoundResult, expected gopacket.Packet) {
	t.Helper()
	require.Len(t, result.Output, 1)
	require.Empty(t, result.Drop)
	actual := xpacket.ParseEtherPacket(result.Output[0])
	diff := cmp.Diff(expected.Layers(), actual.Layers(), cmpopts.IgnoreUnexported(layers.IPv6{}, layers.ICMPv6{}))
	require.Empty(t, diff)
}

// Test_Decap_IPIPAndIPIP6_Match verifies that prefix-matched IPv4 outer packets
// are decapsulated for both IPv4 and IPv6 inner payloads.
func Test_Decap_IPIPAndIPIP6_Match(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	vlan := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv6,
	}
	ip4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.IPv4zero,
		DstIP:    net.ParseIP("1.1.0.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv6,
		HopLimit:   64,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
	icmp6 := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
	icmp6.SetNetworkLayerForChecksum(&ip6)

	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "match4", []netip.Prefix{netip.MustParsePrefix("4.5.6.0/24")})

	ipv4Outer := ip4
	ipv4Outer.DstIP = net.ParseIP("4.5.6.7")
	ipv4Outer.Protocol = layers.IPProtocolIPv4
	ipv4Inner := ip4
	ipv4Inner.DstIP = net.ParseIP("1.1.0.9")
	vlan4 := vlan
	vlan4.Type = layers.EthernetTypeIPv4
	pkt4 := xpacket.LayersToPacket(t, &eth, &vlan4, &ipv4Outer, &ipv4Inner, &icmp4)
	expected4 := xpacket.LayersToPacket(t, &eth, &vlan4, &ipv4Inner, &icmp4)

	res4, err := handlePackets(harness, pkt4)
	require.NoError(t, err)
	requireSingleOutputEquals(t, res4, expected4)

	ipv6Inner := ip6
	ipv6Inner.DstIP = net.ParseIP("2001:db8::77")
	ipv6Inner.NextHeader = layers.IPProtocolICMPv6
	icmp6Inner := icmp6
	icmp6Inner.SetNetworkLayerForChecksum(&ipv6Inner)
	ipv4Outer6 := ip4
	ipv4Outer6.DstIP = net.ParseIP("4.5.6.8")
	ipv4Outer6.Protocol = layers.IPProtocolIPv6
	pkt6 := xpacket.LayersToPacket(t, &eth, &vlan4, &ipv4Outer6, &ipv6Inner, &icmp6Inner)
	vlan6 := vlan
	vlan6.Type = layers.EthernetTypeIPv6
	expected6 := xpacket.LayersToPacket(t, &eth, &vlan6, &ipv6Inner, &icmp6Inner)

	res6, err := handlePackets(harness, pkt6)
	require.NoError(t, err)
	requireSingleOutputEquals(t, res6, expected6)
}

// Test_Decap_IP6IPAndIP6IP6_Match_WithAndWithoutVLAN verifies that
// prefix-matched IPv6 outer packets are decapsulated for IPv4 and IPv6 inners
// with correct VLAN handling.
func Test_Decap_IP6IPAndIP6IP6_Match_WithAndWithoutVLAN(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	vlan := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv6,
	}
	ip4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.IPv4zero,
		DstIP:    net.ParseIP("1.1.0.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv6,
		HopLimit:   64,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
	icmp6 := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
	icmp6.SetNetworkLayerForChecksum(&ip6)

	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "match6", []netip.Prefix{netip.MustParsePrefix("1:2:3:4::/64")})

	outer6 := ip6
	outer6.NextHeader = layers.IPProtocolIPv4
	outer6.DstIP = net.ParseIP("1:2:3:4::abcd")
	vlan6 := vlan
	vlan6.Type = layers.EthernetTypeIPv6
	pktVLAN := xpacket.LayersToPacket(t, &eth, &vlan6, &outer6, &ip4, &icmp4)
	vlan4 := vlan
	vlan4.Type = layers.EthernetTypeIPv4
	expectedVLAN := xpacket.LayersToPacket(t, &eth, &vlan4, &ip4, &icmp4)

	resVLAN, err := handlePackets(harness, pktVLAN)
	require.NoError(t, err)
	requireSingleOutputEquals(t, resVLAN, expectedVLAN)

	outer66 := ip6
	outer66.NextHeader = layers.IPProtocolIPv4
	outer66.DstIP = net.ParseIP("1:2:3:4::dcba")
	ethNoVLAN := eth
	ethNoVLAN.EthernetType = layers.EthernetTypeIPv6
	pktNoVLAN := xpacket.LayersToPacket(t, &ethNoVLAN, &outer66, &ip4, &icmp4)
	expectedNoVLANEth := eth
	expectedNoVLANEth.EthernetType = layers.EthernetTypeIPv4
	expectedNoVLAN := xpacket.LayersToPacket(t, &expectedNoVLANEth, &ip4, &icmp4)

	resNoVLAN, err := handlePackets(harness, pktNoVLAN)
	require.NoError(t, err)
	requireSingleOutputEquals(t, resNoVLAN, expectedNoVLAN)

	inner66 := ip6
	inner66.DstIP = net.ParseIP("2001:db8::77")
	inner66.NextHeader = layers.IPProtocolICMPv6
	icmp66 := icmp6
	icmp66.SetNetworkLayerForChecksum(&inner66)

	outer666 := ip6
	outer666.NextHeader = layers.IPProtocolIPv6
	outer666.DstIP = net.ParseIP("1:2:3:4::beef")
	pktVLAN66 := xpacket.LayersToPacket(t, &eth, &vlan6, &outer666, &inner66, &icmp66)
	expectedVLAN66 := xpacket.LayersToPacket(t, &eth, &vlan6, &inner66, &icmp66)

	resVLAN66, err := handlePackets(harness, pktVLAN66)
	require.NoError(t, err)
	requireSingleOutputEquals(t, resVLAN66, expectedVLAN66)
}

// Test_Decap_PrefixMiss_UnchangedOutput verifies that packets with non-matching
// outer destination prefixes pass through unchanged without drops.
func Test_Decap_PrefixMiss_UnchangedOutput(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	vlan := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv6,
	}
	ip4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.IPv4zero,
		DstIP:    net.ParseIP("1.1.0.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv6,
		HopLimit:   64,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
	icmp6 := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
	icmp6.SetNetworkLayerForChecksum(&ip6)

	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "miss", []netip.Prefix{
		netip.MustParsePrefix("10.10.10.10/32"),
		netip.MustParsePrefix("2001:db8:ffff::/48"),
	})

	vlan4 := vlan
	vlan4.Type = layers.EthernetTypeIPv4
	outer4 := ip4
	outer4.DstIP = net.ParseIP("4.5.6.7")
	outer4.Protocol = layers.IPProtocolIPv4
	pkt4 := xpacket.LayersToPacket(t, &eth, &vlan4, &outer4, &ip4, &icmp4)

	vlan6 := vlan
	vlan6.Type = layers.EthernetTypeIPv6
	outer6 := ip6
	outer6.DstIP = net.ParseIP("1:2:3:4::abcd")
	outer6.NextHeader = layers.IPProtocolIPv4
	pkt6 := xpacket.LayersToPacket(t, &eth, &vlan6, &outer6, &ip4, &icmp4)

	inner6 := ip6
	inner6.DstIP = net.ParseIP("2001:db8::1234")
	inner6.NextHeader = layers.IPProtocolICMPv6
	icmp6Inner := icmp6
	icmp6Inner.SetNetworkLayerForChecksum(&inner6)
	outer46 := ip4
	outer46.DstIP = net.ParseIP("4.5.6.8")
	outer46.Protocol = layers.IPProtocolIPv6
	pkt46 := xpacket.LayersToPacket(t, &eth, &vlan4, &outer46, &inner6, &icmp6Inner)

	res, err := handlePackets(harness, pkt4, pkt6, pkt46)
	require.NoError(t, err)
	require.Len(t, res.Output, 3)
	require.Empty(t, res.Drop)
	require.Equal(t, pkt4.Data(), res.Output[0][:len(pkt4.Data())])
	require.Equal(t, pkt6.Data(), res.Output[1][:len(pkt6.Data())])
	require.Equal(t, pkt46.Data(), res.Output[2][:len(pkt46.Data())])
}

// Test_Decap_OuterFragmentHandling verifies that only non-fragmented outer
// packets are decapsulated while fragmented outers are dropped.
func Test_Decap_OuterFragmentHandling(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	vlan := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv6,
	}
	ip4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.IPv4zero,
		DstIP:    net.ParseIP("1.1.0.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv6,
		HopLimit:   64,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}

	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "frag", []netip.Prefix{
		netip.MustParsePrefix("4.5.6.7/32"),
		netip.MustParsePrefix("1:2:3:4::abcd/128"),
	})

	vlan4 := vlan
	vlan4.Type = layers.EthernetTypeIPv4

	outerDF := ip4
	outerDF.DstIP = net.ParseIP("4.5.6.7")
	outerDF.Protocol = layers.IPProtocolIPv4
	outerDF.Flags = layers.IPv4DontFragment
	dfPkt := xpacket.LayersToPacket(t, &eth, &vlan4, &outerDF, &ip4, &icmp4)

	outerMF := ip4
	outerMF.DstIP = net.ParseIP("4.5.6.7")
	outerMF.Protocol = layers.IPProtocolIPv4
	outerMF.Flags = layers.IPv4MoreFragments
	mfPkt := xpacket.LayersToPacket(t, &eth, &vlan4, &outerMF, &ip4, &icmp4)

	outerOff := ip4
	outerOff.DstIP = net.ParseIP("4.5.6.7")
	outerOff.Protocol = layers.IPProtocolIPv4
	outerOff.FragOffset = 1
	offPkt := xpacket.LayersToPacket(t, &eth, &vlan4, &outerOff, &ip4, &icmp4)

	vlan6 := vlan
	vlan6.Type = layers.EthernetTypeIPv6
	outer6Frag := ip6
	outer6Frag.DstIP = net.ParseIP("1:2:3:4::abcd")
	outer6Frag.NextHeader = layers.IPProtocolIPv6Fragment
	outer6FragExt := layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolIPv4,
		FragmentOffset: 0,
		MoreFragments:  true,
		Identification: 42,
	}
	frag6Pkt := xpacket.LayersToPacket(t, &eth, &vlan6, &outer6Frag, &outer6FragExt, &ip4, &icmp4)

	res, err := handlePackets(harness, dfPkt, mfPkt, offPkt, frag6Pkt)
	require.NoError(t, err)
	require.Len(t, res.Output, 1)
	require.Len(t, res.Drop, 3)

	expectedDF := xpacket.LayersToPacket(t, &eth, &vlan4, &ip4, &icmp4)
	requireSingleOutputEquals(t, &nativetest.RoundResult{Output: res.Output[:1]}, expectedDF)
	require.Equal(t, mfPkt.Data(), res.Drop[0][:len(mfPkt.Data())])
	require.Equal(t, offPkt.Data(), res.Drop[1][:len(offPkt.Data())])
	require.Equal(t, frag6Pkt.Data(), res.Drop[2][:len(frag6Pkt.Data())])
}

// Test_Decap_InnerIPv4FragmentsOverIPv6 verifies that matched IPv6 outer
// decapsulation preserves inner IPv4 fragments and their payload slices.
func Test_Decap_InnerIPv4FragmentsOverIPv6(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	vlan := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv6,
	}
	ip4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.IPv4zero,
		DstIP:    net.ParseIP("1.1.0.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv6,
		HopLimit:   64,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}

	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "inner_frag", []netip.Prefix{
		netip.MustParsePrefix("1:2:3:4::/64"),
	})

	icmpPayload := append(slices.Repeat([]byte("ABCDEFGH123CCCCCCCCC"), 120), []byte("QWERTY123")...)
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{
		FixLengths:       true,
		ComputeChecksums: true,
	}
	require.NoError(t, gopacket.SerializeLayers(buf, opts, &icmp4, gopacket.Payload(icmpPayload)))
	payload := buf.Bytes()

	const fragmentSize = 1208
	require.Greater(t, len(payload), fragmentSize)

	outer6 := ip6
	outer6.DstIP = net.ParseIP("1:2:3:4::abcd")
	outer6.NextHeader = layers.IPProtocolIPv4

	vlan6 := vlan
	vlan6.Type = layers.EthernetTypeIPv6
	vlan4 := vlan
	vlan4.Type = layers.EthernetTypeIPv4

	input := []gopacket.Packet{}
	expected := []gopacket.Packet{}
	for offset := 0; offset < len(payload); offset += fragmentSize {
		end := min(offset+fragmentSize, len(payload))
		payloadFragment := gopacket.Payload(payload[offset:end])

		inner4 := ip4
		inner4.Flags = 0
		if end < len(payload) {
			inner4.Flags = layers.IPv4MoreFragments
		}
		inner4.FragOffset = uint16(offset / 8)

		input = append(input, xpacket.LayersToPacket(t, &eth, &vlan6, &outer6, &inner4, payloadFragment))
		expected = append(expected, xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, payloadFragment))
	}

	res, err := handlePackets(harness, input...)
	require.NoError(t, err)
	require.Len(t, res.Output, len(expected))
	require.Empty(t, res.Drop)

	for idx, expectedPkt := range expected {
		actual := xpacket.ParseEtherPacket(res.Output[idx])
		ethLayer := actual.Layer(layers.LayerTypeEthernet)
		require.NotNil(t, ethLayer)
		require.Equal(t, layers.EthernetTypeDot1Q, ethLayer.(*layers.Ethernet).EthernetType)

		vlanLayer := actual.Layer(layers.LayerTypeDot1Q)
		require.NotNil(t, vlanLayer)
		require.Equal(t, layers.EthernetTypeIPv4, vlanLayer.(*layers.Dot1Q).Type)

		diff := cmp.Diff(expectedPkt.Layers(), actual.Layers())
		require.Empty(t, diff)
	}
}

// Test_Decap_GRE_ValidAndInvalid verifies GRE decapsulation for supported
// combinations and drop behavior for invalid GRE and tunnel variants.
func Test_Decap_GRE_ValidAndInvalid(t *testing.T) {
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeDot1Q,
	}
	vlan := layers.Dot1Q{
		VLANIdentifier: 100,
		Type:           layers.EthernetTypeIPv6,
	}
	ip4 := layers.IPv4{
		Version:  4,
		Id:       1,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.IPv4zero,
		DstIP:    net.ParseIP("1.1.0.1"),
	}
	ip6 := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolICMPv6,
		HopLimit:   64,
		SrcIP:      net.ParseIP("2001:db8::1"),
		DstIP:      net.ParseIP("2001:db8::2"),
	}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
	icmp6 := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
	icmp6.SetNetworkLayerForChecksum(&ip6)

	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "gre", []netip.Prefix{
		netip.MustParsePrefix("1:2:3:4::/64"),
		netip.MustParsePrefix("1.2.3.0/24"),
	})

	vlan6 := vlan
	vlan6.Type = layers.EthernetTypeIPv6
	outer6 := ip6
	outer6.NextHeader = layers.IPProtocolGRE
	outer6.DstIP = net.ParseIP("1:2:3:4::abcd")

	vlan4 := vlan
	vlan4.Type = layers.EthernetTypeIPv4
	outer4 := ip4
	outer4.Protocol = layers.IPProtocolGRE
	outer4.DstIP = net.ParseIP("1.2.3.4")

	inner4 := ip4
	inner4.DstIP = net.ParseIP("198.51.100.9")
	outer4UnknownTun := outer4
	outer4UnknownTun.Protocol = layers.IPProtocolUDP
	udpUnknown := layers.UDP{SrcPort: 1234, DstPort: 4321}
	udpUnknown.SetNetworkLayerForChecksum(&outer4UnknownTun)
	inner6 := ip6
	inner6.NextHeader = layers.IPProtocolICMPv6
	inner6.DstIP = net.ParseIP("2001:db8::77")
	icmp6Inner := icmp6
	icmp6Inner.SetNetworkLayerForChecksum(&inner6)

	mkValidGRE4 := func(gre layers.GRE) gopacket.Packet {
		return xpacket.LayersToPacket(t, &eth, &vlan6, &outer6, &gre, &inner4, &icmp4)
	}
	mkValidGRE6 := func(gre layers.GRE) gopacket.Packet {
		return xpacket.LayersToPacket(t, &eth, &vlan6, &outer6, &gre, &inner6, &icmp6Inner)
	}

	cases := []struct {
		name      string
		packet    gopacket.Packet
		expected  gopacket.Packet
		wantDrop  bool
		dropIsRaw bool
	}{
		{
			name:     "valid_gre_ipv4_inner_over_ipv6_outer",
			packet:   mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4}),
			expected: xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, &icmp4),
		},
		{
			name:     "valid_gre_ipv6_inner_over_ipv6_outer",
			packet:   mkValidGRE6(layers.GRE{Protocol: layers.EthernetTypeIPv6}),
			expected: xpacket.LayersToPacket(t, &eth, &vlan6, &inner6, &icmp6Inner),
		},
		{
			name:     "valid_gre_checksum_only",
			packet:   mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, ChecksumPresent: true}),
			expected: xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, &icmp4),
		},
		{
			name:     "valid_gre_key_only",
			packet:   mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, KeyPresent: true}),
			expected: xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, &icmp4),
		},
		{
			name:     "valid_gre_seq_only",
			packet:   mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, SeqPresent: true}),
			expected: xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, &icmp4),
		},
		{
			name:     "valid_gre_all_options",
			packet:   mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, ChecksumPresent: true, KeyPresent: true, SeqPresent: true}),
			expected: xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, &icmp4),
		},
		{
			name:     "valid_gre_over_ipv4_outer",
			packet:   xpacket.LayersToPacket(t, &eth, &vlan4, &outer4, &layers.GRE{Protocol: layers.EthernetTypeIPv4}, &inner4, &icmp4),
			expected: xpacket.LayersToPacket(t, &eth, &vlan4, &inner4, &icmp4),
		},
		{
			name:      "drop_invalid_version",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, Version: 1}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_invalid_version_4",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, Version: 4}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_reserved_bits_recursion_control",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, RecursionControl: 1}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_reserved_bits_recursion_control_4",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, RecursionControl: 4}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_routing_present",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, RoutingPresent: true}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_strict_source_route",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeIPv4, StrictSourceRoute: true}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_unsupported_gre_proto",
			packet:    mkValidGRE4(layers.GRE{Protocol: layers.EthernetTypeARP}),
			wantDrop:  true,
			dropIsRaw: true,
		},
		{
			name:      "drop_unknown_tunnel_protocol_after_prefix_match",
			packet:    xpacket.LayersToPacket(t, &eth, &vlan4, &outer4UnknownTun, &udpUnknown, gopacket.Payload([]byte{1, 2, 3, 4})),
			wantDrop:  true,
			dropIsRaw: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := handlePackets(harness, tc.packet)
			require.NoError(t, err)
			if tc.wantDrop {
				require.Empty(t, res.Output)
				require.Len(t, res.Drop, 1)
				if tc.dropIsRaw {
					require.Equal(t, tc.packet.Data(), res.Drop[0][:len(tc.packet.Data())])
				}
				return
			}
			requireSingleOutputEquals(t, res, tc.expected)
		})
	}
}

// Test_Decap_NonIPPacket_UnchangedOutput verifies that non-IP packets bypass
// decapsulation and are forwarded unchanged.
func Test_Decap_NonIPPacket_UnchangedOutput(t *testing.T) {
	harness, owner, backend := setupDecapHarness(t)
	applyDecapConfig(t, harness, backend, owner, "nonip", []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")})

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeARP,
	}
	arp := layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   []byte{0, 0, 0, 0, 0, 1},
		SourceProtAddress: []byte{192, 0, 2, 1},
		DstHwAddress:      []byte{0, 0, 0, 0, 0, 0},
		DstProtAddress:    []byte{192, 0, 2, 2},
	}
	pkt := xpacket.LayersToPacket(t, &eth, &arp)

	res, err := handlePackets(harness, pkt)
	require.NoError(t, err)
	require.Len(t, res.Output, 1)
	require.Empty(t, res.Drop)
	require.Equal(t, pkt.Data(), res.Output[0][:len(pkt.Data())])
}

// Test_Decap_NestedIPIPFiveLayersReachOutput verifies that five tunnel
// removals redirect to the final packet.
func Test_Decap_NestedIPIPFiveLayersReachOutput(t *testing.T) {
	harness, owner, decapBackend := setupDecapHarness(t)
	decapHandle, err := decapBackend.Update(
		"nested",
		decap.PrefixSets{Prefixes4: []netip.Prefix{netip.MustParsePrefix("4.5.6.0/24")}},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = decapHandle.Free() })

	forwardBackend := newForwardBackend(t, harness, owner)
	loopHandle, err := forwardBackend.Update("nested-loop", forward.RuleSet{Compiled: []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeIn,
		Counter:    "loop",
		Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Dst4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("4.5.6.0/24")},
	}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = loopHandle.Free() })

	sinkHandle, err := forwardBackend.Update("nested-sink", forward.RuleSet{Compiled: []forwardshm.ForwardRule{
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeOut,
			Counter:    "sink4",
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeOut,
			Counter:    "sink_l2",
			Devices:    filter.Devices{{Name: "port0"}},
		},
	}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	err = cpconfig.UpdateFunctions(
		harness.Instance(), []cpconfig.FunctionConfig{{
			Name: "nested",
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: "nested_chain",
					Modules: []cpconfig.ChainModuleConfig{
						{Type: "decap", Name: "nested"},
						{Type: "forward", Name: "nested-loop"},
						{Type: "forward", Name: "nested-sink"},
					},
				},
			}},
		}}, cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(
		harness.Instance(), []cpconfig.PipelineConfig{{
			Name:      "nested",
			Functions: []string{"nested"},
		}}, cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(harness.Instance(), []cpconfig.PipelineConfig{{Name: "nested-dummy"}}, cpconfig.WithDelivery(harness.Deliver))
	require.NoError(t, err)
	updatePlainDevice(t, harness, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "nested", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "nested-dummy", Weight: 1}},
	})

	pkt := nestedIPv4Packet(t, 5)
	expected := nestedIPv4Packet(t, 0)

	result, err := handlePackets(harness, pkt)
	require.NoError(t, err)
	requireSingleOutputEquals(t, result, expected)
}

// nestedIPv4Packet wraps an ICMP frame in the requested number of IP tunnels.
func nestedIPv4Packet(t *testing.T, outerCount int) gopacket.Packet {
	t.Helper()

	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	outer := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolIPv4,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("4.5.6.7"),
	}
	inner := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP("192.0.2.1"),
		DstIP:    net.ParseIP("198.51.100.1"),
	}
	icmp := layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}

	outers := make([]layers.IPv4, outerCount)
	packetLayers := make([]gopacket.SerializableLayer, 0, outerCount+3)
	packetLayers = append(packetLayers, &eth)
	for idx := range outers {
		outers[idx] = outer
		packetLayers = append(packetLayers, &outers[idx])
	}
	packetLayers = append(packetLayers, &inner, &icmp)
	return xpacket.LayersToPacket(t, packetLayers...)
}

// Test_Decap_NestedIPIPStopsAtTotalLimit verifies that each configured
// limit fails on the first redirect beyond it.
func Test_Decap_NestedIPIPStopsAtTotalLimit(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		configured uint16
		limit      uint16
	}{
		{name: "default", limit: 64},
		{name: "minimum", configured: 4, limit: 4},
		{name: "non_default", configured: 37, limit: 37},
		{name: "maximum", configured: 256, limit: 256},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			limit := testCase.limit
			harness, owner, decapBackend := setupDecapHarnessWithLimit(t, testCase.configured)
			decapHandle, err := decapBackend.Update(
				"nested",
				decap.PrefixSets{Prefixes4: []netip.Prefix{netip.MustParsePrefix("4.5.6.0/24")}},
			)
			require.NoError(t, err)
			t.Cleanup(func() { _ = decapHandle.Free() })

			forwardHandle, err := newForwardBackend(t, harness, owner).Update(
				"loop", forward.RuleSet{Compiled: []forwardshm.ForwardRule{{
					VlanRanges: filter.VlanRanges{{To: 4095}},
					Target:     "port0",
					Mode:       forwardshm.ModeIn,
					Counter:    "loop",
					Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
					Dst4s:      []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("4.5.6.0/24")},
				}},
				})
			require.NoError(t, err)
			t.Cleanup(func() { _ = forwardHandle.Free() })

			err = cpconfig.UpdateFunctions(
				harness.Instance(), []cpconfig.FunctionConfig{{
					Name: "nested",
					Chains: []cpconfig.FunctionChainConfig{{
						Weight: 1,
						Chain: cpconfig.ChainConfig{
							Name: "nested_chain",
							Modules: []cpconfig.ChainModuleConfig{
								{Type: "decap", Name: "nested"},
								{Type: "forward", Name: "loop"},
							},
						},
					}},
				}}, cpconfig.WithDelivery(harness.Deliver),
			)
			require.NoError(t, err)
			err = cpconfig.UpdatePipelines(
				harness.Instance(), []cpconfig.PipelineConfig{{
					Name:      "nested",
					Functions: []string{"nested"},
				}}, cpconfig.WithDelivery(harness.Deliver),
			)
			require.NoError(t, err)
			err = cpconfig.UpdatePipelines(harness.Instance(), []cpconfig.PipelineConfig{{Name: "dummy"}}, cpconfig.WithDelivery(harness.Deliver))
			require.NoError(t, err)
			updatePlainDevice(t, harness, owner, cpconfig.DeviceConfig{
				Name:   "port0",
				Input:  []cpconfig.DevicePipelineConfig{{Name: "nested", Weight: 1}},
				Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
			})

			packet := nestedIPv4Packet(t, int(limit)+2)
			result, err := handlePackets(harness, packet)
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Len(t, result.Drop, 1)

			packetSize := uint64(len(packet.Data()))
			inputCount := uint64(limit) + 1
			inputBytes := inputCount*packetSize -
				20*uint64(limit)*inputCount/2
			deviceCounters := deviceCounterValues(t, harness)
			require.Equal(
				t,
				[]uint64{inputCount, inputBytes},
				deviceCounters["input_rx"],
			)
			require.Equal(
				t,
				[]uint64{1, packetSize - uint64(limit+1)*20},
				deviceCounters["input_recirc_drop"],
			)
		})
	}
}

// Test_Decap_MissDoesNotRenewTotalLimit verifies that a prefix miss
// does not add packet-lineage redirect credits.
func Test_Decap_MissDoesNotRenewTotalLimit(t *testing.T) {
	harness, owner, decapBackend := setupDecapHarnessWithLimit(t, 4)
	decapHandle, err := decapBackend.Update(
		"miss",
		decap.PrefixSets{Prefixes4: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = decapHandle.Free() })

	forwardHandle, err := newForwardBackend(t, harness, owner).Update(
		"loop", forward.RuleSet{Compiled: []forwardshm.ForwardRule{{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     "port0",
			Mode:       forwardshm.ModeIn,
			Counter:    "loop",
			Src4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		}},
		})
	require.NoError(t, err)
	t.Cleanup(func() { _ = forwardHandle.Free() })

	err = cpconfig.UpdateFunctions(
		harness.Instance(), []cpconfig.FunctionConfig{{
			Name: "miss",
			Chains: []cpconfig.FunctionChainConfig{{
				Weight: 1,
				Chain: cpconfig.ChainConfig{
					Name: "miss_chain",
					Modules: []cpconfig.ChainModuleConfig{
						{Type: "decap", Name: "miss"},
						{Type: "forward", Name: "loop"},
					},
				},
			}},
		}}, cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(
		harness.Instance(), []cpconfig.PipelineConfig{{
			Name:      "miss",
			Functions: []string{"miss"},
		}}, cpconfig.WithDelivery(harness.Deliver),
	)
	require.NoError(t, err)
	err = cpconfig.UpdatePipelines(harness.Instance(), []cpconfig.PipelineConfig{{Name: "dummy"}}, cpconfig.WithDelivery(harness.Deliver))
	require.NoError(t, err)
	updatePlainDevice(t, harness, owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "miss", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})

	packet := nestedIPv4Packet(t, 1)
	result, err := handlePackets(harness, packet)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)

	packetSize := uint64(len(packet.Data()))
	deviceCounters := deviceCounterValues(t, harness)
	require.Equal(t, []uint64{5, 5 * packetSize}, deviceCounters["input_rx"])
	require.Equal(t, []uint64{1, packetSize}, deviceCounters["input_recirc_drop"])
}

// Test_Backend_RefusalsPreserveCauses verifies that native refusals
// preserve the cause of the refused operation.
func Test_Backend_RefusalsPreserveCauses(t *testing.T) {
	cases := []struct {
		name   string
		refuse func(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, backend decap.Backend) error
		kind   error
	}{
		{
			name: "delete of a config never published",
			refuse: func(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, backend decap.Backend) error {
				return backend.Delete("absent")
			},
			kind: cpconfig.ErrNotFound,
		},
		{
			name: "delete of a config a chain runs",
			refuse: func(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, backend decap.Backend) error {
				applyDecapConfig(t, harness, backend, owner, "chained", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
				return backend.Delete("chained")
			},
			kind: cpconfig.ErrMissingModule,
		},
		{
			name: "update of a name its field cannot hold",
			refuse: func(t *testing.T, harness *nativetest.Dataplane, owner *agent.Agent, backend decap.Backend) error {
				_, err := backend.Update(strings.Repeat("n", len(layout.CpModule{}.Name)), decap.PrefixSets{})
				return err
			},
			kind: cpconfig.ErrInvalidName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, owner, backend := setupDecapHarness(t)

			err := tc.refuse(t, harness, owner, backend)

			require.ErrorIs(t, err, tc.kind)
		})
	}
}
