package unrdup_test

import (
	"cmp"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/xnetip"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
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
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

const (
	unrdupCPSize  = 64 * datasize.MB
	unrdupDPSize  = 4 * datasize.MB
	unrdupMemSize = 16 * datasize.MB
)

const (
	servicePort    = 443
	unservedPort   = 8080
	ipprotoTCP     = 6
	ipprotoUDP     = 17
	deviceName     = "port0"
	configName     = "test"
	outerHeaderV4  = 20
	etherHeaderLen = 14
)

var (
	vip      = netip.MustParseAddr("192.0.2.1")
	client   = net.ParseIP("198.51.100.7")
	router   = net.ParseIP("203.0.113.1")
	peerV4   = netip.MustParseAddr("10.0.0.10")
	peerV6   = netip.MustParseAddr("2001:db8:b::11")
	sourceV4 = netip.MustParsePrefix("10.0.0.0/30")
	sourceV6 = netip.MustParsePrefix("2001:db8:a::/96")
)

func setupHarness(
	t *testing.T,
	sources []xnetip.Network,
	peers []netip.Addr,
) *dataplaneut.Harness {
	t.Helper()

	return setupServices(t, sources, []unrdupshm.Service{{
		VIP:       vip,
		Peers:     peers,
		Endpoints: []unrdupshm.Endpoint{{Port: servicePort, Proto: ipprotoTCP}},
	}})
}

// setupServices returns a harness whose pipeline runs unrdup over the given
// sources and services, then a sink forwarding every packet back out.
func setupServices(
	t *testing.T,
	sources []xnetip.Network,
	services []unrdupshm.Service,
) *dataplaneut.Harness {
	t.Helper()

	harness, agent := newHarness(t)
	publishServices(t, newBackend(t, harness, agent), sources, services)
	wirePipeline(t, harness, agent)

	return harness
}

// newHarness returns a one-worker harness of port0 with an agent attached
// and nothing published.
func newHarness(t *testing.T) (*dataplaneut.Harness, *ffi.Agent) {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(unrdupCPSize),
		DPMemory:      uint64(unrdupDPSize),
		WorkerCount:   1,
		Devices:       []string{deviceName},
		Modules:       []string{"unrdup", "forward"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach("unrdup-test", 0, unrdupMemSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	return harness, agent
}

// newBackend returns an unrdup backend publishing natively through the
// agent, delivering each generation to the harness's workers.
func newBackend(t *testing.T, harness *dataplaneut.Harness, agent *ffi.Agent) unrdup.Backend {
	t.Helper()
	return unrdup.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t)))
}

// moduleConfig returns the configuration of the sources, each taken as
// its family's, and the services.
func moduleConfig(sources []xnetip.Network, services []unrdupshm.Service) *unrdup.ModuleConfig {
	config := &unrdup.ModuleConfig{Services: services}
	for _, source := range sources {
		if source.Addr().Is4() {
			config.SourceV4 = source
		} else {
			config.SourceV6 = source
		}
	}
	return config
}

// publishServices publishes the configuration of the sources and services
// under the test's name through the backend.
func publishServices(
	t *testing.T,
	backend unrdup.Backend,
	sources []xnetip.Network,
	services []unrdupshm.Service,
) {
	t.Helper()

	module, err := backend.Update(configName, moduleConfig(sources, services))
	require.NoError(t, err)
	t.Cleanup(func() { _ = module.Free() })
}

func bothSources() []xnetip.Network {
	return []xnetip.Network{
		mustNetwork(sourceV4),
		mustNetwork(sourceV6),
	}
}

func mustNetwork(prefix netip.Prefix) xnetip.Network {
	network, ok := xnetip.NetworkFromPrefix(prefix)
	if !ok {
		panic("prefix must convert to a network: " + prefix.String())
	}

	return network
}

// newForwardBackend returns a native forward backend on the harness's agent.
//
// It publishes through the agent the cgo control plane attached and hands
// the workers their contexts, as the harness needs.
func newForwardBackend(t testing.TB, harness *dataplaneut.Harness, agent *ffi.Agent) forward.Backend {
	t.Helper()
	return forward.NewBackend(harness.NativeAgent(t, agent), cpconfig.WithDelivery(harness.NativeDelivery(t)))
}

func wirePipeline(t *testing.T, harness *dataplaneut.Harness, agent *ffi.Agent) {
	t.Helper()

	sinkName := configName + "-sink"
	sink, err := newForwardBackend(t, harness, agent).Update(sinkName, forward.RuleSet{Compiled: catchAllRules()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sink.Free() })

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: configName + "_chain",
				Modules: []ffi.ChainModuleConfig{
					{Type: "unrdup", Name: configName},
					{Type: "forward", Name: sinkName},
				},
			},
		}},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{
		Name:      configName,
		Functions: []string{configName},
	}))
	require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: "dummy"}))
	harness.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:   deviceName,
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

