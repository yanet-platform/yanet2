package nat64_test

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"github.com/yanet-platform/xnetip"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	nat64 "github.com/yanet-platform/yanet2/modules/nat64/controlplane"
	nat64pb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64pb/v1"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64shm"
)

const (
	nat64CPSize  = 64 * datasize.MB
	nat64DPSize  = 4 * datasize.MB
	nat64MemSize = 8 * datasize.MB
)

var nat64Prefix96 = netip.MustParsePrefix("2001:db8::/96")

func setupNAT64Harness(t *testing.T) (*dataplaneut.Harness, *nat64.NAT64Service) {
	t.Helper()

	h, agent := newNAT64Harness(t)
	svc := nat64.NewNAT64Service(newNAT64Backend(t, h, agent))
	mustUpdateConfig(t, svc, "nat64-test", &nat64pb.Config{})
	wireNAT64Pipeline(t, h, agent, "nat64-test")
	return h, svc
}

// newNAT64Harness returns a one-worker harness of port0 with an agent
// attached and nothing published, the translator, the forward sink and the
// modules given loaded.
func newNAT64Harness(t *testing.T, modules ...string) (*dataplaneut.Harness, *ffi.Agent) {
	t.Helper()
	return newNAT64HarnessWithWorkers(t, 1, modules...)
}

// newNAT64HarnessWithWorkers is newNAT64Harness with so many workers.
func newNAT64HarnessWithWorkers(t *testing.T, workers uint64, modules ...string) (*dataplaneut.Harness, *ffi.Agent) {
	t.Helper()

	h, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(nat64CPSize),
		DPMemory:      uint64(nat64DPSize),
		WorkerCount:   workers,
		Devices:       []string{"port0"},
		Modules:       append([]string{"nat64", "forward"}, modules...),
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)

	agent, err := h.SharedMemory().AgentAttach("nat64-func-test", 0, nat64MemSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	return h, agent
}

// newNAT64Backend returns a nat64 backend publishing natively through the
// agent, delivering each generation to the harness's workers.
func newNAT64Backend(t *testing.T, harness *dataplaneut.Harness, agent *ffi.Agent) nat64.Backend {
	t.Helper()
	return nat64.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t)))
}

// newForwardBackend returns a native forward backend on the harness's agent.
//
// It publishes through the agent the cgo control plane attached and hands
// the workers their contexts, as the harness needs.
func newForwardBackend(t testing.TB, harness *dataplaneut.Harness, agent *ffi.Agent) forward.Backend {
	t.Helper()
	return forward.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t)))
}

// The stages given run between the translator and the sink.
func wireNAT64Pipeline(t *testing.T, h *dataplaneut.Harness, agent *ffi.Agent, name string, stages ...ffi.ChainModuleConfig) {
	t.Helper()

	sinkName := name + "-sink"
	sinkRules := []forwardshm.ForwardRule{
		{
			Target:  "port0",
			Mode:    forwardshm.ModeOut,
			Counter: "sink4",
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			Target:  "port0",
			Mode:    forwardshm.ModeOut,
			Counter: "sink6",
			Src6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
	}
	sinkHandle, err := newForwardBackend(t, h, agent).Update(sinkName, forward.RuleSet{Compiled: sinkRules})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: name,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: name + "_chain",
				Modules: append([]ffi.ChainModuleConfig{
					{Type: "nat64", Name: name},
				}, append(slices.Clone(stages),
					ffi.ChainModuleConfig{Type: "forward", Name: sinkName},
				)...),
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: name, Functions: []string{name}}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: name, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// nat64Config returns a config of the test /96 prefix and the given
// mappings into it, every other field left to its default.
func nat64Config(t *testing.T, mappings ...*nat64pb.Mapping) *nat64pb.Config {
	t.Helper()

	prefix, err := commonpb.NewIPv6PrefixFromPrefix(nat64Prefix96)
	require.NoError(t, err)

	return &nat64pb.Config{
		Prefixes: []*commonpb.IPv6Prefix{prefix},
		Mappings: mappings,
	}
}

// nat64Mapping returns the mapping of valid address text through the first
// prefix of the config.
func nat64Mapping(ip4, ip6 string) *nat64pb.Mapping {
	return &nat64pb.Mapping{
		Ipv4: commonpb.NewIPv4Address(netip.MustParseAddr(ip4).As4()),
		Ipv6: commonpb.NewIPv6Address(netip.MustParseAddr(ip6).As16()),
	}
}

// mustUpdateConfig replaces the whole named config with the given one.
func mustUpdateConfig(t *testing.T, svc *nat64.NAT64Service, name string, config *nat64pb.Config) {
	t.Helper()

	_, err := svc.UpdateConfig(t.Context(), &nat64pb.UpdateConfigRequest{
		Name:   name,
		Config: config,
	})
	require.NoError(t, err)
}

func parseOneOutput(t *testing.T, result *dataplaneut.Result) gopacket.Packet {
	t.Helper()
	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 1)
	return xpacket.ParseEtherPacket(result.Output[0].RawData)
}

// nat64Synthesized returns the IPv6 address the test prefix synthesizes of
// an IPv4 address.
func nat64Synthesized(ipv4 [4]byte) [16]byte {
	address := nat64Prefix96.Addr().As16()
	copy(address[12:], ipv4[:])
	return address
}

func packetWithIPv6RawExt(
	t *testing.T,
	srcIP, dstIP net.IP,
	extFirst byte,
	extPayload []byte,
) gopacket.Packet {
	t.Helper()
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocol(extFirst),
		SrcIP:      srcIP,
		DstIP:      dstIP,
	}
	buf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		buf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6,
		gopacket.Payload(extPayload),
	))
	return gopacket.NewPacket(buf.Bytes(), layers.LayerTypeEthernet, gopacket.Default)
}

func packetWithIPv4RawPayload(
	t *testing.T,
	srcIP, dstIP net.IP,
	proto layers.IPProtocol,
	payload []byte,
) gopacket.Packet {
	t.Helper()
	ip4 := layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: proto,
		SrcIP:    srcIP,
		DstIP:    dstIP,
	}
	buf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		buf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&ip4,
		gopacket.Payload(payload),
	))
	return gopacket.NewPacket(buf.Bytes(), layers.LayerTypeEthernet, gopacket.Default)
}

// TestNAT64_ICMPv6ToIPv4Echo verifies ICMP echo request translation from IPv6
// to IPv4 using service-driven NAT64 configuration.
func TestNAT64_ICMPv6ToIPv4Echo(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      net.ParseIP("2001:db8::10"),
		DstIP:      net.ParseIP("2001:db8::192.0.2.20"),
	}
	icmp6 := layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0)}
	icmp6.SetNetworkLayerForChecksum(&ip6)
	echo6 := layers.ICMPv6Echo{Identifier: 123, SeqNumber: 456}
	payload := gopacket.Payload([]byte("nat64-v6-to-v4"))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &icmp6, &echo6, payload,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)

	ip4Layer := out.Layer(layers.LayerTypeIPv4)
	require.NotNil(t, ip4Layer)
	ip4 := ip4Layer.(*layers.IPv4)
	require.Equal(t, net.ParseIP("192.0.2.10").To4(), ip4.SrcIP.To4())
	require.Equal(t, net.ParseIP("192.0.2.20").To4(), ip4.DstIP.To4())
	require.Equal(t, layers.IPProtocolICMPv4, ip4.Protocol)

	icmp4Layer := out.Layer(layers.LayerTypeICMPv4)
	require.NotNil(t, icmp4Layer)
	icmp4 := icmp4Layer.(*layers.ICMPv4)
	require.Equal(t, uint16(echo6.Identifier), icmp4.Id)
	require.Equal(t, uint16(echo6.SeqNumber), icmp4.Seq)

	app := out.ApplicationLayer()
	require.NotNil(t, app)
	require.Equal(t, []byte(payload), app.Payload())
}

// TestNAT64_ICMPv4ToIPv6Echo verifies ICMP echo request translation from IPv4
// to IPv6 using NAT64 prefix synthesis and mapping lookup.
func TestNAT64_ICMPv4ToIPv6Echo(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.30", "2001:db8::30")))

	ip4 := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4, SrcIP: net.ParseIP("192.0.2.20"), DstIP: net.ParseIP("192.0.2.30")}
	icmp4 := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0), Id: 7, Seq: 9}
	payload := gopacket.Payload([]byte("nat64-v4-to-v6"))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&ip4, &icmp4, payload,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)

	ip6Layer := out.Layer(layers.LayerTypeIPv6)
	require.NotNil(t, ip6Layer)
	ip6 := ip6Layer.(*layers.IPv6)
	synthesized := nat64Synthesized(netip.MustParseAddr("192.0.2.20").As4())
	require.Equal(t, net.IP(synthesized[:]), ip6.SrcIP)
	require.Equal(t, net.ParseIP("2001:db8::30"), ip6.DstIP)
	require.Equal(t, layers.IPProtocolICMPv6, ip6.NextHeader)
}

// TestNAT64_UDPv6ToIPv4 verifies UDP translation from IPv6 to IPv4.
func TestNAT64_UDPv6ToIPv4(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP("2001:db8::10"),
		DstIP:      net.ParseIP("2001:db8::198.51.100.2"),
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 10053}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &udp, gopacket.Payload([]byte{1, 2, 3, 4}),
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	require.NotNil(t, out.Layer(layers.LayerTypeUDP))

	ip4 := out.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, net.ParseIP("192.0.2.10").To4(), ip4.SrcIP.To4())
	require.Equal(t, net.ParseIP("198.51.100.2").To4(), ip4.DstIP.To4())
	udpOut := out.Layer(layers.LayerTypeUDP).(*layers.UDP)
	require.Equal(t, layers.UDPPort(12345), udpOut.SrcPort)
	require.Equal(t, layers.UDPPort(10053), udpOut.DstPort)
}

// TestNAT64_UDPv6NonFirstFragmentToIPv4 verifies non-first IPv6 UDP fragments
// are translated without transport-layer rewrites.
func TestNAT64_UDPv6NonFirstFragmentToIPv4(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolIPv6Fragment,
		SrcIP:      net.ParseIP("2001:db8::10"),
		DstIP:      net.ParseIP("2001:db8::198.51.100.2"),
	}
	frag := layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolUDP,
		FragmentOffset: 2,
		MoreFragments:  true,
		Identification: 0x11223344,
	}
	fragmentPayload := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	pkt := xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6,
		&frag,
		gopacket.Payload(fragmentPayload),
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)

	ip4 := out.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, net.ParseIP("192.0.2.10").To4(), ip4.SrcIP.To4())
	require.Equal(t, net.ParseIP("198.51.100.2").To4(), ip4.DstIP.To4())
	require.Equal(t, layers.IPProtocolUDP, ip4.Protocol)
	require.Equal(t, uint16(28), ip4.Length)
	require.Equal(t, uint16(2), ip4.FragOffset)
	require.True(t, ip4.Flags&layers.IPv4MoreFragments != 0)
	require.Equal(t, fragmentPayload, ip4.Payload)
}

// TestNAT64_IPv6DestinationOptionsBeforeUDP verifies IPv6 packets with a valid
// destination options header before UDP are translated to IPv4 UDP.
func TestNAT64_IPv6DestinationOptionsBeforeUDP(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	srcIP := net.ParseIP("2001:db8::10")
	dstIP := net.ParseIP("2001:db8::198.51.100.2")
	ip6ForChecksum := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolUDP,
		HopLimit:   64,
		SrcIP:      srcIP,
		DstIP:      dstIP,
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 10053}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6ForChecksum))

	udpBuf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		udpBuf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&udp,
		gopacket.Payload([]byte{1, 2, 3, 4}),
	))

	// Destination options header: next header UDP(17), hdr_ext_len=0 (8 bytes).
	dstOptsHdr := []byte{
		byte(layers.IPProtocolUDP), 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
	pkt := packetWithIPv6RawExt(
		t,
		srcIP,
		dstIP,
		byte(layers.IPProtocolIPv6Destination),
		append(dstOptsHdr, udpBuf.Bytes()...),
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	require.NotNil(t, out.Layer(layers.LayerTypeUDP))

	ip4 := out.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, net.ParseIP("192.0.2.10").To4(), ip4.SrcIP.To4())
	require.Equal(t, net.ParseIP("198.51.100.2").To4(), ip4.DstIP.To4())
	require.Equal(t, layers.IPProtocolUDP, ip4.Protocol)
	require.Equal(t, uint16(32), ip4.Length)

	udpOut := out.Layer(layers.LayerTypeUDP).(*layers.UDP)
	require.Equal(t, layers.UDPPort(12345), udpOut.SrcPort)
	require.Equal(t, layers.UDPPort(10053), udpOut.DstPort)
}

// TestNAT64_TCPv4ToIPv6 verifies TCP translation from IPv4 to IPv6.
func TestNAT64_TCPv4ToIPv6(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("198.51.100.9", "2001:db8::9")))

	ip4 := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolTCP, SrcIP: net.ParseIP("203.0.113.4"), DstIP: net.ParseIP("198.51.100.9")}
	tcp := layers.TCP{SrcPort: 40000, DstPort: 443, SYN: true, Seq: 100}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(&ip4))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&ip4, &tcp,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	require.NotNil(t, out.Layer(layers.LayerTypeTCP))

	ip6 := out.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	synthesized := nat64Synthesized(netip.MustParseAddr("203.0.113.4").As4())
	require.Equal(t, net.IP(synthesized[:]), ip6.SrcIP)
	require.Equal(t, net.ParseIP("2001:db8::9"), ip6.DstIP)
	tcpOut := out.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.Equal(t, layers.TCPPort(40000), tcpOut.SrcPort)
	require.Equal(t, layers.TCPPort(443), tcpOut.DstPort)
	require.True(t, tcpOut.SYN)
}

