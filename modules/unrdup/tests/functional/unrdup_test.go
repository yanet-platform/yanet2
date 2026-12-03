package unrdup_test

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/xnetip"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/bindings/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	cplain "github.com/yanet-platform/yanet2/devices/plain/bindings/go/cplain"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/bindings/go/cforward"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/bindings/go/cunrdup"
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
	withDecap ...bool,
) *dataplaneut.Harness {
	return setupHarnessForVIP(t, vip, sources, peers, withDecap...)
}

func setupHarnessForVIP(
	t *testing.T,
	serviceVIP netip.Addr,
	sources []xnetip.Network,
	peers []netip.Addr,
	withDecap ...bool,
) *dataplaneut.Harness {
	t.Helper()

	modules := []string{"unrdup", "forward"}
	if len(withDecap) != 0 && withDecap[0] {
		modules = []string{"decap", "unrdup", "forward"}
	}
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(unrdupCPSize),
		DPMemory:      uint64(unrdupDPSize),
		WorkerCount:   1,
		Devices:       []string{deviceName},
		Modules:       modules,
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach("unrdup-test", 0, unrdupMemSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	module, err := cunrdup.NewModuleConfig(agent, configName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = module.Free() })

	for _, source := range sources {
		require.NoError(t, module.SetSource(source))
	}
	require.NoError(t, module.UpdateServices([]cunrdup.Service{{
		VIP:       serviceVIP,
		Peers:     peers,
		Endpoints: []cunrdup.Endpoint{{Port: servicePort, Proto: ipprotoTCP}},
	}}))

	require.NoError(t, agent.UpdateModules([]ffi.ModuleConfig{module.AsFFIModule()}))
	if len(withDecap) != 0 && withDecap[0] {
		decapHandle, err := decap.NewBackend(agent).Update("decap", decap.PrefixSets{
			Prefixes4: []netip.Prefix{netip.MustParsePrefix("203.0.113.2/32")},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = decapHandle.Free() })
	}
	wirePipeline(t, agent, len(withDecap) != 0 && withDecap[0])

	return harness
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

func wirePipeline(t *testing.T, agent *ffi.Agent, withDecap ...bool) {
	t.Helper()

	sinkName := configName + "-sink"
	sink, err := forward.NewBackend(agent).Update(sinkName, forward.RuleSet{Compiled: catchAllRules()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sink.Free() })

	chainModules := make([]ffi.ChainModuleConfig, 0, 3)
	if len(withDecap) != 0 && withDecap[0] {
		chainModules = append(chainModules, ffi.ChainModuleConfig{
			Type: "decap", Name: "decap",
		})
	}
	chainModules = append(chainModules,
		ffi.ChainModuleConfig{Type: "unrdup", Name: configName},
		ffi.ChainModuleConfig{Type: "forward", Name: sinkName},
	)

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name:    configName + "_chain",
				Modules: chainModules,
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

func catchAllRules() []cforward.ForwardRule {
	return []cforward.ForwardRule{
		{
			Target:  deviceName,
			Mode:    cforward.ModeOut,
			Counter: "sink4",
			Src4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Dst4s:   []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		},
		{
			Target:  deviceName,
			Mode:    cforward.ModeOut,
			Counter: "sink6",
			Src6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			Dst6s:   []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		},
		{
			Target:  deviceName,
			Mode:    cforward.ModeOut,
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
		DstIP:    srcIP,
	}
	icmp := &layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(
			layers.ICMPv4TypeDestinationUnreachable,
			layers.ICMPv4CodeFragmentationNeeded,
		),
	}

	return xpacket.LayersToPacket(t, eth, ip, icmp, gopacket.Payload(offending))
}

func packetFromBytes(raw []byte) gopacket.Packet {
	return gopacket.NewPacket(raw, layers.LayerTypeEthernet, gopacket.Default)
}

func withCarrierDestination(t *testing.T, packet gopacket.Packet, address string) gopacket.Packet {
	t.Helper()
	raw := append([]byte(nil), packet.Data()...)
	copy(raw[30:34], net.ParseIP(address).To4())
	sealCarrierIPv4(raw)
	return packetFromBytes(raw)
}

func withOuterIPv4Fragment(packet gopacket.Packet, flags uint16) gopacket.Packet {
	raw := append([]byte(nil), packet.Data()...)
	binary.BigEndian.PutUint16(raw[20:22], flags)
	sealCarrierIPv4(raw)
	return packetFromBytes(raw)
}

func withOuterIPv6Fragment(packet gopacket.Packet, flags uint16) gopacket.Packet {
	original := packet.Data()
	raw := make([]byte, len(original)+8)
	copy(raw[:54], original[:54])
	copy(raw[62:], original[54:])
	raw[20] = 44
	binary.BigEndian.PutUint16(raw[18:20], binary.BigEndian.Uint16(original[18:20])+8)
	raw[54] = byte(layers.IPProtocolICMPv6)
	binary.BigEndian.PutUint16(raw[56:58], flags)
	return packetFromBytes(raw)
}

func withIPv4QuoteOptions(packet gopacket.Packet, options []byte) gopacket.Packet {
	raw := packet.Data()
	quoteOffset := etherHeaderLen + 20 + 8
	updated := make([]byte, len(raw)+len(options))
	copy(updated[:quoteOffset+20], raw[:quoteOffset+20])
	copy(updated[quoteOffset+20:], options)
	copy(updated[quoteOffset+20+len(options):], raw[quoteOffset+20:])
	updated[quoteOffset] = 0x40 | byte((20+len(options))/4)
	binary.BigEndian.PutUint16(
		updated[quoteOffset+2:quoteOffset+4],
		binary.BigEndian.Uint16(raw[quoteOffset+2:quoteOffset+4])+uint16(len(options)),
	)
	binary.BigEndian.PutUint16(
		updated[16:18],
		binary.BigEndian.Uint16(raw[16:18])+uint16(len(options)),
	)
	sealCarrierIPv4(updated)
	return packetFromBytes(updated)
}

func withShortIPv4Quote(packet gopacket.Packet, transportBytes int) gopacket.Packet {
	raw := packet.Data()
	quoteOffset := etherHeaderLen + 20 + 8
	short := append([]byte(nil), raw[:quoteOffset+20+transportBytes]...)
	binary.BigEndian.PutUint16(short[16:18], uint16(len(short)-etherHeaderLen))
	sealCarrierIPv4(short)
	return packetFromBytes(short)
}

func encapsulateIPv4(t *testing.T, packet gopacket.Packet, outerDestination string) gopacket.Packet {
	t.Helper()
	inner := packet.Data()[etherHeaderLen:]
	frame := make([]byte, etherHeaderLen+20+len(inner))
	copy(frame[:etherHeaderLen], packet.Data()[:etherHeaderLen])
	copy(frame[etherHeaderLen+20:], inner)
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	frame[14] = 0x45
	binary.BigEndian.PutUint16(frame[16:18], uint16(20+len(inner)))
	frame[22] = 64
	frame[23] = byte(layers.IPProtocolIPv4)
	copy(frame[26:30], net.ParseIP("198.51.100.10").To4())
	copy(frame[30:34], net.ParseIP(outerDestination).To4())
	sealCarrierIPv4(frame)
	return packetFromBytes(frame)
}

func sealCarrierIPv4(frame []byte) {
	ip := frame[etherHeaderLen:]
	binary.BigEndian.PutUint16(ip[10:12], 0)
	binary.BigEndian.PutUint16(ip[10:12], checksum(ip[:20]))
	if ip[9] == byte(layers.IPProtocolICMPv4) {
		icmp := ip[20:int(binary.BigEndian.Uint16(ip[2:4]))]
		binary.BigEndian.PutUint16(icmp[2:4], 0)
		binary.BigEndian.PutUint16(icmp[2:4], checksum(icmp))
	}
}

func checksum(data []byte) uint16 {
	var sum uint32
	for len(data) >= 2 {
		sum += uint32(binary.BigEndian.Uint16(data[:2]))
		data = data[2:]
	}
	if len(data) != 0 {
		sum += uint32(data[0]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + sum>>16
	}
	return ^uint16(sum)
}

type ipv6QuoteExtension struct {
	kind   byte
	header []byte
}

func icmp6ErrorWithQuote(
	serviceVIP netip.Addr, extensions ...ipv6QuoteExtension,
) gopacket.Packet {
	var extensionBytes []byte
	for idx, extension := range extensions {
		header := append([]byte(nil), extension.header...)
		if idx+1 == len(extensions) {
			header[0] = byte(layers.IPProtocolTCP)
		} else {
			header[0] = extensions[idx+1].kind
		}
		extensionBytes = append(extensionBytes, header...)
	}

	quote := make([]byte, 40+len(extensionBytes)+4)
	quote[0] = 0x60
	binary.BigEndian.PutUint16(quote[4:6], uint16(len(extensionBytes)+20))
	quote[6] = byte(layers.IPProtocolTCP)
	if len(extensions) != 0 {
		quote[6] = extensions[0].kind
	}
	quote[7] = 64
	copy(quote[8:24], serviceVIP.AsSlice())
	copy(quote[24:40], net.ParseIP("2001:db8::3").To16())
	copy(quote[40:], extensionBytes)
	binary.BigEndian.PutUint16(quote[40+len(extensionBytes):], servicePort)
	binary.BigEndian.PutUint16(quote[42+len(extensionBytes):], 12345)

	frame := make([]byte, etherHeaderLen+40+8+len(quote))
	copy(frame[:6], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})
	copy(frame[6:12], []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	binary.BigEndian.PutUint16(frame[12:14], 0x86dd)
	frame[14] = 0x60
	binary.BigEndian.PutUint16(frame[18:20], uint16(8+len(quote)))
	frame[20] = byte(layers.IPProtocolICMPv6)
	frame[21] = 64
	copy(frame[22:38], net.ParseIP("2001:db8::2").To16())
	copy(frame[38:54], serviceVIP.AsSlice())
	frame[54] = 1 // Destination Unreachable.
	copy(frame[62:], quote)
	sealCarrierIPv6(frame)
	return packetFromBytes(frame)
}

// sealCarrierIPv6 recomputes the checksum of a carrier without extensions.
func sealCarrierIPv6(frame []byte) {
	pseudo := make([]byte, 40, 40+len(frame)-54)
	copy(pseudo, frame[22:54])
	binary.BigEndian.PutUint32(pseudo[32:36], uint32(len(frame)-54))
	pseudo[39] = byte(layers.IPProtocolICMPv6)
	binary.BigEndian.PutUint16(frame[56:58], 0)
	binary.BigEndian.PutUint16(frame[56:58], checksum(append(pseudo, frame[54:]...)))
}

// Test_Unrdup_ClonesDeclaredExtent verifies that padding spanning multiple
// clone buffers is excluded, independently of quote segmentation.
func Test_Unrdup_ClonesDeclaredExtent(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	frame := icmpError(t, net.IP(vip.AsSlice()), servicePort).Data()
	// Exceed the default 16 KiB clone buffer without relying on input splits.
	result, err := harness.HandleSegmentedPacketsFullFrames([][]byte{
		frame, make([]byte, 12000), make([]byte, 12000), make([]byte, 12000),
	})
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	require.Len(t, result.Drop, 1)
	outer := result.Output[0][etherHeaderLen:]
	require.Equal(t, len(outer), int(binary.BigEndian.Uint16(outer[2:4])))
	require.Equal(t, frame[etherHeaderLen:], outer[20:])
}

// Test_Unrdup_LooksUpSegmentedQuote verifies that the service source port
// can straddle segments without changing peer selection.
func Test_Unrdup_LooksUpSegmentedQuote(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	frame := icmpError(t, net.IP(vip.AsSlice()), servicePort).Data()
	const split = etherHeaderLen + 20 + 8 + 20 + 1
	result, err := harness.HandleSegmentedPackets([][]byte{frame[:split], frame[split:]})
	require.NoError(t, err)
	require.Len(t, result.Output, 1)
	require.Equal(t, frame[etherHeaderLen:], result.Output[0][etherHeaderLen+20:])
}

// Test_Unrdup_PreDecapDisposition verifies that a corrupted inner ICMP
// message is rejected while a valid unrelated tunnel reaches the sink intact.
func Test_Unrdup_PreDecapDisposition(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	inner := icmpError(t, net.IP(vip.AsSlice()), servicePort)
	valid := encapsulateIPv4(t, inner, "203.0.113.2").Data()
	invalid := append([]byte(nil), valid...)
	invalid[etherHeaderLen+20+20+2] ^= 1
	echo := append([]byte(nil), inner.Data()...)
	echo[etherHeaderLen+20] = byte(layers.ICMPv4TypeEchoRequest)
	sealCarrierIPv4(echo)
	transit := encapsulateIPv4(t, packetFromBytes(echo), "203.0.113.2").Data()
	inputs := [][][]byte{{valid}, {invalid}, {transit}}
	wantDrop := [][]byte{invalid}
	for _, kind := range []byte{layers.ICMPv4TypeSourceQuench, layers.ICMPv4TypeRedirect} {
		frame := append([]byte(nil), inner.Data()...)
		frame[etherHeaderLen+20] = kind
		sealCarrierIPv4(frame)
		tunnel := encapsulateIPv4(t, packetFromBytes(frame), "203.0.113.2").Data()
		inputs = append(inputs, [][]byte{tunnel})
		wantDrop = append(wantDrop, tunnel)
	}
	result, err := harness.HandleSegmentedPackets(inputs...)
	require.NoError(t, err)
	require.Equal(t, [][]byte{valid, transit}, result.Output)
	require.Equal(t, wantDrop, result.Drop)
	counters := harness.SharedMemory().DPConfig(0).ModuleCounters(
		deviceName, configName, configName, configName+"_chain", "unrdup",
		configName, []string{"unrdup_malformed"},
	)
	require.Len(t, counters, 1)
	require.Equal(t, [][]uint64{{uint64(len(wantDrop))}}, counters[0].Values)
}

func TestUnrdup_TunnelsToEveryPeer(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4, peerV6})

	packet := icmpError(t, net.IP(vip.AsSlice()), servicePort)
	frame := append([]byte(nil), packet.Data()...)
	frame[15], frame[22] = 3, 31
	binary.BigEndian.PutUint16(frame[20:22], 0x4000)
	sealCarrierIPv4(frame)
	packet = packetFromBytes(frame)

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

	v4Outer := v4Clone.RawData[etherHeaderLen:]
	require.Equal(t, byte(0), v4Outer[1], "IPv4 traffic class")
	require.Equal(t, uint16(1), binary.BigEndian.Uint16(v4Outer[4:6]), "IPv4 ID")
	require.Zero(t, binary.BigEndian.Uint16(v4Outer[6:8]), "IPv4 fragmentation field")
	require.Equal(t, byte(64), v4Outer[8], "IPv4 TTL")
	require.Zero(t, checksum(v4Outer[:20]), "valid IPv4 outer checksum")
	require.Equal(t, packet.Data()[etherHeaderLen:], v4Clone.RawData[etherHeaderLen+20:], "complete inner packet")

	require.True(t, v6Clone.IsIPv6)
	require.Equal(t, net.IP(peerV6.AsSlice()).String(), v6Clone.DstIP.String())
	require.Equal(t, layers.IPProtocolIPv4, v6Clone.NextHeader, "ipv4 in ipv6 tunnel")
	require.True(
		t,
		sourceV6.Contains(netip.MustParseAddr(v6Clone.SrcIP.String())),
		"the source stays inside the configured prefix",
	)
	v6Outer := v6Clone.RawData[etherHeaderLen:]
	require.Equal(t, uint32(6<<28), binary.BigEndian.Uint32(v6Outer[:4]), "IPv6 version, traffic class, and flow label")
	require.Equal(t, byte(64), v6Outer[7], "IPv6 Hop Limit")
	require.Equal(t, packet.Data()[etherHeaderLen:], v6Clone.RawData[etherHeaderLen+40:], "complete inner packet")
}

// Test_Unrdup_IPv6CloneHeaders verifies that only the outer fields are normalized.
func Test_Unrdup_IPv6CloneHeaders(t *testing.T) {
	serviceVIP := netip.MustParseAddr("2001:db8::1")
	harness := setupHarnessForVIP(t, serviceVIP, bothSources(), []netip.Addr{peerV4, peerV6})
	frame := append([]byte(nil), icmp6ErrorWithQuote(serviceVIP).Data()...)
	binary.BigEndian.PutUint32(frame[14:18], 0x60312345)
	frame[21] = 31
	result, err := harness.HandlePackets(packetFromBytes(frame))
	require.NoError(t, err)
	require.Len(t, result.Output, 2)
	ip4 := result.Output[0].RawData[etherHeaderLen:]
	require.Equal(t, []byte{0x45, 0}, ip4[:2])
	require.Equal(t, []byte{0, 1, 0, 0, 64, 41}, ip4[4:10])
	require.Equal(t, len(ip4), int(binary.BigEndian.Uint16(ip4[2:4])))
	require.Zero(t, checksum(ip4[:20]))
	require.Equal(t, frame[etherHeaderLen:], ip4[20:])
	ip6 := result.Output[1].RawData[etherHeaderLen:]
	require.Equal(t, uint32(6<<28), binary.BigEndian.Uint32(ip6[:4]))
	require.Equal(t, []byte{41, 64}, ip6[6:8])
	require.Equal(t, len(ip6)-40, int(binary.BigEndian.Uint16(ip6[4:6])))
	require.Equal(t, frame[etherHeaderLen:], ip6[40:])
}

func TestUnrdup_A7RequiresCarrierDestinationToMatchQuoteSource(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4, peerV6})
	packet := withCarrierDestination(
		t, icmpError(t, net.IP(vip.AsSlice()), servicePort), "192.0.2.9",
	)

	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Empty(t, result.Output, "a mismatched carrier must not fan out")
	require.Len(t, result.Drop, 1, "the mismatched error is consumed")
}