func catchAllRules() []forwardshm.ForwardRule {
	return []forwardshm.ForwardRule{
		{
			Target:  deviceName,
			Mode:    forwardshm.ModeOut,
			Counter: "sink4",
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			Target:  deviceName,
			Mode:    forwardshm.ModeOut,
			Counter: "sink6",
			Src6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
		{
			Target:  deviceName,
			Mode:    forwardshm.ModeOut,
			Counter: "sink_l2",
			Devices: filter.Devices{{Name: deviceName}},
		},
	}
}

func icmpError(t *testing.T, srcIP net.IP, port layers.TCPPort) gopacket.Packet {
	t.Helper()

	offendingIP := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    srcIP,
		DstIP:    client,
	}
	offendingTCP := &layers.TCP{SrcPort: port, DstPort: 12345}
	require.NoError(t, offendingTCP.SetNetworkLayerForChecksum(offendingIP))

	buf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		buf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		offendingIP,
		offendingTCP,
	))
	offending := buf.Bytes()

	eth := &layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    router,
		DstIP:    net.IP(vip.AsSlice()),
	}
	icmp := &layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(
			layers.ICMPv4TypeDestinationUnreachable,
			layers.ICMPv4CodeFragmentationNeeded,
		),
	}

	return xpacket.LayersToPacket(t, eth, ip, icmp, gopacket.Payload(offending))
}

func TestUnrdup_TunnelsToEveryPeer(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4, peerV6})

	packet := icmpError(t, net.IP(vip.AsSlice()), servicePort)

	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)

	require.Len(t, result.Output, 2, "one clone per peer")
	require.Len(t, result.Drop, 1, "the error itself is consumed")

	v4Clone, v6Clone := result.Output[0], result.Output[1]

	require.True(t, v4Clone.IsIPv4)
	require.Equal(t, net.IP(peerV4.AsSlice()).String(), v4Clone.DstIP.String())
	require.Equal(t, layers.IPProtocolIPv4, v4Clone.Protocol, "ipv4 in ipv4 tunnel")
	require.True(
		t,
		sourceV4.Contains(netip.MustParseAddr(v4Clone.SrcIP.String())),
		"the source stays inside the configured prefix",
	)

	require.True(t, v6Clone.IsIPv6)
	require.Equal(t, net.IP(peerV6.AsSlice()).String(), v6Clone.DstIP.String())
	require.Equal(t, layers.IPProtocolIPv4, v6Clone.NextHeader, "ipv4 in ipv6 tunnel")
	require.True(
		t,
		sourceV6.Contains(netip.MustParseAddr(v6Clone.SrcIP.String())),
		"the source stays inside the configured prefix",
	)
}

func TestUnrdup_CarriesTheErrorIntact(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})

	packet := icmpError(t, net.IP(vip.AsSlice()), servicePort)

	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Len(t, result.Output, 1)

	clone := result.Output[0].RawData
	original := packet.Data()

	require.Len(t, clone, len(original)+outerHeaderV4)

	require.Equal(
		t,
		original[etherHeaderLen:],
		clone[etherHeaderLen+outerHeaderV4:],
		"the error travels unchanged inside the tunnel",
	)
}

func TestUnrdup_LeavesOtherTrafficAlone(t *testing.T) {
	tests := []struct {
		name   string
		packet func(t *testing.T) gopacket.Packet
	}{
		{
			name: "endpoint is not served",
			packet: func(t *testing.T) gopacket.Packet {
				return icmpError(t, net.IP(vip.AsSlice()), unservedPort)
			},
		},
		{
			name: "vip is not served",
			packet: func(t *testing.T) gopacket.Packet {
				return icmpError(t, net.ParseIP("192.0.2.9"), servicePort)
			},
		},
		{
			name: "not an icmp error at all",
			packet: func(t *testing.T) gopacket.Packet {
				eth := &layers.Ethernet{
					SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
					DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
					EthernetType: layers.EthernetTypeIPv4,
				}
				ip := &layers.IPv4{
					Version:  4,
					TTL:      64,
					Protocol: layers.IPProtocolTCP,
					SrcIP:    client,
					DstIP:    net.IP(vip.AsSlice()),
				}
				tcp := &layers.TCP{SrcPort: 12345, DstPort: servicePort}
				require.NoError(t, tcp.SetNetworkLayerForChecksum(ip))

				return xpacket.LayersToPacket(t, eth, ip, tcp)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})

			packet := test.packet(t)

			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)

			require.Len(t, result.Output, 1, "the packet travels on untouched")
			require.Empty(t, result.Drop)
			require.Equal(t, packet.Data(), result.Output[0].RawData)
		})
	}
}

func TestUnrdup_SkipsAPeerWithoutASource(t *testing.T) {
	harness := setupHarness(
		t,
		[]xnetip.Network{mustNetwork(sourceV4)},
		[]netip.Addr{peerV4, peerV6},
	)

	result, err := harness.HandlePackets(icmpError(t, net.IP(vip.AsSlice()), servicePort))
	require.NoError(t, err)

	require.Len(t, result.Output, 1, "only the peer whose family has a source")
	require.Len(t, result.Drop, 1, "the error is still consumed")
	require.True(t, result.Output[0].IsIPv4)
}

// offendingFlow is the packet an ICMP error quotes: sent from a port of the
// VIP to the client over TCP or UDP.
type offendingFlow struct {
	vip   netip.Addr
	port  uint16
	proto layers.IPProtocol
}