// TestNAT64_TCPv6ToIPv4 verifies TCP translation from IPv6 to IPv4.
func TestNAT64_TCPv6ToIPv4(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolTCP,
		SrcIP:      net.ParseIP("2001:db8::10"),
		DstIP:      net.ParseIP("2001:db8::198.51.100.2"),
	}
	tcp := layers.TCP{SrcPort: 25000, DstPort: 8443, ACK: true, Seq: 200, Ack: 100}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(&ip6))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &tcp,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	require.NotNil(t, out.Layer(layers.LayerTypeTCP))

	ip4 := out.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, net.ParseIP("192.0.2.10").To4(), ip4.SrcIP.To4())
	require.Equal(t, net.ParseIP("198.51.100.2").To4(), ip4.DstIP.To4())
	require.Equal(t, layers.IPProtocolTCP, ip4.Protocol)

	tcpOut := out.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.Equal(t, layers.TCPPort(25000), tcpOut.SrcPort)
	require.Equal(t, layers.TCPPort(8443), tcpOut.DstPort)
	require.True(t, tcpOut.ACK)
}

// TestNAT64_UDPv4ToIPv6 verifies UDP translation from IPv4 to IPv6.
func TestNAT64_UDPv4ToIPv6(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("198.51.100.9", "2001:db8::9")))

	ip4 := layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP("203.0.113.4"), DstIP: net.ParseIP("198.51.100.9")}
	udp := layers.UDP{SrcPort: 12000, DstPort: 5353}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip4))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&ip4, &udp, gopacket.Payload([]byte{9, 8, 7, 6}),
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	require.NotNil(t, out.Layer(layers.LayerTypeUDP))

	ip6 := out.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	synthesized := nat64Synthesized(netip.MustParseAddr("203.0.113.4").As4())
	require.Equal(t, net.IP(synthesized[:]), ip6.SrcIP)
	require.Equal(t, net.ParseIP("2001:db8::9"), ip6.DstIP)
	require.Equal(t, layers.IPProtocolUDP, ip6.NextHeader)

	udpOut := out.Layer(layers.LayerTypeUDP).(*layers.UDP)
	require.Equal(t, layers.UDPPort(12000), udpOut.SrcPort)
	require.Equal(t, layers.UDPPort(5353), udpOut.DstPort)
}

// TestNAT64_UnknownMappingPassThrough verifies mapping-miss pass-through when
// drop_unknown_mapping is disabled.
func TestNAT64_UnknownMappingPassThrough(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t))

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP("2001:db8::dead"),
		DstIP:      net.ParseIP("2001:db8::203.0.113.2"),
	}
	udp := layers.UDP{SrcPort: 1111, DstPort: 2222}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &udp,
	)

	passRes, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, passRes)
	ip6Out := out.Layer(layers.LayerTypeIPv6)
	require.NotNil(t, ip6Out)
	ip6Parsed := ip6Out.(*layers.IPv6)
	require.Equal(t, ip6.SrcIP, ip6Parsed.SrcIP)
	require.Equal(t, ip6.DstIP, ip6Parsed.DstIP)
	require.Equal(t, layers.IPProtocolUDP, ip6Parsed.NextHeader)
}

// TestNAT64_UnknownMappingDrop verifies mapping-miss drop when
// drop_unknown_mapping is enabled.
func TestNAT64_UnknownMappingDrop(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	config := nat64Config(t)
	config.DropUnknownMapping = true
	mustUpdateConfig(t, svc, "nat64-test", config)

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP("2001:db8::dead"),
		DstIP:      net.ParseIP("2001:db8::203.0.113.2"),
	}
	udp := layers.UDP{SrcPort: 1111, DstPort: 2222}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &udp,
	)

	dropRes, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, dropRes.Output)
	require.Len(t, dropRes.Drop, 1)
}

// TestNAT64_DropUnknownPrefix verifies drop_unknown_prefix applies to source
// IPv6 prefix when source mapping is missing in v6->v4 processing.
func TestNAT64_DropUnknownPrefix(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	config := nat64Config(t)
	config.DropUnknownPrefix = true
	mustUpdateConfig(t, svc, "nat64-test", config)

	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP("2001:db9::dead"),
		DstIP:      net.ParseIP("2001:db8::203.0.113.2"),
	}
	udp := layers.UDP{SrcPort: 1111, DstPort: 2222}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6))
	pkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &udp,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)
}

// TestNAT64_RepresentativeDropPaths verifies non-IP, fragmented ICMP, and IPv4
// source-route packets hit NAT64 drop paths.
func TestNAT64_RepresentativeDropPaths(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.30", "2001:db8::30")))

	nonIP := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeARP,
		},
		gopacket.Payload([]byte{0, 1, 2}),
	)
	nonIPRes, err := h.HandlePackets(nonIP)
	require.NoError(t, err)
	require.Len(t, nonIPRes.Drop, 1)

	ip4FragICMP := layers.IPv4{Version: 4, TTL: 64, Flags: layers.IPv4MoreFragments, FragOffset: 1, Protocol: layers.IPProtocolICMPv4, SrcIP: net.ParseIP("192.0.2.20"), DstIP: net.ParseIP("192.0.2.30")}
	fragICMPPkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&ip4FragICMP,
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)},
		gopacket.Payload([]byte{0, 1, 2, 3, 4, 5, 6, 7}),
	)
	fragRes, err := h.HandlePackets(fragICMPPkt)
	require.NoError(t, err)
	require.Len(t, fragRes.Drop, 1)

	ip4WithSR := layers.IPv4{
		Version:  4,
		TTL:      64,
		IHL:      6,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.20"),
		DstIP:    net.ParseIP("192.0.2.30"),
		Options:  []layers.IPv4Option{{OptionType: 0x83, OptionLength: 4, OptionData: []byte{0, 0}}},
	}
	udp := layers.UDP{SrcPort: 1010, DstPort: 2020}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip4WithSR))
	srPkt := xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv4,
		},
		&ip4WithSR,
		&udp,
	)
	srRes, err := h.HandlePackets(srPkt)
	require.NoError(t, err)
	require.Len(t, srRes.Drop, 1)
}

// TestNAT64_IPv6ESPHeader_Dropped verifies packets with IPsec ESP extension
// header are dropped in IPv6 extension-header handling.
func TestNAT64_IPv6ESPHeader_Dropped(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	srcIP := net.ParseIP("2001:db8::10")
	dstIP := net.ParseIP("2001:db8::198.51.100.2")
	espPayload := []byte{0xde, 0xad, 0xbe, 0xef, 0, 0, 0, 1}
	pkt := packetWithIPv6RawExt(t,
		srcIP,
		dstIP,
		byte(layers.IPProtocolESP),
		espPayload,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)
}

// TestNAT64_IPv6RoutingHeaderType0_Dropped verifies Type 0 routing header is
// rejected by IPv6 extension-header processing.
func TestNAT64_IPv6RoutingHeaderType0_Dropped(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	mustUpdateConfig(t, svc, "nat64-test", nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10")))

	srcIP := net.ParseIP("2001:db8::10")
	dstIP := net.ParseIP("2001:db8::198.51.100.2")
	udp := layers.UDP{SrcPort: 2000, DstPort: 3000}
	ip6ForChecksum := layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolUDP,
		HopLimit:   64,
		SrcIP:      srcIP,
		DstIP:      dstIP,
	}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6ForChecksum))
	udpBuf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		udpBuf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&udp,
		gopacket.Payload([]byte{0xaa, 0xbb, 0xcc, 0xdd}),
	))
	// Routing header: next header UDP(17), hdr_ext_len=0, routing type=0.
	routingType0 := []byte{
		byte(layers.IPProtocolUDP), 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
	}
	pkt := packetWithIPv6RawExt(
		t,
		srcIP,
		dstIP,
		byte(layers.IPProtocolIPv6Routing),
		append(routingType0, udpBuf.Bytes()...),
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)
}

// TestNAT64_ICMPv4FragNeededToICMPv6PacketTooBig verifies ICMPv4
// Fragmentation Needed is translated to ICMPv6 Packet Too Big.
func TestNAT64_ICMPv4FragNeededToICMPv6PacketTooBig(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	config := nat64Config(t, nat64Mapping("192.0.2.30", "2001:db8::30"))
	config.Mtu = &nat64pb.MTUConfig{Ipv4Mtu: 1400, Ipv6Mtu: 1500}
	mustUpdateConfig(t, svc, "nat64-test", config)

	innerIP4 := layers.IPv4{
		Version:  4,
		TTL:      32,
		Protocol: layers.IPProtocolUDP,
		SrcIP:    net.ParseIP("192.0.2.30"),
		DstIP:    net.ParseIP("198.51.100.20"),
	}
	innerUDP := layers.UDP{SrcPort: 1234, DstPort: 4321}
	require.NoError(t, innerUDP.SetNetworkLayerForChecksum(&innerIP4))
	innerBuf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		innerBuf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&innerIP4,
		&innerUDP,
	))
	inner := innerBuf.Bytes()
	require.GreaterOrEqual(t, len(inner), 28)

	icmp := make([]byte, 8+28)
	icmp[0] = byte(layers.ICMPv4TypeDestinationUnreachable)
	icmp[1] = 4
	binary.BigEndian.PutUint16(icmp[6:8], 1380)
	copy(icmp[8:], inner[:28])
	pkt := packetWithIPv4RawPayload(
		t,
		net.ParseIP("198.51.100.2"),
		net.ParseIP("192.0.2.30"),
		layers.IPProtocolICMPv4,
		icmp,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	ip6 := out.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	synthesized := nat64Synthesized(netip.MustParseAddr("198.51.100.2").As4())
	require.Equal(t, net.IP(synthesized[:]), ip6.SrcIP)
	require.Equal(t, net.ParseIP("2001:db8::30"), ip6.DstIP)

	l4 := ip6.Payload
	require.GreaterOrEqual(t, len(l4), 8)
	require.Equal(t, byte(2), l4[0]) // ICMPv6 Packet Too Big
	require.Equal(t, byte(0), l4[1])
	require.Equal(t, uint32(1400), binary.BigEndian.Uint32(l4[4:8]))
}

// TestNAT64_ICMPv6PacketTooBigToICMPv4FragNeeded verifies ICMPv6 Packet Too
// Big is translated to ICMPv4 Fragmentation Needed.
func TestNAT64_ICMPv6PacketTooBigToICMPv4FragNeeded(t *testing.T) {
	h, svc := setupNAT64Harness(t)
	config := nat64Config(t, nat64Mapping("192.0.2.30", "2001:db8::30"))
	config.Mtu = &nat64pb.MTUConfig{Ipv4Mtu: 1450, Ipv6Mtu: 1280}
	mustUpdateConfig(t, svc, "nat64-test", config)

	innerIP6 := layers.IPv6{
		Version:    6,
		HopLimit:   32,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP("2001:db8::30"),
		DstIP:      net.ParseIP("2001:db8::198.51.100.2"),
	}
	innerUDP := layers.UDP{SrcPort: 2233, DstPort: 3344}
	require.NoError(t, innerUDP.SetNetworkLayerForChecksum(&innerIP6))
	innerBuf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		innerBuf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		&innerIP6,
		&innerUDP,
	))
	inner := innerBuf.Bytes()
	require.GreaterOrEqual(t, len(inner), 48)

	icmp6 := make([]byte, 8+48)
	icmp6[0] = 2 // Packet Too Big
	icmp6[1] = 0
	binary.BigEndian.PutUint32(icmp6[4:8], 1400)
	copy(icmp6[8:], inner[:48])
	pkt := packetWithIPv6RawExt(
		t,
		net.ParseIP("2001:db8::30"),
		net.ParseIP("2001:db8::198.51.100.2"),
		byte(layers.IPProtocolICMPv6),
		icmp6,
	)

	result, err := h.HandlePackets(pkt)
	require.NoError(t, err)
	out := parseOneOutput(t, result)
	ip4 := out.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, net.ParseIP("192.0.2.30").To4(), ip4.SrcIP.To4())
	require.Equal(t, net.ParseIP("198.51.100.2").To4(), ip4.DstIP.To4())

	l4 := ip4.Payload
	require.GreaterOrEqual(t, len(l4), 8)
	require.Equal(t, byte(layers.ICMPv4TypeDestinationUnreachable), l4[0])
	require.Equal(t, byte(4), l4[1])
	require.Equal(t, uint16(1260), binary.BigEndian.Uint16(l4[6:8]))
}