// TestUnrdup_RejectsLiveRemainingRouteOnOuterHeader verifies that an
// IPv4 option with an unvisited route on the packet's own header is
// rejected before any lookup, mirroring the quoted-route opacity: a
// remaining route is inert in a quote but not on a live packet. Both
// source-route option types reject.
func TestUnrdup_RejectsLiveRemainingRouteOnOuterHeader(t *testing.T) {
	for _, test := range []struct {
		name   string
		option layers.IPv4Option
	}{
		{
			"lsrr",
			layers.IPv4Option{
				OptionType: 131, OptionLength: 7,
				OptionData: []byte{4, 1, 2, 3, 4},
			},
		},
		{
			"ssrr",
			layers.IPv4Option{
				OptionType: 137, OptionLength: 7,
				OptionData: []byte{4, 1, 2, 3, 4},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
			eth := &layers.Ethernet{
				SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
				DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
				EthernetType: layers.EthernetTypeIPv4,
			}
			ip := &layers.IPv4{
				Version: 4, TTL: 64,
				Protocol: layers.IPProtocolICMPv4,
				SrcIP:    router, DstIP: vip.AsSlice(),
				Options: []layers.IPv4Option{
					test.option,
					{OptionType: 0, OptionLength: 1},
				},
			}
			icmp := &layers.ICMPv4{
				TypeCode: layers.CreateICMPv4TypeCode(
					layers.ICMPv4TypeEchoRequest, 0,
				),
			}

			result, err := harness.HandlePackets(
				xpacket.LayersToPacket(t, eth, ip, icmp, gopacket.Payload("x")),
			)
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Len(t, result.Drop, 1)
		})
	}
}