// icmpErrorFor returns the ICMP error a router sends the VIP about the flow:
// Destination Unreachable over IPv4 and Packet Too Big over IPv6.
func icmpErrorFor(t *testing.T, flow offendingFlow) gopacket.Packet {
	t.Helper()

	client6 := net.ParseIP("2001:db8:c::7")
	router6 := net.ParseIP("2001:db8:d::1")
	vipIP := net.IP(flow.vip.AsSlice())

	var offendingIP gopacket.NetworkLayer
	var offendingIPLayer gopacket.SerializableLayer
	if flow.vip.Is4() {
		ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: flow.proto, SrcIP: vipIP, DstIP: client}
		offendingIP, offendingIPLayer = ip, ip
	} else {
		ip := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: flow.proto, SrcIP: vipIP, DstIP: client6}
		offendingIP, offendingIPLayer = ip, ip
	}

	var transport gopacket.SerializableLayer
	if flow.proto == layers.IPProtocolUDP {
		udp := &layers.UDP{SrcPort: layers.UDPPort(flow.port), DstPort: 12345}
		require.NoError(t, udp.SetNetworkLayerForChecksum(offendingIP))
		transport = udp
	} else {
		tcp := &layers.TCP{SrcPort: layers.TCPPort(flow.port), DstPort: 12345}
		require.NoError(t, tcp.SetNetworkLayerForChecksum(offendingIP))
		transport = tcp
	}

	buf := gopacket.NewSerializeBuffer()
	require.NoError(t, gopacket.SerializeLayers(
		buf,
		gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
		offendingIPLayer,
		transport,
	))
	offending := buf.Bytes()

	eth := &layers.Ethernet{
		SrcMAC: xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC: xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
	}

	if flow.vip.Is4() {
		eth.EthernetType = layers.EthernetTypeIPv4
		ip := &layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolICMPv4,
			SrcIP:    router,
			DstIP:    vipIP,
		}
		icmp := &layers.ICMPv4{
			TypeCode: layers.CreateICMPv4TypeCode(
				layers.ICMPv4TypeDestinationUnreachable,
				layers.ICMPv4CodeFragmentationNeeded,
			),
		}

		return xpacket.LayersToPacket(t, eth, ip, icmp, gopacket.Payload(offending))
	}

	eth.EthernetType = layers.EthernetTypeIPv6
	ip := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      router6,
		DstIP:      vipIP,
	}
	icmp := &layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypePacketTooBig, 0),
	}
	require.NoError(t, icmp.SetNetworkLayerForChecksum(ip))

	// The message body opens with the MTU the error reports.
	mtu := []byte{0, 0, 0x05, 0x00}

	return xpacket.LayersToPacket(t, eth, ip, icmp, gopacket.Payload(append(mtu, offending...)))
}

// Test_Unrdup_ClassifiesTheQuotedEndpoint verifies that an ICMP error is
// cloned to the peers of the service serving the quoted VIP, port and
// transport, and that an error quoting any other endpoint passes untouched.
//
// Each error is addressed to the VIP it quotes, so every case reaches the
// endpoint lookup.
func Test_Unrdup_ClassifiesTheQuotedEndpoint(t *testing.T) {
	vip6 := netip.MustParseAddr("2001:db8::1")
	const otherPort = 8443
	const highestPort = 65535

	harness := setupServices(t, bothSources(), []unrdupshm.Service{
		{
			VIP:   vip,
			Peers: []netip.Addr{peerV4},
			Endpoints: []unrdupshm.Endpoint{
				{Port: servicePort, Proto: ipprotoTCP},
				{Port: servicePort, Proto: ipprotoUDP},
				{Port: highestPort, Proto: ipprotoTCP},
			},
		},
		{
			VIP:       vip,
			Peers:     []netip.Addr{peerV6},
			Endpoints: []unrdupshm.Endpoint{{Port: otherPort, Proto: ipprotoUDP}},
		},
		{
			VIP:   vip6,
			Peers: []netip.Addr{peerV4, peerV6},
			Endpoints: []unrdupshm.Endpoint{
				{Port: servicePort, Proto: ipprotoTCP},
				{Port: otherPort, Proto: ipprotoUDP},
			},
		},
	})

	tcp, udp := layers.IPProtocolTCP, layers.IPProtocolUDP
	cases := []struct {
		name  string
		flow  offendingFlow
		peers []netip.Addr
	}{
		{
			name:  "tcp endpoint of an ipv4 vip",
			flow:  offendingFlow{vip, servicePort, tcp},
			peers: []netip.Addr{peerV4},
		},
		{
			name:  "udp endpoint sharing the tcp endpoint's port",
			flow:  offendingFlow{vip, servicePort, udp},
			peers: []netip.Addr{peerV4},
		},
		{
			name:  "another service's port on the same vip",
			flow:  offendingFlow{vip, otherPort, udp},
			peers: []netip.Addr{peerV6},
		},
		{
			name:  "highest port",
			flow:  offendingFlow{vip, highestPort, tcp},
			peers: []netip.Addr{peerV4},
		},
		{
			name:  "tcp endpoint of an ipv6 vip",
			flow:  offendingFlow{vip6, servicePort, tcp},
			peers: []netip.Addr{peerV4, peerV6},
		},
		{
			name:  "udp endpoint of an ipv6 vip",
			flow:  offendingFlow{vip6, otherPort, udp},
			peers: []netip.Addr{peerV4, peerV6},
		},
		{
			name: "ipv4 vip without a service",
			flow: offendingFlow{netip.MustParseAddr("192.0.2.9"), servicePort, tcp},
		},
		{
			name: "ipv6 vip without a service",
			flow: offendingFlow{netip.MustParseAddr("2001:db8::9"), servicePort, tcp},
		},
		{
			name: "ipv4 port without a service",
			flow: offendingFlow{vip, unservedPort, tcp},
		},
		{
			name: "ipv6 port without a service",
			flow: offendingFlow{vip6, unservedPort, tcp},
		},
		{
			name: "port zero",
			flow: offendingFlow{vip, 0, tcp},
		},
		{
			name: "transport the port is not served over",
			flow: offendingFlow{vip, otherPort, tcp},
		},
		{
			name: "transport the highest port is not served over",
			flow: offendingFlow{vip, highestPort, udp},
		},
		{
			name: "ipv6 transport the port is not served over",
			flow: offendingFlow{vip6, servicePort, udp},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			packet := icmpErrorFor(t, tc.flow)

			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)

			if len(tc.peers) == 0 {
				require.Len(t, result.Output, 1, "the error travels on untouched")
				require.Empty(t, result.Drop)
				require.Equal(t, packet.Data(), result.Output[0].RawData)
				return
			}

			require.Len(t, result.Output, len(tc.peers), "one clone per peer of the service")
			require.Len(t, result.Drop, 1, "the error itself is consumed")
			for idx, peer := range tc.peers {
				require.Equal(t, peer.String(), result.Output[idx].DstIP.String())
			}
		})
	}
}