// TestNAT64_ICMPv6PacketTooBigMTUFloor verifies that the ICMPv4 next-hop MTU
// derived from an ICMPv6 Packet Too Big never underflows below the IPv4
// minimum, regardless of the attacker-controlled wire MTU value.
func TestNAT64_ICMPv6PacketTooBigMTUFloor(t *testing.T) {
	tests := []struct {
		name    string
		wireMTU uint32
		cfg4    uint32
		cfg6    uint32
		want    uint16
	}{
		{name: "underflow_1", wireMTU: 1, cfg4: 1450, cfg6: 1280, want: 68},
		{name: "underflow_19", wireMTU: 19, cfg4: 1450, cfg6: 1280, want: 68},
		{name: "equals_header_delta_20", wireMTU: 20, cfg4: 1450, cfg6: 1280, want: 68},
		{name: "below_ipv4_minimum_21", wireMTU: 21, cfg4: 1450, cfg6: 1280, want: 68},
		{name: "exactly_at_floor_88", wireMTU: 88, cfg4: 1450, cfg6: 1280, want: 68},
		{name: "just_above_floor_89", wireMTU: 89, cfg4: 1450, cfg6: 1280, want: 69},
		{name: "normal_100", wireMTU: 100, cfg4: 1450, cfg6: 1280, want: 80},
		{name: "clamped_by_ipv6_mtu_1400", wireMTU: 1400, cfg4: 1450, cfg6: 1280, want: 1260},
		{name: "rfc1191_remap_wire0", wireMTU: 0, cfg4: 1450, cfg6: 1280, want: 1260},
		{name: "ipv4_unset_wire0_falls_back_to_ipv6", wireMTU: 0, cfg4: 0, cfg6: 1280, want: 1260},
		{name: "both_config_zero_wire0", wireMTU: 0, cfg4: 0, cfg6: 0, want: 68},
		{name: "cap_at_uint16_max", wireMTU: 100000, cfg4: 0, cfg6: 0, want: 65535},
		{name: "tiny_ipv6_config_clamps_to_floor", wireMTU: 1400, cfg4: 1450, cfg6: 10, want: 68},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, svc := setupNAT64Harness(t)
			config := nat64Config(t, nat64Mapping("192.0.2.30", "2001:db8::30"))
			config.Mtu = &nat64pb.MTUConfig{Ipv4Mtu: tt.cfg4, Ipv6Mtu: tt.cfg6}
			mustUpdateConfig(t, svc, "nat64-test", config)

			innerIP6 := layers.IPv6{
				Version:    6,
				HopLimit:   32,
				NextHeader: layers.IPProtocolUDP,
				SrcIP:      net.ParseIP("2001:db8::30"),
				DstIP:      net.ParseIP("2001:db8::198.51.100.2"),
			}
			innerUDP := layers.UDP{SrcPort: 2233, DstPort: 3344}
			require.NoError(t, innerUDP.SetNetworkLayerForChecksum(&innerIP6))
			innerBuf := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializeLayers(
				innerBuf,
				gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
				&innerIP6,
				&innerUDP,
			))
			inner := innerBuf.Bytes()
			require.GreaterOrEqual(t, len(inner), 48)

			icmp6 := make([]byte, 8+48)
			icmp6[0] = 2 // Packet Too Big
			icmp6[1] = 0
			binary.BigEndian.PutUint32(icmp6[4:8], tt.wireMTU)
			copy(icmp6[8:], inner[:48])
			pkt := packetWithIPv6RawExt(
				t,
				net.ParseIP("2001:db8::30"),
				net.ParseIP("2001:db8::198.51.100.2"),
				byte(layers.IPProtocolICMPv6),
				icmp6,
			)

			result, err := h.HandlePackets(pkt)
			require.NoError(t, err)
			out := parseOneOutput(t, result)
			ip4 := out.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
			require.Equal(t, net.ParseIP("192.0.2.30").To4(), ip4.SrcIP.To4())
			require.Equal(t, net.ParseIP("198.51.100.2").To4(), ip4.DstIP.To4())

			l4 := ip4.Payload
			require.GreaterOrEqual(t, len(l4), 8)
			require.Equal(t, byte(layers.ICMPv4TypeDestinationUnreachable), l4[0])
			require.Equal(t, byte(4), l4[1])
			// RFC792 unused field must always be zero.
			require.Equal(t, uint16(0), binary.BigEndian.Uint16(l4[4:6]))
			require.Equal(t, tt.want, binary.BigEndian.Uint16(l4[6:8]))
		})
	}
}

var (
	nat64EmbeddedOuterIPv4 = [4]byte{192, 0, 2, 34}
	nat64EmbeddedMappings  = []struct {
		IPv4 netip.Addr
		IPv6 netip.Addr
	}{
		{netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("2001:db8::4")},
		{netip.MustParseAddr("198.51.100.2"), netip.MustParseAddr("2001:db8::3")},
		{netip.MustParseAddr("198.51.100.3"), netip.MustParseAddr("2001:db8::2")},
		{netip.MustParseAddr("198.51.100.4"), netip.MustParseAddr("2001:db8::1")},
		{netip.MustParseAddr("198.51.100.5"), netip.MustParseAddr("2001:db8::8")},
		{netip.MustParseAddr("198.51.100.6"), netip.MustParseAddr("2001:db8::7")},
		{netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("2001:db8::6")},
		{netip.MustParseAddr("198.51.100.8"), netip.MustParseAddr("2001:db8::5")},
	}
)

// setupNAT64EmbeddedHarness publishes eight mappings under a documentation prefix.
func setupNAT64EmbeddedHarness(t *testing.T) (*dataplaneut.Harness, *nat64.NAT64Service) {
	t.Helper()
	harness, service := setupNAT64Harness(t)
	mustUpdateConfig(t, service, "nat64-test", nat64EmbeddedConfig(t))
	return harness, service
}

// nat64EmbeddedConfig returns the documentation prefix with the eight
// embedded-test mappings into it.
func nat64EmbeddedConfig(t *testing.T) *nat64pb.Config {
	t.Helper()
	config := nat64Config(t)
	for _, mapping := range nat64EmbeddedMappings {
		config.Mappings = append(config.Mappings, nat64Mapping(mapping.IPv4.String(), mapping.IPv6.String()))
	}
	return config
}

// runNAT64RawPacket preserves raw bytes and checks native pool ownership.
func runNAT64RawPacket(t *testing.T, harness *dataplaneut.Harness, packet []byte) *dataplaneut.RawResult {
	t.Helper()
	outstanding := harness.OutstandingMbufs()
	result, err := harness.HandleSegmentedPackets([][]byte{packet})
	require.NoError(t, err)
	require.Equal(t, outstanding, harness.OutstandingMbufs())
	return result
}

// readNAT64MalformedPackets reads the active module's malformed diagnostic.
func readNAT64MalformedPackets(t *testing.T, harness *dataplaneut.Harness) uint64 {
	t.Helper()
	value, err := nat64shm.MalformedPackets(harness.NativeInstance(t), "nat64-test")
	require.NoError(t, err)
	return value
}

// putEther appends a broadcast IPv6 frame header with a fixed source address.
func putEther(buffer []byte) []byte {
	buffer = append(buffer, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	buffer = append(buffer, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00)
	return binary.BigEndian.AppendUint16(buffer, uint16(layers.EthernetTypeIPv6))
}

// putIPv6 appends a fixed-hop-limit header with the declared payload length.
func putIPv6(buffer []byte, payloadLength uint16, protocol layers.IPProtocol, source, destination [16]byte) []byte {
	buffer = binary.BigEndian.AppendUint32(buffer, 0x60000000)
	buffer = binary.BigEndian.AppendUint16(buffer, payloadLength)
	buffer = append(buffer, byte(protocol), 64)
	buffer = append(buffer, source[:]...)
	buffer = append(buffer, destination[:]...)
	return buffer
}

// putICMPv6Header appends eight bytes with zero checksum and reserved fields.
//
// Packet parsing accepts the unchecked checksum, preserving malformed payloads.
func putICMPv6Header(buffer []byte, icmpType, code uint8) []byte {
	buffer = append(buffer, icmpType, code)
	buffer = binary.BigEndian.AppendUint16(buffer, 0)
	return binary.BigEndian.AppendUint32(buffer, 0)
}

// putICMPv6Error wraps an unchanged embedded packet in an IPv6 error frame.
func putICMPv6Error(buffer, embedded []byte) []byte {
	buffer = putEther(buffer)
	buffer = putIPv6(buffer, uint16(8+len(embedded)), layers.IPProtocolICMPv6, nat64EmbeddedMappings[0].IPv6.As16(), nat64Synthesized(nat64EmbeddedOuterIPv4))
	buffer = putICMPv6Header(buffer, layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodeNoRouteToDst)
	return append(buffer, embedded...)
}

// putExtensionHeader appends a minimal eight-byte extension header that
// announces the given next protocol.
func putExtensionHeader(buffer []byte, nextHeader layers.IPProtocol) []byte {
	buffer = append(buffer, byte(nextHeader), 0)
	return append(buffer, 0, 0, 0, 0, 0, 0)
}

// putFragmentHeader appends a zero-identification Fragment header that
// announces the given next protocol and places the fragment data at the given
// offset in eight-byte units, with the More Fragments flag as given.
func putFragmentHeader(buffer []byte, nextHeader layers.IPProtocol, offset uint16, moreFragments bool) []byte {
	fragmentData := offset << 3
	if moreFragments {
		fragmentData |= 1
	}
	buffer = append(buffer, byte(nextHeader), 0)
	buffer = binary.BigEndian.AppendUint16(buffer, fragmentData)
	return binary.BigEndian.AppendUint32(buffer, 0)
}

// putUDPHeader appends a checksum-less UDP header without payload.
func putUDPHeader(buffer []byte) []byte {
	buffer = binary.BigEndian.AppendUint16(buffer, 53)
	buffer = binary.BigEndian.AppendUint16(buffer, 53)
	buffer = binary.BigEndian.AppendUint16(buffer, 8)
	return binary.BigEndian.AppendUint16(buffer, 0)
}

// putExtensionFrame returns an IPv6 frame whose header declares the given
// payload length and announces the given extension header type, then holds the
// given extension header and the given trailing bytes.
func putExtensionFrame(declaredLength uint16, headerType layers.IPProtocol, header, tail []byte) []byte {
	frame := putIPv6(
		putEther(nil),
		declaredLength,
		headerType,
		nat64EmbeddedMappings[0].IPv6.As16(),
		nat64Synthesized(nat64EmbeddedOuterIPv4),
	)
	frame = append(frame, header...)
	return append(frame, tail...)
}

// Test_NAT64_ICMPv6EmbeddedFragTruncatedDropped verifies that a one-byte
// embedded Fragment header is dropped and counted as malformed.
func Test_NAT64_ICMPv6EmbeddedFragTruncatedDropped(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	// Embedded original packet: an IPv6 header announcing a Fragment
	// header, followed by exactly one byte of it.
	embedded := putIPv6(nil, 1, layers.IPProtocolIPv6Fragment, nat64EmbeddedMappings[0].IPv6.As16(), nat64EmbeddedMappings[1].IPv6.As16())
	embedded = append(embedded, byte(layers.IPProtocolNoNextHeader))
	require.Len(t, embedded, 41)

	packet := putEther(nil)
	packet = putIPv6(packet, uint16(8+len(embedded)), layers.IPProtocolICMPv6, nat64EmbeddedMappings[0].IPv6.As16(), nat64Synthesized(nat64EmbeddedOuterIPv4))
	packet = putICMPv6Header(packet, layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodeNoRouteToDst)
	packet = append(packet, embedded...)

	result := runNAT64RawPacket(t, harness, packet)

	require.Empty(t, result.Output, "truncated embedded Fragment header must not be forwarded")
	require.Len(t, result.Drop, 1, "expected a drop for the truncated embedded Fragment header")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))
}

// Test_NAT64_ICMPv6EmbeddedExtTruncatedCountedMalformed verifies that a
// one-byte embedded Hop-by-Hop header is dropped and counted as malformed.
//
// Dropping alone does not prove that the bounds guard rejected the short header.
func Test_NAT64_ICMPv6EmbeddedExtTruncatedCountedMalformed(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	embedded := putIPv6(nil, 1, layers.IPProtocolIPv6HopByHop, nat64EmbeddedMappings[0].IPv6.As16(), nat64EmbeddedMappings[1].IPv6.As16())
	embedded = append(embedded, 0)
	require.Len(t, embedded, 41)

	packet := putEther(nil)
	packet = putIPv6(packet, uint16(8+len(embedded)), layers.IPProtocolICMPv6, nat64EmbeddedMappings[0].IPv6.As16(), nat64Synthesized(nat64EmbeddedOuterIPv4))
	packet = putICMPv6Header(packet, layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodeNoRouteToDst)
	packet = append(packet, embedded...)

	result := runNAT64RawPacket(t, harness, packet)

	require.Empty(t, result.Output, "truncated embedded extension header must not be forwarded")
	require.Len(t, result.Drop, 1, "expected a drop for the truncated embedded extension header")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))
}

// Test_NAT64_ICMPv6EmbeddedICMPv6TruncatedCountedMalformed verifies that
// a complete Hop-by-Hop header followed by four ICMPv6 bytes is malformed.
func Test_NAT64_ICMPv6EmbeddedICMPv6TruncatedCountedMalformed(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	// A complete Hop-by-Hop header reaches the embedded ICMPv6 guard.
	embedded := putIPv6(nil, 12, layers.IPProtocolIPv6HopByHop, nat64EmbeddedMappings[0].IPv6.As16(), nat64EmbeddedMappings[1].IPv6.As16())
	embedded = append(embedded, byte(layers.IPProtocolICMPv6), 0, 0, 0, 0, 0, 0, 0)
	embedded = append(embedded, layers.ICMPv6TypeEchoRequest, 0, 0, 0)
	require.Len(t, embedded, 52)

	packet := putICMPv6Error(nil, embedded)
	result := runNAT64RawPacket(t, harness, packet)

	require.Empty(t, result.Output, "truncated embedded ICMPv6 header must not be forwarded")
	require.Len(t, result.Drop, 1, "expected a drop for the truncated embedded ICMPv6 header")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))
}