// TestUnrdup_ExhaustedSourceRouteTransitsOnOuterHeader verifies the
// non-drop control: an exhausted source route (pointer past the option
// length) on the live header stays opaque and the packet transits.
func TestUnrdup_ExhaustedSourceRouteTransitsOnOuterHeader(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	eth := &layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip := &layers.IPv4{
		Version: 4, TTL: 64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    router, DstIP: vip.AsSlice(),
		Options: []layers.IPv4Option{
			{
				OptionType: 131, OptionLength: 7,
				OptionData: []byte{12, 1, 2, 3, 4},
			},
			{OptionType: 0, OptionLength: 1},
		},
	}
	icmp := &layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(
			layers.ICMPv4TypeEchoRequest, 0,
		),
	}

	result, err := harness.HandlePackets(
		xpacket.LayersToPacket(t, eth, ip, icmp, gopacket.Payload("x")),
	)
	require.NoError(t, err)
	require.Empty(t, result.Drop)
	require.Len(t, result.Output, 1)
}

func TestUnrdup_ValidatesIPv4QuoteBeforeFanout(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	remainingRoute := []byte{131, 7, 4, 1, 2, 3, 4, 0}
	exhaustedRoute := []byte{131, 7, 12, 1, 2, 3, 4, 0}
	malformedRoute := []byte{131, 7, 5, 1, 2, 3, 4, 0}
	firstFragment := withOuterIPv4Fragment(
		icmpError(t, net.IP(vip.AsSlice()), servicePort), 0,
	)
	// A first fragment can declare less than the full TCP header.
	firstFragmentRaw := append([]byte(nil), firstFragment.Data()...)
	binary.BigEndian.PutUint16(firstFragmentRaw[44:46], 20+8)
	binary.BigEndian.PutUint16(firstFragmentRaw[48:50], 0x2000)
	sealCarrierIPv4(firstFragmentRaw)
	cases := []struct {
		name       string
		packet     gopacket.Packet
		wantFanout bool
	}{
		{"first-fragment-with-ports", packetFromBytes(firstFragmentRaw), true},
		{"first-fragment-without-both-ports", withShortIPv4Quote(packetFromBytes(firstFragmentRaw), 2), false},
		{"quoted-remaining-route-is-opaque", withIPv4QuoteOptions(icmpError(t, net.IP(vip.AsSlice()), servicePort), remainingRoute), true},
		{"quoted-exhausted-route-is-opaque", withIPv4QuoteOptions(icmpError(t, net.IP(vip.AsSlice()), servicePort), exhaustedRoute), true},
		{"malformed-visited-route", withIPv4QuoteOptions(icmpError(t, net.IP(vip.AsSlice()), servicePort), malformedRoute), false},
		{"truncated-required-port", withShortIPv4Quote(icmpError(t, net.IP(vip.AsSlice()), servicePort), 2), false},
		{"declared-total-shorter-than-header", func() gopacket.Packet {
			raw := append([]byte(nil), icmpError(t, net.IP(vip.AsSlice()), servicePort).Data()...)
			binary.BigEndian.PutUint16(raw[44:46], 10)
			sealCarrierIPv4(raw)
			return packetFromBytes(raw)
		}(), false},
		{"non-initial-fragment", func() gopacket.Packet {
			raw := append([]byte(nil), icmpError(t, net.IP(vip.AsSlice()), servicePort).Data()...)
			binary.BigEndian.PutUint16(raw[48:50], 1)
			sealCarrierIPv4(raw)
			return packetFromBytes(raw)
		}(), false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result, err := harness.HandlePackets(test.packet)
			require.NoError(t, err)
			if test.wantFanout {
				require.Len(t, result.Output, 1)
				require.Len(t, result.Drop, 1)
			} else {
				require.Empty(t, result.Output)
				require.Len(t, result.Drop, 1)
			}
		})
	}
}