// Test_Unrdup_RefusesInvalidUpdates verifies that the backend refuses an
// update it cannot build as an invalid argument.
func Test_Unrdup_RefusesInvalidUpdates(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		services []unrdupshm.Service
		want     error
	}{
		{name: "vip of no family", services: []unrdupshm.Service{{Peers: []netip.Addr{peerV4}}}, want: unrdupshm.ErrInvalidService},
		{name: "peer of no family", services: []unrdupshm.Service{{VIP: vip, Peers: []netip.Addr{{}}}}, want: unrdupshm.ErrInvalidService},
		{
			name:   "module name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			want:   cpconfig.ErrInvalidName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, agent := newHarness(t)
			backend := newBackend(t, harness, agent)

			_, err := backend.Update(cmp.Or(tc.config, configName), moduleConfig(nil, tc.services))

			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, err, ffi.ErrInvalidArgument)
		})
	}
}

// Test_Unrdup_FailedUpdateKeepsThePublishedConfig verifies that an update
// the agent's memory cannot hold fails as exhausted and changes nothing.
//
// The update gives back every byte it took, and the published
// configuration keeps serving.
func Test_Unrdup_FailedUpdateKeepsThePublishedConfig(t *testing.T) {
	harness, agent := newHarness(t)
	backend := newBackend(t, harness, agent)
	sources := []xnetip.Network{mustNetwork(sourceV4)}
	services := []unrdupshm.Service{{
		VIP:       vip,
		Peers:     []netip.Addr{peerV4},
		Endpoints: []unrdupshm.Endpoint{{Port: servicePort, Proto: ipprotoTCP}},
	}}
	publishServices(t, backend, sources, services)
	wirePipeline(t, harness, agent)
	allocator := &harness.NativeAgent(t, agent).Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)

	restore := nativetest.LeaveOnly(t, allocator)
	_, err := backend.Update(configName, moduleConfig(sources, services))
	restore()

	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	require.ErrorIs(t, err, ffi.ErrResourceExhausted)
	require.Equal(t, free, shmalloc.FreeSize(allocator), "the agent's free bytes")
	result, err := harness.HandlePackets(icmpError(t, net.IP(vip.AsSlice()), servicePort))
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "the published configuration still clones")
	require.Len(t, result.Drop, 1, "the published configuration still consumes the error")
}

// The addresses the frames of the dataplane cases carry.
var (
	errorVIP6    = netip.MustParseAddr("2001:db8::1")
	unservedVIP  = netip.MustParseAddr("192.0.2.9")
	errorClient4 = netip.MustParseAddr("198.51.100.7")
	errorClient6 = netip.MustParseAddr("2001:db8::7")
	errorRouter4 = netip.MustParseAddr("203.0.113.1")
	errorRouter6 = netip.MustParseAddr("fe80::1")
	tunnelSource = netip.MustParseAddr("10.0.0.1")
)

// The lengths of the headers the dataplane cases build frames of by hand,
// and where each header starts in an ICMP error.
const (
	ipv4HeaderLen = 20
	ipv6HeaderLen = 40
	icmpHeaderLen = 8
	extensionLen  = 8

	outer4At = etherHeaderLen
	inner4At = etherHeaderLen + ipv4HeaderLen + icmpHeaderLen
	inner6At = etherHeaderLen + ipv6HeaderLen + icmpHeaderLen
)

// How much of the offending packet an ICMP error quotes: its IP header and
// its ports, its IP header alone, or part of an IPv4 header.
const (
	quoted4Full      = ipv4HeaderLen + 4
	quoted4NoPorts   = ipv4HeaderLen
	quoted4PartialIP = 12
	quoted6Full      = ipv6HeaderLen + 4
	quoted6NoPorts   = ipv6HeaderLen
	quoted6FullExt   = quoted6Full + extensionLen
)

// The IP protocol numbers and ICMP types the dataplane cases use.
const (
	protoICMP         = 1
	protoIPv6         = 41
	protoHopOptions   = 0
	protoAuthHeader   = 51
	protoICMPv6       = 58
	protoDestOptions  = 60
	icmpDestUnreach   = 3
	icmpEcho          = 8
	icmp6PacketTooBig = 2
)