// Test_NAT64_ICMPv6EmbeddedUDPTruncatedCountedMalformed verifies that
// a four-byte embedded UDP header is dropped and counted as malformed.
func Test_NAT64_ICMPv6EmbeddedUDPTruncatedCountedMalformed(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	embedded := putIPv6(nil, 4, layers.IPProtocolUDP, nat64EmbeddedMappings[0].IPv6.As16(), nat64EmbeddedMappings[1].IPv6.As16())
	embedded = append(embedded, 0, 0, 0, 0)
	require.Len(t, embedded, 44)

	packet := putICMPv6Error(nil, embedded)
	result := runNAT64RawPacket(t, harness, packet)

	require.Empty(t, result.Output, "truncated embedded UDP header must not be forwarded")
	require.Len(t, result.Drop, 1, "expected a drop for the truncated embedded UDP header")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))
}

// Test_NAT64_ICMPv6EmbeddedTCPCutShortTranslated verifies that an embedded
// IPv6 packet quoting twelve bytes of a TCP header is forwarded with the
// partial header carried over.
//
// A router quotes the start of the offending segment, so the quote ends
// inside the TCP header. The quoted IPv4 header reports the whole segment and
// the quoted bytes stay as they are: the quote holds neither the checksum
// field nor the segment it covers.
func Test_NAT64_ICMPv6EmbeddedTCPCutShortTranslated(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	// Ports, sequence number, acknowledgement number and the first byte
	// of the data offset of a 1480-byte segment.
	tcpPrefix := []byte{
		0x01, 0xbb, 0xc3, 0x50,
		0x11, 0x22, 0x33, 0x44,
		0x55, 0x66, 0x77, 0x88,
	}
	embedded := putIPv6(nil, 1480, layers.IPProtocolTCP, nat64Synthesized(nat64EmbeddedOuterIPv4), nat64EmbeddedMappings[0].IPv6.As16())
	embedded = append(embedded, tcpPrefix...)

	packet := putICMPv6Error(nil, embedded)
	result := runNAT64RawPacket(t, harness, packet)

	require.Len(t, result.Output, 1, "expected the translated ICMPv4 error to be forwarded")
	require.Empty(t, result.Drop, "a cut-short embedded TCP header must not drop")
	require.EqualValues(t, 0, readNAT64MalformedPackets(t, harness))

	// The translated embedded IPv4 header follows ether(14) + ipv4(20) +
	// icmp(8) in the output packet, the quoted TCP bytes follow it.
	const embeddedIPv4Offset = 14 + 20 + 8
	output := result.Output[0]
	require.GreaterOrEqual(t, len(output), embeddedIPv4Offset+20+len(tcpPrefix))

	embeddedIPv4 := output[embeddedIPv4Offset : embeddedIPv4Offset+20]
	require.EqualValues(t, 1500, binary.BigEndian.Uint16(embeddedIPv4[2:4]), "translated embedded IPv4 total length is wrong")
	require.EqualValues(t, layers.IPProtocolTCP, embeddedIPv4[9], "translated embedded IPv4 protocol is wrong")
	require.Equal(t, nat64EmbeddedOuterIPv4[:], embeddedIPv4[12:16], "translated embedded IPv4 source is wrong")
	hostIPv4 := nat64EmbeddedMappings[0].IPv4.As4()
	require.Equal(t, hostIPv4[:], embeddedIPv4[16:20], "translated embedded IPv4 destination is wrong")
	require.Equal(t, tcpPrefix, output[embeddedIPv4Offset+20:embeddedIPv4Offset+20+len(tcpPrefix)], "quoted TCP header bytes were changed")
}

// Test_NAT64_ICMPv6EmbeddedExtFragTranslated verifies that complete
// embedded extensions preserve translated addresses and fragment fields.
func Test_NAT64_ICMPv6EmbeddedExtFragTranslated(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	// Six option bytes complete an eight-byte Hop-by-Hop header.
	hopOptions := []byte{byte(layers.IPProtocolIPv6Fragment), 0, 0, 0, 0, 0, 0, 0}

	fragment := []byte{byte(layers.IPProtocolICMPv6), 0}
	fragment = binary.BigEndian.AppendUint16(fragment, (2<<3)|1)
	fragment = binary.BigEndian.AppendUint32(fragment, 0x12345678)

	embeddedICMPv6 := putICMPv6Header(nil, layers.ICMPv6TypeEchoRequest, 0)

	embeddedPayload := append(append([]byte{}, hopOptions...), fragment...)
	embeddedPayload = append(embeddedPayload, embeddedICMPv6...)

	embedded := putIPv6(nil, uint16(len(embeddedPayload)), layers.IPProtocolIPv6HopByHop, nat64EmbeddedMappings[0].IPv6.As16(), nat64EmbeddedMappings[1].IPv6.As16())
	embedded = append(embedded, embeddedPayload...)

	packet := putEther(nil)
	packet = putIPv6(packet, uint16(8+len(embedded)), layers.IPProtocolICMPv6, nat64EmbeddedMappings[0].IPv6.As16(), nat64Synthesized(nat64EmbeddedOuterIPv4))
	packet = putICMPv6Header(packet, layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodeNoRouteToDst)
	packet = append(packet, embedded...)

	result := runNAT64RawPacket(t, harness, packet)

	require.Len(t, result.Output, 1, "expected the translated ICMPv6 error to be forwarded")
	require.Empty(t, result.Drop, "well-formed embedded extension and Fragment headers must not drop")
	require.EqualValues(t, 0, readNAT64MalformedPackets(t, harness))

	output := result.Output[0]
	require.GreaterOrEqual(t, len(output), 14+20)

	// The outer translated IPv4 header follows the 14-byte Ethernet header;
	// its source and destination are its last 8 bytes.
	outerIPv4 := output[14 : 14+20]
	require.Equal(t, []byte{198, 51, 100, 1}, outerIPv4[12:16], "translated outer IPv4 source is wrong")
	require.Equal(t, nat64EmbeddedOuterIPv4[:], outerIPv4[16:20], "translated outer IPv4 destination is wrong")

	// The translated embedded IPv4 header follows ether(14) + ipv4(20) +
	// icmp(8) in the output packet.
	const embeddedIPv4Offset = 14 + 20 + 8
	require.GreaterOrEqual(t, len(output), embeddedIPv4Offset+20)

	embeddedIPv4 := output[embeddedIPv4Offset : embeddedIPv4Offset+20]

	// The quoted packet loses its two extension headers; the IPv4
	// identification is the low-order half of the IPv6 one, and the
	// fragment offset keeps its eight-octet units next to the
	// more-fragments flag.
	require.EqualValues(t, 28, binary.BigEndian.Uint16(embeddedIPv4[2:4]), "translated embedded IPv4 total length is wrong")
	require.EqualValues(t, 0x5678, binary.BigEndian.Uint16(embeddedIPv4[4:6]), "translated embedded Fragment identification is wrong")
	require.EqualValues(t, 2|0x2000, binary.BigEndian.Uint16(embeddedIPv4[6:8]), "translated embedded Fragment offset is wrong")
}

// Test_NAT64_MalformedDiagnosticFollowsPublishedConfig verifies that replacing
// a module resets its diagnostic and subsequent packets count on the new config.
func Test_NAT64_MalformedDiagnosticFollowsPublishedConfig(t *testing.T) {
	harness, service := setupNAT64EmbeddedHarness(t)
	embedded := putIPv6(nil, 4, layers.IPProtocolUDP, nat64EmbeddedMappings[0].IPv6.As16(), nat64EmbeddedMappings[1].IPv6.As16())
	embedded = append(embedded, 0, 0, 0, 0)
	packet := putICMPv6Error(nil, embedded)

	result := runNAT64RawPacket(t, harness, packet)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))

	generation := harness.PublishedGeneration()
	config := nat64EmbeddedConfig(t)
	config.Mtu = &nat64pb.MTUConfig{Ipv4Mtu: 1500, Ipv6Mtu: 1500}
	mustUpdateConfig(t, service, "nat64-test", config)
	require.Greater(t, harness.PublishedGeneration(), generation)
	require.Zero(t, readNAT64MalformedPackets(t, harness))

	result = runNAT64RawPacket(t, harness, packet)
	require.Empty(t, result.Output)
	require.Len(t, result.Drop, 1)
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))
}

// Test_NAT64_IPv6ExtensionHeadersOutsideDeclaredPayload verifies that
// extension headers reaching the end of the declared payload drop the packet
// as malformed when an upper-layer header is still expected.
//
// The frame parser accepts bytes past the declared payload, so the headers
// beyond it ride in the frame tail: their length subtracted from the declared
// payload length wrapped into the IPv4 total length. It also stops after a
// non-initial Fragment header while the translation walk goes on, so fragment
// payload that looks like a header reaches the guards inside the walk.
func Test_NAT64_IPv6ExtensionHeadersOutsideDeclaredPayload(t *testing.T) {
	// Sixteen bytes long: the length field counts eight-byte units beyond the first.
	longDestinationOptions := append(putExtensionHeader(nil, layers.IPProtocolUDP), make([]byte, 8)...)
	longDestinationOptions[1] = 1

	for _, tc := range []struct {
		name           string
		declaredLength uint16
		headerType     layers.IPProtocol
		header         []byte
		tail           []byte
	}{
		{
			name:           "second extension header beyond the declared payload",
			declaredLength: 8,
			headerType:     layers.IPProtocolIPv6HopByHop,
			header:         putExtensionHeader(nil, layers.IPProtocolIPv6Destination),
			tail:           slices.Concat(putExtensionHeader(nil, layers.IPProtocolUDP), putUDPHeader(nil)),
		},
		{
			name:           "fragment header beyond the declared payload",
			declaredLength: 8,
			headerType:     layers.IPProtocolIPv6HopByHop,
			header:         putExtensionHeader(nil, layers.IPProtocolIPv6Fragment),
			tail:           slices.Concat(putFragmentHeader(nil, layers.IPProtocolUDP, 0, false), putUDPHeader(nil)),
		},
		{
			name:           "upper-layer header beyond the declared payload",
			declaredLength: 8,
			headerType:     layers.IPProtocolIPv6HopByHop,
			header:         putExtensionHeader(nil, layers.IPProtocolUDP),
			tail:           putUDPHeader(nil),
		},
		{
			name:           "frame ends with the extension header",
			declaredLength: 8,
			headerType:     layers.IPProtocolIPv6HopByHop,
			header:         putExtensionHeader(nil, layers.IPProtocolICMPv6),
		},
		{
			name:           "fragment payload as a header ending beyond the declared payload",
			declaredLength: 16,
			headerType:     layers.IPProtocolIPv6Fragment,
			header:         putFragmentHeader(nil, layers.IPProtocolIPv6Destination, 1, true),
			tail:           slices.Concat(longDestinationOptions, putUDPHeader(nil)),
		},
		{
			name:           "fragment payload as a one-byte header",
			declaredLength: 9,
			headerType:     layers.IPProtocolIPv6Fragment,
			header:         putFragmentHeader(nil, layers.IPProtocolIPv6Destination, 1, true),
			tail:           []byte{byte(layers.IPProtocolUDP)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			frame := putExtensionFrame(tc.declaredLength, tc.headerType, tc.header, tc.tail)

			result := runNAT64RawPacket(t, harness, frame)

			require.Empty(t, result.Output, "no upper-layer header inside the declared payload must be forwarded")
			require.Len(t, result.Drop, 1, "expected the packet to be dropped")
			require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness))
		})
	}
}

// Test_NAT64_IPv6ExtensionHeadersInsideDeclaredPayload verifies that
// extension headers ending before the declared payload still translate, with
// the bytes past the declared payload left out of the IPv4 total length.
func Test_NAT64_IPv6ExtensionHeadersInsideDeclaredPayload(t *testing.T) {
	for _, tc := range []struct {
		name string
		tail []byte
	}{
		{name: "frame ends at the declared payload"},
		{name: "frame carries bytes past the declared payload", tail: make([]byte, 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)

			// Eight bytes of extension header and eight of UDP fill the declared payload.
			frame := putExtensionFrame(
				16,
				layers.IPProtocolIPv6HopByHop,
				putExtensionHeader(nil, layers.IPProtocolUDP),
				slices.Concat(putUDPHeader(nil), tc.tail),
			)

			result := runNAT64RawPacket(t, harness, frame)

			require.Len(t, result.Output, 1, "expected the packet to be translated")
			require.Empty(t, result.Drop)
			require.EqualValues(t, 0, readNAT64MalformedPackets(t, harness))

			// The IPv4 header follows the 14-byte Ethernet header.
			const (
				ethernetHeaderLength = 14
				ipv4HeaderLength     = 20
				totalLengthOffset    = ethernetHeaderLength + 2
			)
			output := result.Output[0]
			require.GreaterOrEqual(t, len(output), totalLengthOffset+2)
			require.EqualValues(
				t,
				ipv4HeaderLength+8,
				binary.BigEndian.Uint16(output[totalLengthOffset:totalLengthOffset+2]),
				"IPv4 total length",
			)
		})
	}
}