func TestUnrdup_DropsRealIPv4AndIPv6Fragments(t *testing.T) {
	for _, test := range []struct {
		name   string
		packet gopacket.Packet
	}{
		{"ipv4-more-fragments", withOuterIPv4Fragment(icmpError(t, net.IP(vip.AsSlice()), servicePort), 0x2000)},
		{"ipv4-non-initial", withOuterIPv4Fragment(icmpError(t, net.IP(vip.AsSlice()), servicePort), 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
			result, err := harness.HandlePackets(test.packet)
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Len(t, result.Drop, 1)
		})
	}

	serviceVIP := netip.MustParseAddr("2001:db8::1")
	for _, test := range []struct {
		name       string
		flags      uint16
		wantFanout bool
	}{
		{"ipv6-more-fragments", 1, false},
		{"ipv6-non-initial", 8, false},
		{"ipv6-atomic", 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarnessForVIP(t, serviceVIP, bothSources(), []netip.Addr{peerV6})
			packet := withOuterIPv6Fragment(
				icmp6ErrorWithQuote(serviceVIP), test.flags,
			)
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			if test.wantFanout {
				require.Len(t, result.Output, 1)
			} else {
				require.Empty(t, result.Output)
			}
			require.Len(t, result.Drop, 1)
		})
	}
}