// quotedPacketLength is the length the IP header of a quoted packet
// declares, more than any error quotes, as of a full-sized packet.
const quotedPacketLength = 1400

// quotedError is an ICMP error a router sends the VIP of its family about
// a packet from the source address and port to the client.
type quotedError struct {
	Type   uint8
	Source netip.Addr
	Proto  uint8
	Port   uint16
	// Quoted is the count of the offending packet's bytes the error
	// carries.
	Quoted int
	// Extension puts a destination options header before an IPv6
	// packet's transport.
	Extension bool
}

// frame returns the error as an Ethernet frame from the router of the
// source's family to the VIP of that family.
func (m quotedError) frame() []byte {
	if m.Source.Is4() {
		quote := make([]byte, quoted4Full)
		quote[0] = 0x45
		binary.BigEndian.PutUint16(quote[2:], quotedPacketLength)
		quote[8] = 64
		quote[9] = m.Proto
		copy(quote[12:], m.Source.AsSlice())
		copy(quote[16:], errorClient4.AsSlice())
		binary.BigEndian.PutUint16(quote[ipv4HeaderLen:], m.Port)
		icmp := append([]byte{m.Type, 0, 0, 0, 0, 0, 0, 0}, quote[:m.Quoted]...)
		return ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(errorRouter4, vip, protoICMP, icmp))
	}

	quote := make([]byte, quoted6FullExt)
	quote[0] = 0x60
	binary.BigEndian.PutUint16(quote[4:], quotedPacketLength-ipv6HeaderLen)
	quote[6] = m.Proto
	quote[7] = 64
	copy(quote[8:], m.Source.AsSlice())
	copy(quote[24:], errorClient6.AsSlice())
	transport := ipv6HeaderLen
	if m.Extension {
		quote[6] = protoDestOptions
		quote[ipv6HeaderLen] = m.Proto
		transport += extensionLen
	}
	binary.BigEndian.PutUint16(quote[transport:], m.Port)
	icmp := append([]byte{m.Type, 0, 0, 0, 0, 0, 0, 0}, quote[:m.Quoted]...)
	return ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, errorVIP6, protoICMPv6, icmp))
}

// ethernetFrame returns the payload behind an Ethernet header of the type.
func ethernetFrame(etherType layers.EthernetType, payload []byte) []byte {
	frame := make([]byte, etherHeaderLen, etherHeaderLen+len(payload))
	binary.BigEndian.PutUint16(frame[12:], uint16(etherType))
	return append(frame, payload...)
}

// ipv4Packet returns the payload behind an IPv4 header of the protocol
// between the addresses, with its length and checksum set.
func ipv4Packet(src, dst netip.Addr, proto uint8, payload []byte) []byte {
	header := make([]byte, ipv4HeaderLen, ipv4HeaderLen+len(payload))
	header[0] = 0x45
	binary.BigEndian.PutUint16(header[2:], uint16(ipv4HeaderLen+len(payload)))
	header[8] = 64
	header[9] = proto
	copy(header[12:], src.AsSlice())
	copy(header[16:], dst.AsSlice())
	var sum uint32
	for idx := 0; idx < ipv4HeaderLen; idx += 2 {
		sum += uint32(binary.BigEndian.Uint16(header[idx:]))
	}
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(header[10:], ^uint16(sum))
	return append(header, payload...)
}

// ipv6Packet returns the payload behind an IPv6 header of the next header
// between the addresses, with its payload length set.
func ipv6Packet(src, dst netip.Addr, next uint8, payload []byte) []byte {
	header := make([]byte, ipv6HeaderLen, ipv6HeaderLen+len(payload))
	header[0] = 0x60
	binary.BigEndian.PutUint16(header[4:], uint16(len(payload)))
	header[6] = next
	header[7] = 64
	copy(header[8:], src.AsSlice())
	copy(header[24:], dst.AsSlice())
	return append(header, payload...)
}

// servedError returns the error quoting the whole IP header and the ports
// of a TCP packet from the service port of the IPv4 VIP.
func servedError() quotedError {
	return quotedError{Type: icmpDestUnreach, Source: vip, Proto: ipprotoTCP, Port: servicePort, Quoted: quoted4Full}
}

// servedError6 returns the error quoting the whole IP header and the ports
// of a TCP packet from the service port of the IPv6 VIP.
func servedError6() quotedError {
	return quotedError{Type: icmp6PacketTooBig, Source: errorVIP6, Proto: ipprotoTCP, Port: servicePort, Quoted: quoted6Full}
}

// errorCase is the configuration a dataplane case runs on.
//
// An IPv4 and an IPv6 VIP each serve the service port over TCP to the
// first Peers of the IPv4 and the IPv6 peer. The IPv4 source has the
// prefix length Bits4, a whole address when zero; the IPv6 source is set
// when Source6 asks for it.
type errorCase struct {
	Peers   int
	Bits4   int
	Source6 bool
}