// Test_NAT64_IPv6NoNextHeaderEndingDeclaredPayload verifies that a packet
// whose last header announces No Next Header translates to an empty IPv4
// packet when the extension headers end with the declared payload.
//
// Such a packet is complete without an upper-layer header, whether or not
// padding follows it in the frame.
func Test_NAT64_IPv6NoNextHeaderEndingDeclaredPayload(t *testing.T) {
	headerOnly := putIPv6(
		putEther(nil),
		0,
		layers.IPProtocolNoNextHeader,
		nat64EmbeddedMappings[0].IPv6.As16(),
		nat64Synthesized(nat64EmbeddedOuterIPv4),
	)
	padding := make([]byte, 6)

	for _, tc := range []struct {
		name  string
		frame []byte
	}{
		{
			name:  "header-only packet with Ethernet padding",
			frame: slices.Concat(headerOnly, padding),
		},
		{
			name: "extension headers ending the declared payload",
			frame: putExtensionFrame(
				8,
				layers.IPProtocolIPv6HopByHop,
				putExtensionHeader(nil, layers.IPProtocolNoNextHeader),
				nil,
			),
		},
		{
			name: "extension headers ending the declared payload with Ethernet padding",
			frame: putExtensionFrame(
				8,
				layers.IPProtocolIPv6HopByHop,
				putExtensionHeader(nil, layers.IPProtocolNoNextHeader),
				padding,
			),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)

			result := runNAT64RawPacket(t, harness, tc.frame)

			require.Len(t, result.Output, 1, "expected the packet to be translated")
			require.Empty(t, result.Drop)
			require.EqualValues(t, 0, readNAT64MalformedPackets(t, harness))

			// The IPv4 header follows the 14-byte Ethernet header.
			const ethernetHeaderLength = 14
			const ipv4HeaderLength = 20
			output := result.Output[0]
			require.GreaterOrEqual(t, len(output), ethernetHeaderLength+ipv4HeaderLength)
			require.EqualValues(
				t,
				ipv4HeaderLength,
				binary.BigEndian.Uint16(output[ethernetHeaderLength+2:ethernetHeaderLength+4]),
				"IPv4 total length",
			)
			require.EqualValues(t, layers.IPProtocolNoNextHeader, output[ethernetHeaderLength+9], "IPv4 protocol")
		})
	}
}

// nat64ConfigOfSizes returns a config of the given counts of /96 prefixes
// and mappings, the mappings spread over the prefixes in turn.
func nat64ConfigOfSizes(t *testing.T, prefixCount, mappingCount int) *nat64pb.Config {
	t.Helper()

	config := &nat64pb.Config{}
	for idx := range prefixCount {
		address := [16]byte{0x20, 0x01, 0x0d, 0xb8, 4: byte(idx)}
		prefix, err := commonpb.NewIPv6PrefixFromPrefix(netip.PrefixFrom(netip.AddrFrom16(address), 96))
		require.NoError(t, err)
		config.Prefixes = append(config.Prefixes, prefix)
	}
	for idx := range mappingCount {
		config.Mappings = append(config.Mappings, &nat64pb.Mapping{
			Ipv4:        commonpb.NewIPv4Address([4]byte{198, 51, 100, byte(idx + 1)}),
			Ipv6:        commonpb.NewIPv6Address([16]byte{0x20, 0x01, 0x0d, 0xb8, 0xff, 15: byte(idx + 1)}),
			PrefixIndex: uint32(idx % prefixCount),
		})
	}
	return config
}

// Test_NAT64_ReplaceAndDeleteGiveBackEveryByte verifies that replacing and
// then deleting a configuration gives the agent back every byte its builds
// took.
//
// Five prefixes and nine mappings fill neither growable array to a power
// of two, so each array must go back at the capacity it grew to.
func Test_NAT64_ReplaceAndDeleteGiveBackEveryByte(t *testing.T) {
	harness, agent := newNAT64Harness(t)
	service := nat64.NewNAT64Service(newNAT64Backend(t, harness, agent))
	allocator := &harness.NativeAgent(t, agent).Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)
	config := nat64ConfigOfSizes(t, 5, 9)

	mustUpdateConfig(t, service, "nat64-test", config)
	mustUpdateConfig(t, service, "nat64-test", config)
	_, err := service.DeleteConfig(t.Context(), &nat64pb.DeleteConfigRequest{Name: "nat64-test"})
	require.NoError(t, err)

	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
}

// Test_NAT64_RefusesInvalidUpdates verifies that the service refuses an
// update the build cannot take as an invalid argument, the agent keeping
// every byte.
//
// The calls go to the service directly, past the request validation of
// the gateway, so the refusals are the builder's.
func Test_NAT64_RefusesInvalidUpdates(t *testing.T) {
	cases := []struct {
		name   string
		config string
		mtu    *nat64pb.MTUConfig
	}{
		{name: "module name without room for its terminator", config: strings.Repeat("n", len(layout.CpModule{}.Name))},
		{name: "ipv4 mtu above its field", mtu: &nat64pb.MTUConfig{Ipv4Mtu: nat64pb.MaxMTU + 1, Ipv6Mtu: 1280}},
		{name: "ipv6 mtu above its field", mtu: &nat64pb.MTUConfig{Ipv4Mtu: 1450, Ipv6Mtu: nat64pb.MaxMTU + 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, agent := newNAT64Harness(t)
			service := nat64.NewNAT64Service(newNAT64Backend(t, harness, agent))
			allocator := &harness.NativeAgent(t, agent).Agent.BlockAllocator
			free := shmalloc.FreeSize(allocator)
			config := nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10"))
			config.Mtu = tc.mtu

			_, err := service.UpdateConfig(t.Context(), &nat64pb.UpdateConfigRequest{
				Name:   cmp.Or(tc.config, "nat64-test"),
				Config: config,
			})

			require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
		})
	}
}

// Test_NAT64_FailedUpdateKeepsThePublishedConfig verifies that an update
// the agent's memory cannot hold fails as exhausted and changes nothing.
//
// The update gives back every byte it took, and the published
// configuration keeps translating.
func Test_NAT64_FailedUpdateKeepsThePublishedConfig(t *testing.T) {
	harness, agent := newNAT64Harness(t)
	service := nat64.NewNAT64Service(newNAT64Backend(t, harness, agent))
	config := nat64Config(t, nat64Mapping("192.0.2.10", "2001:db8::10"))
	mustUpdateConfig(t, service, "nat64-test", config)
	wireNAT64Pipeline(t, harness, agent, "nat64-test")
	allocator := &harness.NativeAgent(t, agent).Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	restore := nativetest.LeaveOnly(t, allocator)
	_, err := service.UpdateConfig(t.Context(), &nat64pb.UpdateConfigRequest{Name: "nat64-test", Config: config})
	restore()

	require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
	ip6 := layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP("2001:db8::10"),
		DstIP:      net.ParseIP("2001:db8::198.51.100.2"),
	}
	udp := layers.UDP{SrcPort: 12345, DstPort: 10053}
	require.NoError(t, udp.SetNetworkLayerForChecksum(&ip6))
	result, err := harness.HandlePackets(xpacket.LayersToPacket(t,
		&layers.Ethernet{
			SrcMAC:       xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55")),
			DstMAC:       xerror.Unwrap(net.ParseMAC("66:77:88:99:aa:bb")),
			EthernetType: layers.EthernetTypeIPv6,
		},
		&ip6, &udp, gopacket.Payload([]byte{1, 2, 3, 4}),
	))
	require.NoError(t, err)
	ip4 := parseOneOutput(t, result).Layer(layers.LayerTypeIPv4)
	require.NotNil(t, ip4, "the published configuration still translates")
	require.Equal(t, net.ParseIP("192.0.2.10").To4(), ip4.(*layers.IPv4).SrcIP.To4())
}

// The ICMPv6 types the translation drops that gopacket names no constant
// for.
const (
	icmpv6RouterRenumbering   = 138
	icmpv6ExtendedEchoRequest = 160
	icmpv6ExtendedEchoReply   = 161
)

// The payload and ports of the translation cases.
const (
	translationPayload    = "0123456789"
	translationSourcePort = 12345
	translationUDPPort    = 53
	translationTCPPort    = 80
)

// The addresses of the frames of the translation cases.
var (
	hostMAC      = net.HardwareAddr{0x02, 0, 0, 0, 0, 0}
	broadcastMAC = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
)

// quotedData returns the eight bytes of 0x42 that follow the transport
// header of a packet an ICMP error quotes.
func quotedData() gopacket.Payload {
	return bytes.Repeat([]byte{0x42}, 8)
}

// serialize returns the bytes of the layers with their lengths and
// checksums computed, those of the transport layers against the
// pseudo-header of a network layer leading them.
func serialize(t *testing.T, stack ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return serializeWith(t, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, stack)
}

// serializeAsSet is serialize with the lengths as the layers set them,
// right or wrong.
func serializeAsSet(t *testing.T, stack ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return serializeWith(t, gopacket.SerializeOptions{ComputeChecksums: true}, stack)
}

// serializeWith serializes the layers with the options.
func serializeWith(t *testing.T, options gopacket.SerializeOptions, stack []gopacket.SerializableLayer) []byte {
	t.Helper()
	if network, ok := stack[0].(gopacket.NetworkLayer); ok {
		withChecksums(t, network, stack[1:])
	}
	buffer := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(buffer, options, stack...))
	return buffer.Bytes()
}

// ethernet returns the header of a broadcast frame of the ether type from
// 02:00:00:00:00:00.
func ethernet(etherType layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{SrcMAC: hostMAC, DstMAC: broadcastMAC, EthernetType: etherType}
}

// ipv4 returns the header of an IPv4 packet of the protocol between the
// addresses with a time to live of 64, sized only by fixed lengths.
func ipv4(protocol layers.IPProtocol, source, destination [4]byte) *layers.IPv4 {
	return &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Protocol: protocol, SrcIP: source[:], DstIP: destination[:]}
}

// ipv6 returns the header of an IPv6 packet of the next header between the
// addresses with a hop limit of 64, sized only by fixed lengths.
func ipv6(nextHeader layers.IPProtocol, source, destination [16]byte) *layers.IPv6 {
	return &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: nextHeader, SrcIP: source[:], DstIP: destination[:]}
}

// withChecksums points the checksum of every upper layer that covers a
// pseudo-header at the network header.
func withChecksums(t *testing.T, network gopacket.NetworkLayer, upper []gopacket.SerializableLayer) {
	t.Helper()
	type pseudoHeaderChecksum interface {
		SetNetworkLayerForChecksum(gopacket.NetworkLayer) error
	}
	for _, layer := range upper {
		if transport, ok := layer.(pseudoHeaderChecksum); ok {
			require.NoError(t, transport.SetNetworkLayerForChecksum(network))
		}
	}
}

// packet4 returns an IPv4 packet of the protocol between the addresses
// carrying the upper layers, as an ICMP error quotes it.
func packet4(t *testing.T, protocol layers.IPProtocol, source, destination [4]byte, upper ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return serialize(t, append([]gopacket.SerializableLayer{ipv4(protocol, source, destination)}, upper...)...)
}

// packet6 is packet4 over IPv6.
func packet6(t *testing.T, nextHeader layers.IPProtocol, source, destination [16]byte, upper ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return serialize(t, append([]gopacket.SerializableLayer{ipv6(nextHeader, source, destination)}, upper...)...)
}

// ethernetFrame returns the packet in a broadcast frame of the ether type
// from 02:00:00:00:00:00, without the padding gopacket gives a short frame,
// so a translated frame compares whole.
func ethernetFrame(t *testing.T, etherType layers.EthernetType, packet []byte) []byte {
	t.Helper()
	return serialize(t, ethernet(etherType), gopacket.Payload(packet))[:14+len(packet)]
}

// frame4 returns packet4 in a frame.
func frame4(t *testing.T, protocol layers.IPProtocol, source, destination [4]byte, upper ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return ethernetFrame(t, layers.EthernetTypeIPv4, packet4(t, protocol, source, destination, upper...))
}

// frame6 returns packet6 in a frame.
func frame6(t *testing.T, nextHeader layers.IPProtocol, source, destination [16]byte, upper ...gopacket.SerializableLayer) []byte {
	t.Helper()
	return ethernetFrame(t, layers.EthernetTypeIPv6, packet6(t, nextHeader, source, destination, upper...))
}

// udpHeader returns the header of a datagram from the translation cases'
// source port to the DNS port.
func udpHeader() *layers.UDP {
	return &layers.UDP{SrcPort: translationSourcePort, DstPort: translationUDPPort}
}

// tcpSyn returns the header of a SYN from the translation cases' source
// port to port 80, sequence one and a window of 8192, of no options.
func tcpSyn() *layers.TCP {
	return &layers.TCP{
		SrcPort:    translationSourcePort,
		DstPort:    translationTCPPort,
		Seq:        1,
		DataOffset: 5,
		SYN:        true,
		Window:     8192,
	}
}

// echo4 returns the header of an ICMP echo message of the type with the
// identifier and sequence number.
func echo4(icmpType uint8, identifier, sequence uint16) *layers.ICMPv4 {
	return &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(icmpType, 0), Id: identifier, Seq: sequence}
}