func TestUnrdup_RejectsUnsupportedICMPTypesBeforeFanout(t *testing.T) {
	for _, test := range []struct {
		name   string
		typeID byte
	}{
		{"source_quench", 4}, {"redirect", 5}, {"timestamp", 13},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
			packet := icmpError(t, net.IP(vip.AsSlice()), servicePort)
			raw := append([]byte(nil), packet.Data()...)
			raw[etherHeaderLen+20] = test.typeID
			sealCarrierIPv4(raw)
			result, err := harness.HandlePackets(packetFromBytes(raw))
			require.NoError(t, err)
			require.Empty(t, result.Output)
			require.Len(t, result.Drop, 1)
		})
	}
}

// TestUnrdup_EchoTransitsBeforeFanout verifies that Echo requests and
// replies are not rejected as unsupported ICMP: the pinned contract
// reserves addressed Echo for reply roles, and unrelated Echo must keep
// its ordinary transit.
func TestUnrdup_EchoTransitsBeforeFanout(t *testing.T) {
	for _, test := range []struct {
		name   string
		typeID byte
	}{
		{"echo_request", 8}, {"echo_reply", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
			packet := icmpError(t, net.IP(vip.AsSlice()), servicePort)
			raw := append([]byte(nil), packet.Data()...)
			raw[etherHeaderLen+20] = test.typeID
			sealCarrierIPv4(raw)
			result, err := harness.HandlePackets(packetFromBytes(raw))
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
		})
	}
}