// setup returns a harness running unrdup over the case's configuration.
func (m errorCase) setup(t *testing.T) *dataplaneut.Harness {
	t.Helper()

	sources := []xnetip.Network{mustNetwork(netip.PrefixFrom(tunnelSource, cmp.Or(m.Bits4, 32)))}
	if m.Source6 {
		sources = append(sources, mustNetwork(sourceV6))
	}
	peers := []netip.Addr{peerV4, peerV6}[:m.Peers]
	endpoints := []unrdupshm.Endpoint{{Port: servicePort, Proto: ipprotoTCP}}

	return setupServices(t, sources, []unrdupshm.Service{
		{VIP: vip, Peers: peers, Endpoints: endpoints},
		{VIP: errorVIP6, Peers: peers, Endpoints: endpoints},
	})
}

// runFrame runs one round of the frame and returns what it put out and
// dropped.
func runFrame(t *testing.T, harness *dataplaneut.Harness, frame []byte) *dataplaneut.FrameResult {
	t.Helper()

	result, err := harness.HandleFramesOnDevice(0, 0, frame)
	require.NoError(t, err)
	return result
}

// moduleCounters returns the values of the unrdup module counters by
// name, as the worker counted them.
func moduleCounters(t *testing.T, harness *dataplaneut.Harness) map[string][]uint64 {
	t.Helper()
	return dataplaneut.ValueCounters(harness.ModuleCounters(
		t,
		dataplaneut.CounterPath{
			Device:     deviceName,
			Pipeline:   configName,
			Function:   configName,
			Chain:      configName + "_chain",
			ModuleType: "unrdup",
			ModuleName: configName,
		},
		nil,
	))
}

// Test_Unrdup_ConsumesServedErrors verifies that an ICMP error quoting a
// served endpoint of a service without peers is consumed, cloned nowhere.
func Test_Unrdup_ConsumesServedErrors(t *testing.T) {
	withExtension := servedError6()
	withExtension.Extension = true
	withExtension.Quoted = quoted6FullExt
	cases := []struct {
		name   string
		quoted quotedError
	}{
		{name: "ipv4 error", quoted: servedError()},
		{name: "ipv6 error", quoted: servedError6()},
		{name: "ipv6 error quoting an extension header", quoted: withExtension},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{}.setup(t)

			result := runFrame(t, harness, tc.quoted.frame())

			require.Empty(t, result.Output, "nothing goes out")
			require.Len(t, result.Drop, 1, "the error is consumed")
		})
	}
}

// Test_Unrdup_PassesWhatItDoesNotRedistribute verifies that a packet the
// module does not redistribute travels on untouched.
//
// Such a packet is no ICMP error, or an error the module cannot read, that
// quotes no served endpoint or is not addressed to the VIP it quotes.
func Test_Unrdup_PassesWhatItDoesNotRedistribute(t *testing.T) {
	// with returns the error with a change made to it.
	with := func(quoted quotedError, change func(*quotedError)) quotedError {
		change(&quoted)
		return quoted
	}
	// patched returns the frame of the error with a change made to its
	// bytes.
	patched := func(quoted quotedError, patch func([]byte)) []byte {
		frame := quoted.frame()
		patch(frame)
		return frame
	}
	served6Ext := with(servedError6(), func(quoted *quotedError) {
		quoted.Extension = true
		quoted.Quoted = quoted6FullExt
	})
	cases := []struct {
		name  string
		frame []byte
	}{
		{
			name:  "not icmp",
			frame: ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(errorClient4, vip, ipprotoTCP, make([]byte, 20))),
		},
		{name: "informational icmp", frame: with(servedError(), func(quoted *quotedError) { quoted.Type = icmpEcho }).frame()},
		{name: "vip without a service", frame: with(servedError(), func(quoted *quotedError) { quoted.Source = unservedVIP }).frame()},
		{name: "port without a service", frame: with(servedError(), func(quoted *quotedError) { quoted.Port = unservedPort }).frame()},
		{name: "transport the port is not served over", frame: with(servedError(), func(quoted *quotedError) { quoted.Proto = ipprotoUDP }).frame()},
		{name: "quoted packet of no transport", frame: with(servedError(), func(quoted *quotedError) { quoted.Proto = protoICMP }).frame()},
		{name: "quote ending before the ports", frame: with(servedError(), func(quoted *quotedError) { quoted.Quoted = quoted4NoPorts }).frame()},
		{name: "quote ending inside the ip header", frame: with(servedError(), func(quoted *quotedError) { quoted.Quoted = quoted4PartialIP }).frame()},
		{name: "error quoting nothing", frame: with(servedError(), func(quoted *quotedError) { quoted.Quoted = 0 }).frame()},
		{
			name:  "icmpv6 over ipv4",
			frame: patched(servedError(), func(frame []byte) { frame[outer4At+9] = protoICMPv6 }),
		},
		{
			name:  "later fragment of the error",
			frame: patched(servedError(), func(frame []byte) { binary.BigEndian.PutUint16(frame[outer4At+6:], 1) }),
		},
		{
			name:  "first fragment of the error",
			frame: patched(servedError(), func(frame []byte) { frame[outer4At+6] = 0x20 }),
		},
		{
			name:  "quoted later fragment",
			frame: patched(servedError(), func(frame []byte) { binary.BigEndian.PutUint16(frame[inner4At+6:], 1) }),
		},
		{
			name:  "quoted packet of another ip version",
			frame: patched(servedError(), func(frame []byte) { frame[inner4At] = 0x65 }),
		},
		{
			name:  "quoted packet declaring no bytes past its ip header",
			frame: patched(servedError(), func(frame []byte) { binary.BigEndian.PutUint16(frame[inner4At+2:], ipv4HeaderLen) }),
		},
		{
			name:  "quoted packet declaring a transport shorter than its header",
			frame: patched(servedError(), func(frame []byte) { binary.BigEndian.PutUint16(frame[inner4At+2:], ipv4HeaderLen+2) }),
		},
		{
			name:  "error of another ip version",
			frame: patched(servedError(), func(frame []byte) { frame[outer4At] = 0x65 }),
		},
		{
			name: "error declaring an end before the quoted ports",
			frame: patched(servedError(), func(frame []byte) {
				binary.BigEndian.PutUint16(frame[outer4At+2:], ipv4HeaderLen+icmpHeaderLen+quoted4NoPorts)
			}),
		},
		{
			name:  "quoted authentication header shorter than its minimum",
			frame: patched(served6Ext, func(frame []byte) { frame[inner6At+6] = protoAuthHeader }),
		},
		{
			name:  "error addressed away from the vip it quotes",
			frame: patched(servedError(), func(frame []byte) { copy(frame[outer4At+16:], unservedVIP.AsSlice()) }),
		},
		{
			name:  "quoted ip header shorter than its minimum",
			frame: patched(servedError(), func(frame []byte) { frame[inner4At] = 0x44 }),
		},
		{name: "ipv6 quote ending before the ports", frame: with(servedError6(), func(quoted *quotedError) { quoted.Quoted = quoted6NoPorts }).frame()},
		{
			name: "ipv6 quote ending inside the extension header",
			frame: with(served6Ext, func(quoted *quotedError) {
				quoted.Quoted = quoted6NoPorts + extensionLen
			}).frame(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{}.setup(t)

			result := runFrame(t, harness, tc.frame)

			require.Equal(t, [][]byte{tc.frame}, result.Output, "the packet travels on untouched")
			require.Empty(t, result.Drop)
		})
	}
}

