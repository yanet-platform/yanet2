package unrdup_test

import (
	"cmp"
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
	cplain "github.com/yanet-platform/yanet2/devices/plain/bindings/go/cplain"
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
	_, err = cplain.UpdateDevices(agent, []ffi.DeviceConfig{{
		Name:   deviceName,
		Input:  []ffi.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []ffi.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	}})
	require.NoError(t, err)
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