// echo6 returns the headers of an ICMPv6 echo message of the type with the
// identifier and sequence number.
func echo6(icmpType uint8, identifier, sequence uint16) []gopacket.SerializableLayer {
	return []gopacket.SerializableLayer{
		&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(icmpType, 0)},
		&layers.ICMPv6Echo{Identifier: identifier, SeqNumber: sequence},
	}
}

// runNAT64Frame runs one frame in an mbuf of the harness pool, as a port
// receives it, and checks that the round leaves no mbuf behind.
func runNAT64Frame(t *testing.T, harness *dataplaneut.Harness, frame []byte) *dataplaneut.FrameResult {
	t.Helper()
	outstanding := harness.OutstandingMbufs()
	result, err := harness.HandleFramesOnDevice(0, 0, frame)
	require.NoError(t, err)
	require.Equal(t, outstanding, harness.OutstandingMbufs())
	return result
}

// requirePassedUnchanged fails unless the frame is put out as it came,
// byte for byte, and nothing is dropped.
func requirePassedUnchanged(t *testing.T, harness *dataplaneut.Harness, frame []byte) {
	t.Helper()
	requireTranslated(t, harness, frame, frame)
}

// requireTranslated fails unless the frame is put out as the wanted one and
// nothing is dropped.
func requireTranslated(t *testing.T, harness *dataplaneut.Harness, frame, want []byte) {
	t.Helper()
	result := runNAT64Frame(t, harness, frame)
	require.Empty(t, result.Drop, "the frame is not dropped")
	require.Len(t, result.Output, 1, "the frame is put out")
	requirePutOut(t, frame, want, result.Output[0])
}

// requirePutOut fails unless the frame put out for the input frame is the
// wanted one, byte for byte, the identifications of the unfragmented
// translations apart.
//
// Their identifications come from the module's counter and differ from
// packet to packet;
// Test_NAT64_NumbersTheIdentificationsOfUnfragmentedTranslations pins them.
// Here the wanted frame takes the identification the frame put out carries,
// the checksum of its header summed anew, so that every other byte and that
// checksum are still compared. A packet whose Fragment Header follows its
// IPv6 header directly keeps the identification of that header and is
// compared whole.
func requirePutOut(t *testing.T, input, want, got []byte) {
	t.Helper()
	require.Equal(t, adoptIdentifications(input, want, got), got, "the frame put out")
}

// adoptIdentifications returns the frame wanted for the IPv6 input frame with
// the identifications the frame put out carries in its unfragmented IPv4
// headers, the checksum of each summed anew: the outer one, and the one
// quoted in an error when the quote holds its header.
func adoptIdentifications(input, want, got []byte) []byte {
	const linkHeader, ipv6Header, ipv4Header, icmp6Header = 14, 40, 20, 8
	if len(input) < linkHeader+ipv6Header ||
		binary.BigEndian.Uint16(input[12:14]) != uint16(layers.EthernetTypeIPv6) ||
		len(want) < linkHeader+ipv4Header ||
		binary.BigEndian.Uint16(want[12:14]) != uint16(layers.EthernetTypeIPv4) ||
		len(got) < len(want) {
		return want
	}

	adopted := slices.Clone(want)
	adopt := func(header int) {
		copy(adopted[header+4:header+6], got[header+4:header+6])
		binary.BigEndian.PutUint16(adopted[header+10:], ipv4HeaderChecksum(adopted[header:header+ipv4Header]))
	}
	if input[linkHeader+6] != uint8(layers.IPProtocolIPv6Fragment) {
		adopt(linkHeader)
	}
	// An error quotes a packet behind its own header, over IPv6 in the
	// input and over IPv4 in the frames put out.
	const quotedInput, quotedOutput = linkHeader + ipv6Header + icmp6Header, linkHeader + ipv4Header + icmp6Header
	if len(input) >= quotedInput+ipv6Header && len(adopted) >= quotedOutput+ipv4Header &&
		input[linkHeader+ipv6Header] < 128 &&
		input[linkHeader+6] == uint8(layers.IPProtocolICMPv6) &&
		input[quotedInput+6] != uint8(layers.IPProtocolIPv6Fragment) {
		adopt(quotedOutput)
	}
	return adopted
}

// ipv4HeaderChecksum returns the checksum of an IPv4 header whose checksum
// field it leaves out.
func ipv4HeaderChecksum(header []byte) uint16 {
	var sum uint32
	for idx := 0; idx < len(header); idx += 2 {
		if idx != 10 {
			sum += uint32(binary.BigEndian.Uint16(header[idx:]))
		}
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// requireDropped fails unless the frame is dropped and nothing is put out.
func requireDropped(t *testing.T, harness *dataplaneut.Harness, frame []byte) {
	t.Helper()
	result := runNAT64Frame(t, harness, frame)
	require.Empty(t, result.Output, "the frame is not put out")
	require.Len(t, result.Drop, 1, "the frame is dropped")
}

// Test_NAT64_TranslatesUDPOfEveryMapping verifies that a UDP datagram to
// each mapping's IPv4 address becomes one from the synthesized address to
// its IPv6 address, and back, with every header field and checksum as
// RFC 7915 writes them.
func Test_NAT64_TranslatesUDPOfEveryMapping(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	outer6 := nat64Synthesized(nat64EmbeddedOuterIPv4)
	payload := gopacket.Payload(translationPayload)

	for _, mapping := range nat64EmbeddedMappings {
		ip4, ip6 := mapping.IPv4.As4(), mapping.IPv6.As16()
		t.Run(mapping.IPv4.String()+" from ipv4", func(t *testing.T) {
			requireTranslated(t, harness,
				frame4(t, layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, ip4, udpHeader(), payload),
				frame6(t, layers.IPProtocolUDP, outer6, ip6, udpHeader(), payload),
			)
		})
		t.Run(mapping.IPv6.String()+" from ipv6", func(t *testing.T) {
			requireTranslated(t, harness,
				frame6(t, layers.IPProtocolUDP, ip6, outer6, udpHeader(), payload),
				frame4(t, layers.IPProtocolUDP, ip4, nat64EmbeddedOuterIPv4, udpHeader(), payload),
			)
		})
	}
}

// Test_NAT64_TranslatesTCPOfEveryMapping verifies that a TCP SYN to each
// mapping's IPv4 address becomes one from the synthesized address to its
// IPv6 address, and back, its ports, sequence, flags, window and payload
// kept and its checksum recomputed.
func Test_NAT64_TranslatesTCPOfEveryMapping(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	outer6 := nat64Synthesized(nat64EmbeddedOuterIPv4)
	payload := gopacket.Payload(translationPayload)

	for _, mapping := range nat64EmbeddedMappings {
		ip4, ip6 := mapping.IPv4.As4(), mapping.IPv6.As16()
		t.Run(mapping.IPv4.String()+" from ipv4", func(t *testing.T) {
			requireTranslated(t, harness,
				frame4(t, layers.IPProtocolTCP, nat64EmbeddedOuterIPv4, ip4, tcpSyn(), payload),
				frame6(t, layers.IPProtocolTCP, outer6, ip6, tcpSyn(), payload),
			)
		})
		t.Run(mapping.IPv6.String()+" from ipv6", func(t *testing.T) {
			requireTranslated(t, harness,
				frame6(t, layers.IPProtocolTCP, ip6, outer6, tcpSyn(), payload),
				frame4(t, layers.IPProtocolTCP, ip4, nat64EmbeddedOuterIPv4, tcpSyn(), payload),
			)
		})
	}
}

// Test_NAT64_TranslatesICMPEchoOfEveryMapping verifies that an echo
// request to each mapping's IPv4 address becomes an ICMPv6 echo request to
// its IPv6 address, and an ICMPv6 echo reply back becomes an echo reply,
// identifier, sequence and payload kept.
func Test_NAT64_TranslatesICMPEchoOfEveryMapping(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	outer6 := nat64Synthesized(nat64EmbeddedOuterIPv4)
	payload := gopacket.Payload(translationPayload)

	for _, mapping := range nat64EmbeddedMappings {
		ip4, ip6 := mapping.IPv4.As4(), mapping.IPv6.As16()
		t.Run(mapping.IPv4.String()+" request from ipv4", func(t *testing.T) {
			requireTranslated(t, harness,
				frame4(t, layers.IPProtocolICMPv4, nat64EmbeddedOuterIPv4, ip4, echo4(layers.ICMPv4TypeEchoRequest, 1, 1), payload),
				frame6(t, layers.IPProtocolICMPv6, outer6, ip6, append(echo6(layers.ICMPv6TypeEchoRequest, 1, 1), payload)...),
			)
		})
		t.Run(mapping.IPv6.String()+" reply from ipv6", func(t *testing.T) {
			requireTranslated(t, harness,
				frame6(t, layers.IPProtocolICMPv6, ip6, outer6, append(echo6(layers.ICMPv6TypeEchoReply, 1, 1), payload)...),
				frame4(t, layers.IPProtocolICMPv4, ip4, nat64EmbeddedOuterIPv4, echo4(layers.ICMPv4TypeEchoReply, 1, 1), payload),
			)
		})
	}
}

// Test_NAT64_HandlesUnknownAddressesByDropFlags verifies that an IPv6
// datagram from outside every prefix and mapping is dropped when either
// drop flag is set, an IPv4 datagram to no mapping only when unknown
// mappings drop, and each passes unchanged otherwise.
func Test_NAT64_HandlesUnknownAddressesByDropFlags(t *testing.T) {
	payload := gopacket.Payload(translationPayload)
	unknown6 := frame6(t, layers.IPProtocolUDP,
		netip.MustParseAddr("2001:db9::1").As16(),
		netip.MustParseAddr("2001:db9::192.0.2.1").As16(),
		udpHeader(), payload,
	)
	unknown4 := frame4(t, layers.IPProtocolUDP, [4]byte{192, 0, 2, 1}, [4]byte{198, 51, 100, 99}, udpHeader(), payload)

	for _, tc := range []struct {
		name               string
		dropUnknownPrefix  bool
		dropUnknownMapping bool
		dropIPv6           bool
		dropIPv4           bool
	}{
		{name: "both dropped", dropUnknownPrefix: true, dropUnknownMapping: true, dropIPv6: true, dropIPv4: true},
		{name: "unknown prefix dropped", dropUnknownPrefix: true, dropIPv6: true},
		{name: "unknown mapping dropped", dropUnknownMapping: true, dropIPv6: true, dropIPv4: true},
		{name: "neither dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, service := setupNAT64Harness(t)
			config := nat64EmbeddedConfig(t)
			config.DropUnknownPrefix = tc.dropUnknownPrefix
			config.DropUnknownMapping = tc.dropUnknownMapping
			mustUpdateConfig(t, service, "nat64-test", config)

			for _, packet := range []struct {
				name  string
				frame []byte
				drop  bool
			}{
				{name: "ipv6 from an unknown prefix", frame: unknown6, drop: tc.dropIPv6},
				{name: "ipv4 to an unknown mapping", frame: unknown4, drop: tc.dropIPv4},
			} {
				t.Run(packet.name, func(t *testing.T) {
					if packet.drop {
						requireDropped(t, harness, packet.frame)
					} else {
						requirePassedUnchanged(t, harness, packet.frame)
					}
				})
			}
		})
	}
}

// icmpTranslation is an ICMP message and its ICMPv6 counterpart, sent from
// one family and expected in the other unless the translation drops it.
type icmpTranslation struct {
	name      string
	icmpType  uint8
	icmpCode  uint8
	icmp6Type uint8
	icmp6Code uint8
	fromIPv4  bool
	// quoted is the protocol of the packet an error quotes, the ICMP of
	// the family for either ICMP; zero quotes none.
	quoted layers.IPProtocol
	// mtu and mtu6 are the next-hop MTU of a Fragmentation Needed and the
	// MTU of a Packet Too Big.
	mtu  uint16
	mtu6 uint32
	// pointer and pointer6 are the octets a Parameter Problem points at.
	pointer  uint8
	pointer6 uint32
	drop     bool
}

// quoted4 returns the packet of the protocol from the source to the
// destination an ICMP error quotes: its transport header and eight bytes
// of 0x42.
func quoted4(t *testing.T, protocol layers.IPProtocol, source, destination [4]byte) []byte {
	t.Helper()
	switch protocol {
	case layers.IPProtocolUDP:
		return packet4(t, protocol, source, destination, udpHeader(), quotedData())
	case layers.IPProtocolTCP:
		return packet4(t, protocol, source, destination, tcpSyn(), quotedData())
	default:
		return packet4(t, layers.IPProtocolICMPv4, source, destination,
			echo4(layers.ICMPv4TypeEchoRequest, 0x1234, 1), quotedData(),
		)
	}
}

// quoted6 is quoted4 over IPv6.
func quoted6(t *testing.T, protocol layers.IPProtocol, source, destination [16]byte) []byte {
	t.Helper()
	switch protocol {
	case layers.IPProtocolUDP:
		return packet6(t, protocol, source, destination, udpHeader(), quotedData())
	case layers.IPProtocolTCP:
		return packet6(t, protocol, source, destination, tcpSyn(), quotedData())
	default:
		return packet6(t, layers.IPProtocolICMPv6, source, destination,
			append(echo6(layers.ICMPv6TypeEchoRequest, 0x1234, 1), quotedData())...,
		)
	}
}

// frame4 returns the message over IPv4 between the IPv4 host and the
// first mapping, sent from the host when the message comes from IPv4.
//
// An error quotes a packet the other way; an echo carries eight bytes of
// 0x42 and identifier 0x1234, sequence one.
func (m icmpTranslation) frame4(t *testing.T) []byte {
	t.Helper()
	source, destination := nat64EmbeddedMappings[0].IPv4.As4(), nat64EmbeddedOuterIPv4
	if m.fromIPv4 {
		source, destination = destination, source
	}
	message := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(m.icmpType, m.icmpCode)}
	var data gopacket.Payload
	switch {
	case m.quoted != 0:
		data = quoted4(t, m.quoted, destination, source)
		if m.icmpType == layers.ICMPv4TypeDestinationUnreachable && m.icmpCode == layers.ICMPv4CodeFragmentationNeeded {
			message.Seq = m.mtu
		}
		if m.icmpType == layers.ICMPv4TypeParameterProblem {
			message.Id = uint16(m.pointer) << 8
		}
	case m.icmpType == layers.ICMPv4TypeEchoRequest || m.icmpType == layers.ICMPv4TypeEchoReply:
		message.Id, message.Seq = 0x1234, 1
		data = quotedData()
	}
	return frame4(t, layers.IPProtocolICMPv4, source, destination, message, data)
}