// Test_Unrdup_TunnelsWithTheWholeSource verifies that an IPv4 error is
// tunnelled to an IPv4 peer from a whole-address source as it is.
func Test_Unrdup_TunnelsWithTheWholeSource(t *testing.T) {
	harness := errorCase{Peers: 1}.setup(t)

	result := runFrame(t, harness, servedError().frame())

	require.Len(t, result.Output, 1, "one clone")
	require.Len(t, result.Drop, 1, "the error is consumed")
	clone := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
	require.Equal(t, layers.EthernetTypeIPv4, clone.Layer(layers.LayerTypeEthernet).(*layers.Ethernet).EthernetType)
	outer := clone.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, layers.IPProtocolIPv4, outer.Protocol, "ipv4 in ipv4 tunnel")
	require.Equal(t, peerV4.String(), outer.DstIP.String(), "the peer")
	require.Equal(t, tunnelSource.String(), outer.SrcIP.String(), "the source")
}

// Test_Unrdup_TunnelsAnIPv6ErrorToEachPeer verifies that an IPv6 error is
// tunnelled to each peer in the peer's family, behind one outer header.
func Test_Unrdup_TunnelsAnIPv6ErrorToEachPeer(t *testing.T) {
	harness := errorCase{Peers: 2, Source6: true}.setup(t)
	frame := servedError6().frame()

	result := runFrame(t, harness, frame)

	require.Len(t, result.Output, 2, "one clone per peer")
	require.Len(t, result.Drop, 1, "the error is consumed")

	clone4 := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
	outer4 := clone4.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.Equal(t, layers.IPProtocolIPv6, outer4.Protocol, "ipv6 in ipv4 tunnel")
	require.Equal(t, peerV4.String(), outer4.DstIP.String(), "the ipv4 peer")
	require.Len(t, result.Output[0], len(frame)+ipv4HeaderLen, "the ipv4 clone grows by its outer header")

	clone6 := gopacket.NewPacket(result.Output[1], layers.LayerTypeEthernet, gopacket.Default)
	outer6 := clone6.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	require.Equal(t, layers.IPProtocolIPv6, outer6.NextHeader, "ipv6 in ipv6 tunnel")
	require.Equal(t, peerV6.String(), outer6.DstIP.String(), "the ipv6 peer")
	require.Len(t, result.Output[1], len(frame)+ipv6HeaderLen, "the ipv6 clone grows by its outer header")
}

// cloneSource returns the outer source of the clone an error quoting a
// packet to the client sends the IPv4 peer.
func cloneSource(t *testing.T, harness *dataplaneut.Harness, client netip.Addr) netip.Addr {
	t.Helper()

	frame := servedError().frame()
	copy(frame[inner4At+16:], client.AsSlice())
	result := runFrame(t, harness, frame)
	require.Len(t, result.Output, 1, "one clone")

	source, ok := netip.AddrFromSlice(result.Output[0][outer4At+12 : outer4At+16])
	require.True(t, ok)
	return source
}

// Test_Unrdup_SourceVariesWithTheFlow verifies that errors about flows to
// two clients leave from two sources of the source prefix.
func Test_Unrdup_SourceVariesWithTheFlow(t *testing.T) {
	harness := errorCase{Peers: 1, Bits4: 24}.setup(t)

	first := cloneSource(t, harness, errorClient4)
	second := cloneSource(t, harness, netip.MustParseAddr("198.51.100.8"))

	require.NotEqual(t, first, second, "two clients do not share a source")
}