// TestUnrdup_Echo6TransitsBeforeFanout pins the IPv6 half of the Echo
// transit exemption: an outer ICMPv6 echo request or reply with a valid
// checksum must not be rejected as unsupported ICMP.
func TestUnrdup_Echo6TransitsBeforeFanout(t *testing.T) {
	for _, test := range []struct {
		name   string
		typeID byte
	}{
		{"echo_request", 128}, {"echo_reply", 129},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV6})
			raw := append(
				[]byte(nil),
				icmp6ErrorWithQuote(netip.MustParseAddr("2001:db8::1")).Data()...,
			)
			raw[etherHeaderLen+40] = test.typeID
			sealCarrierIPv6(raw)
			result, err := harness.HandlePackets(packetFromBytes(raw))
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
		})
	}
}

func TestUnrdup_ValidatesIPv6QuoteExtensionsAndFragments(t *testing.T) {
	serviceVIP := netip.MustParseAddr("2001:db8::1")
	harness := setupHarnessForVIP(
		t, serviceVIP, bothSources(), []netip.Addr{peerV6},
	)
	fragment := func(flags uint16) ipv6QuoteExtension {
		header := make([]byte, 8)
		binary.BigEndian.PutUint16(header[2:4], flags)
		return ipv6QuoteExtension{kind: 44, header: header}
	}
	options := make([]byte, 8)
	options[2], options[3] = 0x40, 0 // Unknown action in a quote is opaque.
	badLength := make([]byte, 8)
	badLength[1] = 0xff
	hbh := make([]byte, 8)
	destinationOptions := make([]byte, 8)
	cases := []struct {
		name       string
		extensions []ipv6QuoteExtension
		wantFanout bool
	}{
		{"base-header-and-ports", nil, true},
		{"quoted-first-fragment", []ipv6QuoteExtension{fragment(1)}, true},
		{"quoted-atomic-fragment", []ipv6QuoteExtension{fragment(0)}, true},
		{"quoted-ah", []ipv6QuoteExtension{{51, []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}}}, true},
		{"quoted-option-action-is-not-executed", []ipv6QuoteExtension{{60, options}}, true},
		{"eight-extensions", makeIPv6QuoteExtensions(8), true},
		{"non-initial-fragment", []ipv6QuoteExtension{fragment(8)}, false},
		{"malformed-extension-length", []ipv6QuoteExtension{{60, badLength}}, false},
		{"misplaced-hop-by-hop", []ipv6QuoteExtension{{60, destinationOptions}, {0, hbh}}, false},
		{"ninth-extension", makeIPv6QuoteExtensions(9), false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			packet := icmp6ErrorWithQuote(serviceVIP, test.extensions...)
			if test.name == "quoted-first-fragment" {
				frame := append([]byte(nil), packet.Data()...)
				// Eight bytes each for the Fragment header and fragment data.
				binary.BigEndian.PutUint16(frame[66:68], 16)
				sealCarrierIPv6(frame)
				packet = packetFromBytes(frame)
			}
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			if test.wantFanout {
				require.Len(t, result.Output, 1)
				require.Len(t, result.Drop, 1)
			} else {
				require.Empty(t, result.Output)
				require.Len(t, result.Drop, 1)
			}
		})
	}
}

func makeIPv6QuoteExtensions(count int) []ipv6QuoteExtension {
	extensions := make([]ipv6QuoteExtension, count)
	for idx := range extensions {
		extensions[idx] = ipv6QuoteExtension{kind: 60, header: make([]byte, 8)}
	}
	return extensions
}

func TestUnrdup_DecapThenAppliesA7ToCurrentInnerDestination(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "matching"
		if mismatch {
			name = "mismatch"
		}
		t.Run(name, func(t *testing.T) {
			harness := setupHarness(t, bothSources(), []netip.Addr{peerV4}, true)
			packet := icmpError(t, net.IP(vip.AsSlice()), servicePort)
			if mismatch {
				packet = withCarrierDestination(t, packet, "192.0.2.9")
			}
			packet = encapsulateIPv4(t, packet, "203.0.113.2")
			result, err := harness.HandlePackets(packet)
			require.NoError(t, err)
			if mismatch {
				require.Empty(t, result.Output)
				require.Len(t, result.Drop, 1)
				return
			}
			require.Len(t, result.Output, 1, "the matching post-decap quote fans out")
			require.Len(t, result.Drop, 1, "unrdup consumes the decapped error")
		})
	}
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