// frame6 is frame4 over IPv6, between the first mapping's IPv6 address and
// the synthesized address of the IPv4 host.
//
// The four bytes after the checksum of an ICMPv6 error, which gopacket
// models as payload, carry the MTU or the pointer.
func (m icmpTranslation) frame6(t *testing.T) []byte {
	t.Helper()
	source, destination := nat64EmbeddedMappings[0].IPv6.As16(), nat64Synthesized(nat64EmbeddedOuterIPv4)
	if m.fromIPv4 {
		source, destination = destination, source
	}
	if m.quoted == 0 && (m.icmp6Type == layers.ICMPv6TypeEchoRequest || m.icmp6Type == layers.ICMPv6TypeEchoReply) {
		return frame6(t, layers.IPProtocolICMPv6, source, destination,
			&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(m.icmp6Type, m.icmp6Code)},
			&layers.ICMPv6Echo{Identifier: 0x1234, SeqNumber: 1},
			quotedData(),
		)
	}
	rest := make([]byte, 4)
	var quoted []byte
	if m.quoted != 0 {
		quoted = quoted6(t, m.quoted, destination, source)
		if m.icmp6Type == layers.ICMPv6TypePacketTooBig {
			binary.BigEndian.PutUint32(rest, m.mtu6)
		}
		if m.icmp6Type == layers.ICMPv6TypeParameterProblem {
			binary.BigEndian.PutUint32(rest, m.pointer6)
		}
	}
	return frame6(t, layers.IPProtocolICMPv6, source, destination,
		&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(m.icmp6Type, m.icmp6Code)},
		gopacket.Payload(slices.Concat(rest, quoted)),
	)
}

// Test_NAT64_TranslatesICMPByType verifies that each ICMP message RFC 7915
// translates becomes its counterpart with the type, code, MTU or pointer
// mapped and the quoted packet translated, and each it does not translate
// is dropped.
//
// The default MTUs of 1450 for IPv4 and 1280 for IPv6 bound the MTU a
// Packet Too Big becomes.
func Test_NAT64_TranslatesICMPByType(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)

	for _, tc := range []icmpTranslation{
		{name: "echo request from ipv4", icmpType: layers.ICMPv4TypeEchoRequest, icmp6Type: layers.ICMPv6TypeEchoRequest, fromIPv4: true},
		{name: "echo reply from ipv4", icmpType: layers.ICMPv4TypeEchoReply, icmp6Type: layers.ICMPv6TypeEchoReply, fromIPv4: true},
		{name: "echo request from ipv6", icmpType: layers.ICMPv4TypeEchoRequest, icmp6Type: layers.ICMPv6TypeEchoRequest},
		{name: "echo reply from ipv6", icmpType: layers.ICMPv4TypeEchoReply, icmp6Type: layers.ICMPv6TypeEchoReply},
		{name: "extended echo request from ipv6", icmp6Type: icmpv6ExtendedEchoRequest, drop: true},
		{name: "extended echo reply from ipv6", icmp6Type: icmpv6ExtendedEchoReply, drop: true},

		{
			name: "no route from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHost,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeNoRouteToDst,
		},
		{
			name: "address unreachable from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHost,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeAddressUnreachable,
		},
		{
			name: "protocol unreachable from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeProtocol,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeUnrecognizedNextHeader, pointer6: 6,
		},
		{
			name: "port unreachable from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodePort,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodePortUnreachable,
		},
		{
			name: "administratively prohibited from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHostAdminProhibited,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeAdminProhibited,
		},
		{
			name: "beyond scope from ipv6", quoted: layers.IPProtocolTCP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHost,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeBeyondScopeOfSrc,
		},
		{
			name: "source route failed from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeSourceRoutingFailed,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeNoRouteToDst,
		},
		{
			name: "network unknown from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeNetUnknown,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeNoRouteToDst,
		},
		{
			name: "host unknown from ipv4 quoting icmp", fromIPv4: true, quoted: layers.IPProtocolICMPv4,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHostUnknown,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeNoRouteToDst,
		},
		{
			name: "network prohibited from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeNetAdminProhibited,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeAdminProhibited,
		},
		{
			name: "host prohibited from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHostAdminProhibited,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeAdminProhibited,
		},
		{
			name: "network unreachable for tos from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeNetTOS,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeNoRouteToDst,
		},
		{
			name: "host unreachable for tos from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHostTOS,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeNoRouteToDst,
		},
		{
			name: "communication prohibited from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeCommAdminProhibited,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeAdminProhibited,
		},
		{
			name: "host precedence violation from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeHostPrecedence,
		},
		{
			name: "precedence cutoff from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodePrecedenceCutoff,
			icmp6Type: layers.ICMPv6TypeDestinationUnreachable, icmp6Code: layers.ICMPv6CodeAdminProhibited,
		},

		{
			name: "packet too big of 1280 from ipv6", quoted: layers.IPProtocolUDP, mtu: 1260, mtu6: 1280,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeFragmentationNeeded,
			icmp6Type: layers.ICMPv6TypePacketTooBig,
		},
		{
			name: "packet too big of 1500 clamped from ipv6", quoted: layers.IPProtocolUDP, mtu: 1260, mtu6: 1500,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeFragmentationNeeded,
			icmp6Type: layers.ICMPv6TypePacketTooBig,
		},
		{
			name: "packet too big of 567 from ipv6", quoted: layers.IPProtocolUDP, mtu: 547, mtu6: 567,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeFragmentationNeeded,
			icmp6Type: layers.ICMPv6TypePacketTooBig,
		},
		{
			name: "packet too big of zero from ipv6", quoted: layers.IPProtocolUDP, mtu: 1260, mtu6: 0,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeFragmentationNeeded,
			icmp6Type: layers.ICMPv6TypePacketTooBig,
		},
		{
			name: "packet too big of 65535 clamped from ipv6", quoted: layers.IPProtocolUDP, mtu: 1260, mtu6: 65535,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeFragmentationNeeded,
			icmp6Type: layers.ICMPv6TypePacketTooBig,
		},

		{
			name: "hop limit exceeded from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeTimeExceeded, icmpCode: layers.ICMPv4CodeTTLExceeded,
			icmp6Type: layers.ICMPv6TypeTimeExceeded, icmp6Code: layers.ICMPv6CodeHopLimitExceeded,
		},
		{
			name: "reassembly time exceeded from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeTimeExceeded, icmpCode: layers.ICMPv4CodeFragmentReassemblyTimeExceeded,
			icmp6Type: layers.ICMPv6TypeTimeExceeded, icmp6Code: layers.ICMPv6CodeFragmentReassemblyTimeExceeded,
		},

		{
			name: "parameter problem at the version from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType:  layers.ICMPv4TypeParameterProblem,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField,
		},
		{
			name: "parameter problem at the type of service from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 1,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 1,
		},
		{
			name: "parameter problem at the identification from ipv4", fromIPv4: true, quoted: layers.IPProtocolTCP, drop: true,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 5,
		},
		{
			name: "parameter problem at the total length from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 2,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 4,
		},
		{
			name: "parameter problem at the protocol from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 9,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 6,
		},
		{
			name: "parameter problem at the time to live from ipv4", fromIPv4: true, quoted: layers.IPProtocolTCP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 8,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 7,
		},
		{
			name: "parameter problem at the source address from ipv4", fromIPv4: true, quoted: layers.IPProtocolICMPv4,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 12,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 8,
		},
		{
			name: "parameter problem at the destination address from ipv4", fromIPv4: true, quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 16,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 24,
		},

		{
			name: "parameter problem at the version from ipv6", quoted: layers.IPProtocolUDP,
			icmpType:  layers.ICMPv4TypeParameterProblem,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField,
		},
		{
			name: "parameter problem at the payload length from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 2,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 4,
		},
		{
			name: "parameter problem at the next header from ipv6", quoted: layers.IPProtocolTCP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 9,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 6,
		},
		{
			name: "parameter problem at the hop limit from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 8,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 7,
		},
		{
			name: "parameter problem at the source address from ipv6 quoting icmp", quoted: layers.IPProtocolICMPv6,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 12,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 8,
		},
		{
			name: "parameter problem inside the source address from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeParameterProblem, pointer: 12,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 20,
		},
		{
			name: "unrecognized next header from ipv6", quoted: layers.IPProtocolUDP,
			icmpType: layers.ICMPv4TypeDestinationUnreachable, icmpCode: layers.ICMPv4CodeProtocol,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeUnrecognizedNextHeader,
		},

		{name: "listener query", icmp6Type: layers.ICMPv6TypeMLDv1MulticastListenerQueryMessage, quoted: layers.IPProtocolUDP, drop: true},
		{name: "listener report", icmp6Type: layers.ICMPv6TypeMLDv1MulticastListenerReportMessage, quoted: layers.IPProtocolUDP, drop: true},
		{name: "listener done", icmp6Type: layers.ICMPv6TypeMLDv1MulticastListenerDoneMessage, quoted: layers.IPProtocolUDP, drop: true},
		{name: "router solicitation", icmp6Type: layers.ICMPv6TypeRouterSolicitation, quoted: layers.IPProtocolUDP, drop: true},
		{name: "router advertisement", icmp6Type: layers.ICMPv6TypeRouterAdvertisement, quoted: layers.IPProtocolUDP, drop: true},
		{name: "neighbor solicitation", icmp6Type: layers.ICMPv6TypeNeighborSolicitation, quoted: layers.IPProtocolUDP, drop: true},
		{name: "neighbor advertisement", icmp6Type: layers.ICMPv6TypeNeighborAdvertisement, quoted: layers.IPProtocolUDP, drop: true},
		{name: "redirect", icmp6Type: layers.ICMPv6TypeRedirect, quoted: layers.IPProtocolUDP, drop: true},
		{name: "router renumbering", icmp6Type: icmpv6RouterRenumbering, quoted: layers.IPProtocolUDP, drop: true},
		{
			name: "parameter problem past the ipv6 header", quoted: layers.IPProtocolUDP, drop: true,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeErroneousHeaderField, pointer6: 40,
		},
		{
			name: "parameter problem of an unrecognized option", quoted: layers.IPProtocolUDP, drop: true,
			icmp6Type: layers.ICMPv6TypeParameterProblem, icmp6Code: layers.ICMPv6CodeUnrecognizedIPv6Option,
		},

		{name: "source quench from ipv4", icmpType: layers.ICMPv4TypeSourceQuench, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "timestamp from ipv4", icmpType: layers.ICMPv4TypeTimestampRequest, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "timestamp reply from ipv4", icmpType: layers.ICMPv4TypeTimestampReply, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "information request from ipv4", icmpType: layers.ICMPv4TypeInfoRequest, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "information reply from ipv4", icmpType: layers.ICMPv4TypeInfoReply, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "address mask request from ipv4", icmpType: layers.ICMPv4TypeAddressMaskRequest, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "address mask reply from ipv4", icmpType: layers.ICMPv4TypeAddressMaskReply, fromIPv4: true, quoted: layers.IPProtocolUDP, drop: true},
		{name: "unassigned icmpv6 type", icmp6Type: 255, quoted: layers.IPProtocolUDP, drop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, want := tc.frame6(t), tc.frame4(t)
			if tc.fromIPv4 {
				input, want = want, input
			}
			if tc.drop {
				requireDropped(t, harness, input)
				return
			}
			requireTranslated(t, harness, input, want)
		})
	}
}

// quotingFrame4 returns an ICMP Destination Unreachable from the IPv4 host
// to the first mapping quoting the packet.
func quotingFrame4(t *testing.T, quoted []byte) []byte {
	t.Helper()
	return frame4(t, layers.IPProtocolICMPv4, nat64EmbeddedOuterIPv4, nat64EmbeddedMappings[0].IPv4.As4(),
		&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodeHost)},
		gopacket.Payload(quoted),
	)
}