// Test_Unrdup_SourceAvoidsReservedAddresses verifies that a source prefix
// of four addresses never tunnels from its subnet or broadcast address.
func Test_Unrdup_SourceAvoidsReservedAddresses(t *testing.T) {
	harness := errorCase{Peers: 1, Bits4: 30}.setup(t)

	for client := range byte(8) {
		source := cloneSource(t, harness, netip.AddrFrom4([4]byte{198, 51, 100, client}))

		host := source.As4()[3] & 0x03
		require.True(t, host != 0 && host != 0x03, "client %d: the source %s is reserved", client, source)
	}
}

// Test_Unrdup_CountsRedistributedErrors verifies that a cloned error counts
// as redistributed and each of its clones as sent, with their bytes.
func Test_Unrdup_CountsRedistributedErrors(t *testing.T) {
	harness := errorCase{Peers: 2, Source6: true}.setup(t)
	frame := servedError().frame()

	result := runFrame(t, harness, frame)

	cloneBytes := 0
	for _, clone := range result.Output {
		cloneBytes += len(clone)
	}
	counters := moduleCounters(t, harness)
	require.Equal(t, []uint64{1, uint64(len(frame))}, counters["unrdup_redistributed"], "the error")
	require.Equal(t, []uint64{2, uint64(cloneBytes)}, counters["unrdup_clones_sent"], "one clone per peer")
}

// Test_Unrdup_CountsAPeerWithoutASource verifies that a peer of a family
// without a source counts as skipped and the other peer's clone as sent.
func Test_Unrdup_CountsAPeerWithoutASource(t *testing.T) {
	harness := errorCase{Peers: 2}.setup(t)

	runFrame(t, harness, servedError().frame())

	counters := moduleCounters(t, harness)
	require.Equal(t, []uint64{1}, counters["unrdup_peer_no_source"], "the peer without a source")
	require.Equal(t, uint64(1), counters["unrdup_clones_sent"][0], "the reachable peer")
}

// Test_Unrdup_CountsRejectedErrors verifies that an error the module
// passes counts under the reason it was not redistributed.
func Test_Unrdup_CountsRejectedErrors(t *testing.T) {
	unserved := servedError()
	unserved.Source = unservedVIP
	malformed := servedError()
	malformed.Quoted = quoted4NoPorts
	cases := []struct {
		name    string
		frame   []byte
		counter string
	}{
		{
			name: "error naming no served endpoint",
			frame: func() []byte {
				frame := unserved.frame()
				copy(frame[outer4At+16:], unservedVIP.AsSlice())
				return frame
			}(),
			counter: "unrdup_unserved",
		},
		{
			name: "error addressed away from its own quote",
			frame: func() []byte {
				frame := servedError().frame()
				copy(frame[outer4At+16:], unservedVIP.AsSlice())
				return frame
			}(),
			counter: "unrdup_misaddressed",
		},
		{name: "error whose quote stops before the ports", frame: malformed.frame(), counter: "unrdup_malformed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{}.setup(t)

			runFrame(t, harness, tc.frame)

			require.Equal(t, []uint64{1}, moduleCounters(t, harness)[tc.counter])
		})
	}
}

// receivedClone returns the clone a served IPv4 error sends the IPv4 peer,
// as the peer's own unrdup receives it: still tunnelled.
func receivedClone(t *testing.T, harness *dataplaneut.Harness) []byte {
	t.Helper()

	result := runFrame(t, harness, servedError().frame())
	require.Len(t, result.Output, 1, "one clone")
	return result.Output[0]
}

// Test_Unrdup_PassesTunnelledClones verifies that a clone another unrdup
// tunnelled travels on untouched.
//
// A tunnelled ICMP error counts with its bytes as received; a tunnelled
// packet that is no error counts nowhere.
func Test_Unrdup_PassesTunnelledClones(t *testing.T) {
	cases := []struct {
		name  string
		frame func(t *testing.T, harness *dataplaneut.Harness) []byte
		count bool
	}{
		{name: "clone of an error", frame: receivedClone, count: true},
		{
			name: "clone of no error",
			frame: func(t *testing.T, harness *dataplaneut.Harness) []byte {
				frame := receivedClone(t, harness)
				frame[outer4At+2*ipv4HeaderLen] = icmpEcho
				return frame
			},
		},
		{
			name: "ipv6 error behind an extension header",
			frame: func(t *testing.T, harness *dataplaneut.Harness) []byte {
				icmp := ipv6Packet(errorRouter6, errorVIP6, protoHopOptions, []byte{
					protoICMPv6, 0, 0, 0, 0, 0, 0, 0,
					icmp6PacketTooBig, 0, 0, 0, 0, 0, 0, 0,
				})
				return ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(tunnelSource, peerV4, protoIPv6, icmp))
			},
			count: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{Peers: 1}.setup(t)
			frame := tc.frame(t, harness)
			before := moduleCounters(t, harness)["unrdup_tunneled_received"]

			result := runFrame(t, harness, frame)

			require.Equal(t, [][]byte{frame}, result.Output, "the packet travels on untouched")
			require.Empty(t, result.Drop)
			want := before
			if tc.count {
				want = []uint64{before[0] + 1, before[1] + uint64(len(frame))}
			}
			require.Equal(t, want, moduleCounters(t, harness)["unrdup_tunneled_received"])
		})
	}
}