// quotingFrame6 returns an ICMPv6 Port Unreachable from the first mapping
// to the synthesized address of its own IPv4 address quoting the packet,
// after the four unused bytes of the message.
func quotingFrame6(t *testing.T, quoted []byte) []byte {
	t.Helper()
	destination := nat64Synthesized(nat64EmbeddedMappings[0].IPv4.As4())
	return frame6(t, layers.IPProtocolICMPv6, nat64EmbeddedMappings[0].IPv6.As16(), destination,
		&layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeDestinationUnreachable, layers.ICMPv6CodePortUnreachable)},
		gopacket.Payload(slices.Concat(make([]byte, 4), quoted)),
	)
}

// quotedHeader4 returns the header of a packet from the first mapping to
// the IPv4 host an error quotes, its total length as given.
func quotedHeader4(protocol layers.IPProtocol, totalLength uint16) *layers.IPv4 {
	header := ipv4(protocol, nat64EmbeddedMappings[0].IPv4.As4(), nat64EmbeddedOuterIPv4)
	header.Length = totalLength
	return header
}

// quotedHeader6 returns the header of a packet from the synthesized
// address of the first mapping's IPv4 address to the second mapping an
// error quotes, its payload length as given.
func quotedHeader6(nextHeader layers.IPProtocol, payloadLength uint16) *layers.IPv6 {
	header := ipv6(nextHeader, nat64Synthesized(nat64EmbeddedMappings[0].IPv4.As4()), nat64EmbeddedMappings[1].IPv6.As16())
	header.Length = payloadLength
	return header
}

// Test_NAT64_BoundsQuotedPackets verifies that an ICMP error whose quoted
// packet holds nothing of the transport header its protocol announces is
// dropped as malformed, while one quoting a cut-short transport header, or a
// packet whose protocol has no header to translate, still translates.
//
// The quoted headers lie in the frame, so each guard is reached through
// real parsing, and the count tells a guard's drop from any other.
func Test_NAT64_BoundsQuotedPackets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		quoted     func(t *testing.T) []byte
		quoting    func(t *testing.T, quoted []byte) []byte
		translated bool
	}{
		{
			name:    "ipv6 quoting an empty tcp packet",
			quoted:  func(t *testing.T) []byte { return serializeAsSet(t, quotedHeader6(layers.IPProtocolTCP, 0)) },
			quoting: quotingFrame6,
		},
		{
			name:    "ipv4 quoting an icmp packet cut after its ip header",
			quoted:  func(t *testing.T) []byte { return serializeAsSet(t, quotedHeader4(layers.IPProtocolICMPv4, 28)) },
			quoting: quotingFrame4,
		},
		{
			name: "ipv4 quoting twelve bytes of tcp header",
			quoted: func(t *testing.T) []byte {
				return serialize(t, quotedHeader4(layers.IPProtocolTCP, 0), gopacket.Payload(make([]byte, 12)))
			},
			quoting:    quotingFrame4,
			translated: true,
		},
		{
			name:    "ipv6 quoting an icmpv6 packet of no payload",
			quoted:  func(t *testing.T) []byte { return serialize(t, quotedHeader6(layers.IPProtocolICMPv6, 0)) },
			quoting: quotingFrame6,
		},
		{
			name: "ipv4 quoting a whole icmp packet",
			quoted: func(t *testing.T) []byte {
				return serialize(t, quotedHeader4(layers.IPProtocolICMPv4, 0), echo4(layers.ICMPv4TypeEchoRequest, 1, 1))
			},
			quoting:    quotingFrame4,
			translated: true,
		},
		{
			name:       "ipv6 quoting a packet of no next header",
			quoted:     func(t *testing.T) []byte { return serialize(t, quotedHeader6(layers.IPProtocolNoNextHeader, 0)) },
			quoting:    quotingFrame6,
			translated: true,
		},
		{
			name:       "ipv4 quoting a packet of no next header",
			quoted:     func(t *testing.T) []byte { return serialize(t, quotedHeader4(layers.IPProtocolNoNextHeader, 0)) },
			quoting:    quotingFrame4,
			translated: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)

			frame := tc.quoting(t, tc.quoted(t))

			result := runNAT64Frame(t, harness, frame)

			if tc.translated {
				require.Len(t, result.Output, 1, "the error is put out")
				require.Empty(t, result.Drop)
				requireOtherFamily(t, frame, result.Output[0])
				require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
				return
			}
			require.Empty(t, result.Output, "the error is not translated")
			require.Len(t, result.Drop, 1, "the error is dropped")
			require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}

// requireOtherFamily fails unless the output frame carries the IP family
// the input frame does not, in its ether type and its IP version.
func requireOtherFamily(t *testing.T, input, output []byte) {
	t.Helper()
	etherType, version := layers.EthernetTypeIPv6, byte(6)
	if layers.EthernetType(binary.BigEndian.Uint16(input[12:14])) == layers.EthernetTypeIPv6 {
		etherType, version = layers.EthernetTypeIPv4, 4
	}
	require.GreaterOrEqual(t, len(output), 15, "the output frame")
	require.Equal(t, etherType, layers.EthernetType(binary.BigEndian.Uint16(output[12:14])), "the ether type")
	require.Equal(t, version, output[14]>>4, "the ip version")
}

// Test_NAT64_DropsFuzzedICMPError verifies that the ICMP error a fuzzer
// once crashed the translation with is dropped and counted as malformed.
//
// Its quoted IPv4 header claims a total length that, translated to IPv6,
// overruns the frame. The frame is replayed byte for byte: its outer
// header of version zero and nine words no layer would write.
func Test_NAT64_DropsFuzzedICMPError(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	frame := []byte{
		0x00, 0x30, 0x00, 0x90, 0x14, 0x00, 0x76, 0xc1, 0x87, 0xdd,
		0x00, 0x47, 0x08, 0x00, 0x09, 0x01, 0x00, 0x2c, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x01, 0x00, 0xc0, 0x00, 0x00, 0xcd, 0xc6,
		0xc6, 0x33, 0x64, 0x01, 0x01, 0x00, 0x00, 0x30, 0x76, 0xc1,
		0xb3, 0x02, 0x01, 0xb3, 0x49, 0x0a, 0x90, 0x50, 0x08, 0x00,
		0x0b, 0x01, 0x00, 0x2c, 0x2c, 0x0b, 0xc1, 0xb3, 0x49, 0x01,
		0x90, 0x52, 0x00, 0x00, 0x00, 0x64, 0x01, 0x01, 0x00, 0x00,
		0x30, 0x76, 0xc1, 0xb3, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0x21, 0x02, 0x01, 0xb3, 0x49, 0x90, 0xa2, 0x90, 0x52,
	}

	result := runNAT64Frame(t, harness, frame)

	require.Empty(t, result.Output, "the error is not translated")
	require.Len(t, result.Drop, 1, "the error is dropped")
	require.EqualValues(t, 1, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
}

// Test_NAT64_NeverTranslatesIPv4LongerThanTheFrame verifies that packet
// parsing refuses a frame whose IPv4 total length claims more than the
// frame holds before the translation sees it, leaving no mbuf behind.
func Test_NAT64_NeverTranslatesIPv4LongerThanTheFrame(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame func(t *testing.T) []byte
	}{
		{
			name: "echo request claiming 100 bytes of payload",
			frame: func(t *testing.T) []byte {
				header := ipv4(layers.IPProtocolICMPv4, nat64EmbeddedOuterIPv4, nat64EmbeddedMappings[0].IPv4.As4())
				header.Length = 20 + 8 + 100
				return ethernetFrame(t, layers.EthernetTypeIPv4, serializeAsSet(t,
					header, echo4(layers.ICMPv4TypeEchoRequest, 1, 1), gopacket.Payload(translationPayload),
				))
			},
		},
		{
			name: "icmp error claiming a quote of 1000 bytes",
			frame: func(t *testing.T) []byte {
				header := ipv4(layers.IPProtocolICMPv4, nat64EmbeddedOuterIPv4, nat64EmbeddedMappings[0].IPv4.As4())
				header.Length = 20 + 8 + 1000
				quoted := serialize(t, quotedHeader4(layers.IPProtocolICMPv4, 0), echo4(layers.ICMPv4TypeEchoRequest, 1, 1))
				return ethernetFrame(t, layers.EthernetTypeIPv4, serializeAsSet(t,
					header,
					&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodeHost)},
					gopacket.Payload(quoted),
				))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			outstanding := harness.OutstandingMbufs()

			_, err := harness.HandleFramesOnDevice(0, 0, tc.frame(t))

			require.ErrorIs(t, err, syscall.EINVAL, "the frame does not parse")
			require.Equal(t, outstanding, harness.OutstandingMbufs(), "the harness's mbufs")
		})
	}
}

// Test_NAT64_TranslatesUDPKeepingAMismatchedLengthField verifies that a
// UDP datagram whose length field claims more than its IPv4 total length
// carries is translated as it is: the IPv6 payload length follows the
// IPv4 header and the length field is kept.
func Test_NAT64_TranslatesUDPKeepingAMismatchedLengthField(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	header := ipv4(layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, nat64EmbeddedMappings[0].IPv4.As4())
	header.Length = 20 + 8 + uint16(len(translationPayload))
	udp := udpHeader()
	udp.Length = 8 + 1000
	frame := ethernetFrame(t, layers.EthernetTypeIPv4, serializeAsSet(t, header, udp, gopacket.Payload(translationPayload)))

	result := runNAT64Frame(t, harness, frame)

	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 1, "the datagram is translated")
	packet := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
	translated, ok := packet.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	require.True(t, ok, "the datagram is put out over ipv6")
	require.EqualValues(t, 8+len(translationPayload), translated.Length, "the ipv6 payload length")
	datagram, ok := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
	require.True(t, ok, "the datagram stays udp")
	require.EqualValues(t, 8+1000, datagram.Length, "the udp length field")
}

// Test_NAT64_TranslatesFragmentationNeededQuotingATruncatedDatagram
// verifies that a Fragmentation Needed quoting the first 28 bytes of a
// 1400-byte UDP datagram, as routers send them, becomes a Packet Too Big
// quoting the translated headers alone, the quoted header keeping its
// declared length.
func Test_NAT64_TranslatesFragmentationNeededQuotingATruncatedDatagram(t *testing.T) {
	harness, _ := setupNAT64EmbeddedHarness(t)
	quotedUDP := udpHeader()
	quotedUDP.Length = 1380
	quoted := serializeAsSet(t, quotedHeader4(layers.IPProtocolUDP, 1400), quotedUDP)
	frame := frame4(t, layers.IPProtocolICMPv4, nat64EmbeddedOuterIPv4, nat64EmbeddedMappings[0].IPv4.As4(),
		&layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, layers.ICMPv4CodeFragmentationNeeded),
			Seq:      1400,
		},
		gopacket.Payload(quoted),
	)

	result := runNAT64Frame(t, harness, frame)

	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 1, "the error is translated")
	output := result.Output[0]
	// Ethernet, the IPv6 header, the ICMPv6 header and the quoted IPv6
	// and UDP headers.
	require.Len(t, output, 14+40+8+40+8, "the translated frame")
	packet := gopacket.NewPacket(output, layers.LayerTypeEthernet, gopacket.Default)
	message, ok := packet.Layer(layers.LayerTypeICMPv6).(*layers.ICMPv6)
	require.True(t, ok, "the error is put out as icmpv6")
	require.Equal(t, uint8(layers.ICMPv6TypePacketTooBig), message.TypeCode.Type())
	quotedOut := gopacket.NewPacket(message.Payload[4:], layers.LayerTypeIPv6, gopacket.Default)
	translatedQuote, ok := quotedOut.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	require.True(t, ok, "the quoted header is translated")
	require.EqualValues(t, 1380, translatedQuote.Length, "the quoted payload length")
	require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
}

// Test_NAT64_TranslatesPacketTooBigQuotingTheStartOfAUDPDatagram verifies
// that a Packet Too Big quoting the start of a UDP datagram, as routers send
// it, becomes a Fragmentation Needed with the MTU adjusted and the quotation
// translated as far as it was quoted: the quoted header declares the whole
// datagram and the UDP checksum is the one of all of it.
func Test_NAT64_TranslatesPacketTooBigQuotingTheStartOfAUDPDatagram(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload int // payload bytes of the datagram quoted
		quoted  int // bytes of it the quote holds, the IPv6 header included
	}{
		{name: "the whole datagram", payload: 100, quoted: 40 + 8 + 100},
		{name: "the first 108 bytes of a 1360-byte datagram", payload: 1360 - 8, quoted: 108},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := setupNAT64EmbeddedHarness(t)
			whole6 := quotedV6(t, layers.IPProtocolUDP, quoteOuter6, quoteHost6, nil, tc.payload)
			// A datagram longer than 1260 bytes is quoted with the
			// don't-fragment flag its translation carries.
			header := ipv4(layers.IPProtocolUDP, nat64EmbeddedOuterIPv4, quoteHost4)
			if tc.payload+8+20 > dontFragmentAbove {
				header.Flags = layers.IPv4DontFragment
			}
			whole4 := serialize(t, header, udpHeader(), quotePayload(tc.payload))

			requireTranslated(t, harness,
				fromIPv6.packetTooBig(t, 1280, whole6[:tc.quoted]),
				fromIPv6.fragmentationNeeded(t, 1260, whole4[:tc.quoted-20]),
			)
			require.Zero(t, readNAT64MalformedPackets(t, harness), "the malformed-packet count")
		})
	}
}
