package unrdup_test

import (
	"cmp"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	nativeagent "github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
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
	withDecap ...bool,
) *nativetest.Dataplane {
	t.Helper()
	return setupHarnessForVIP(t, vip, sources, peers, withDecap...)
}

func setupHarnessForVIP(
	t *testing.T,
	serviceVIP netip.Addr,
	sources []xnetip.Network,
	peers []netip.Addr,
	withDecap ...bool,
) *nativetest.Dataplane {
	t.Helper()

	return setupServices(t, sources, []unrdupconfig.Service{{
		VIP:       serviceVIP,
		Peers:     peers,
		Endpoints: []unrdupconfig.Endpoint{{Port: servicePort, Proto: ipprotoTCP}},
	}}, withDecap...)
}

// setupServices returns a harness whose pipeline runs unrdup over the given
// sources and services, then a sink forwarding every packet back out.
func setupServices(
	t testing.TB,
	sources []xnetip.Network,
	services []unrdupconfig.Service,
	withDecap ...bool,
) *nativetest.Dataplane {
	t.Helper()

	harness, agent := newHarness(t, withDecap...)
	publishServices(t, newBackend(t, harness, agent), sources, services)
	if len(withDecap) != 0 && withDecap[0] {
		backend := decap.NewBackend(agent, cpconfig.WithDelivery(harness.Deliver))
		module, err := backend.Update("decap", decap.PrefixSets{
			Prefixes4: []netip.Prefix{netip.MustParsePrefix("203.0.113.2/32")},
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = module.Free() })
	}
	wirePipeline(t, harness, agent, withDecap...)

	return harness
}

// newHarness returns a one-worker harness of port0 with an agent attached
// and nothing published.
func newHarness(t testing.TB, withDecap ...bool) (*nativetest.Dataplane, *nativeagent.Agent) {
	t.Helper()

	modules := []string{"unrdup", "forward"}
	if len(withDecap) != 0 && withDecap[0] {
		modules = []string{"decap", "unrdup", "forward"}
	}
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(unrdupCPSize),
		DPMemory:    uint64(unrdupDPSize),
		Workers:     1,
		Devices:     []string{deviceName},
		Modules:     modules,
		DeviceTypes: []string{"plain"},
	})

	agent := harness.AttachAgent(t, "unrdup-test", uint64(unrdupMemSize))

	return harness, agent
}

// newBackend returns an unrdup backend publishing natively through the
// agent, delivering each generation to the harness's workers.
func newBackend(t testing.TB, harness *nativetest.Dataplane, agent *nativeagent.Agent) unrdup.Backend {
	t.Helper()
	return unrdup.NewBackend(agent, cpconfig.WithDelivery(harness.Deliver))
}

// moduleConfig returns the configuration of the sources, each taken as
// its family's, and the services.
func moduleConfig(sources []xnetip.Network, services []unrdupconfig.Service) *unrdupconfig.Config {
	config := &unrdupconfig.Config{Services: services}
	for _, source := range sources {
		if network, ok := source.IPv4(); ok {
			config.SourceV4 = network
		} else if network, ok := source.IPv6(); ok {
			config.SourceV6 = network
		}
	}
	return config
}

// publishServices publishes the configuration of the sources and services
// under the test's name through the backend.
func publishServices(
	t testing.TB,
	backend unrdup.Backend,
	sources []xnetip.Network,
	services []unrdupconfig.Service,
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

func wirePipeline(t testing.TB, harness *nativetest.Dataplane, agent *nativeagent.Agent, withDecap ...bool) {
	t.Helper()

	sinkName := configName + "-sink"
	forwardtest.PublishSink(t, harness, agent, sinkName, forwardtest.AllRules(deviceName))

	chainModules := make([]cpconfig.ChainModuleConfig, 0, 3)
	if len(withDecap) != 0 && withDecap[0] {
		chainModules = append(chainModules, cpconfig.ChainModuleConfig{
			Type: "decap", Name: "decap",
		})
	}
	chainModules = append(chainModules,
		cpconfig.ChainModuleConfig{Type: "unrdup", Name: configName},
		cpconfig.ChainModuleConfig{Type: "forward", Name: sinkName},
	)
	harness.WireInput(t, agent, deviceName, configName, chainModules)
}

func icmpError(t testing.TB, srcIP net.IP, port layers.TCPPort) gopacket.Packet {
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

	packet, err := xpacket.LayersToPacketChecked(eth, ip, icmp, gopacket.Payload(offending))
	require.NoError(t, err)
	return packet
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

// Test_Unrdup_ClonesDeclaredExtent verifies that the clone ends at the
// declared IP length while the consumed frame retains its padding.
func Test_Unrdup_ClonesDeclaredExtent(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	frame := icmpError(t, net.IP(vip.AsSlice()), servicePort).Data()
	padded := append(frame, 0xde, 0xad, 0xbe, 0xef)
	result := runFrame(t, harness, padded)
	require.Len(t, result.Output, 1)
	require.Equal(t, [][]byte{padded}, result.Drop)
	require.Zero(t, result.OutstandingMbufs)
	outer := result.Output[0][etherHeaderLen:]
	require.Equal(t, len(outer), int(binary.BigEndian.Uint16(outer[2:4])))
	require.Equal(t, frame[etherHeaderLen:], outer[ipv4HeaderLen:])
	require.Equal(t, []uint64{1, uint64(len(frame) + ipv4HeaderLen)}, moduleCounters(t, harness)["unrdup_clones_sent"])
}

// Test_Unrdup_LooksUpQuotedPort verifies that changing only the low port
// byte bypasses redistribution and leaves the clone counters untouched.
func Test_Unrdup_LooksUpQuotedPort(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4})
	frame := icmpError(t, net.IP(vip.AsSlice()), servicePort).Data()
	other := icmpError(t, net.IP(vip.AsSlice()), servicePort+1).Data()
	result, err := harness.Round(0, 0, frame, other)
	require.NoError(t, err)
	require.Equal(t, [][]byte{frame}, result.Drop)
	require.Len(t, result.Output, 2)
	require.Equal(t, other, result.Output[1])
	require.Equal(t, peerV4.AsSlice(), result.Output[0][etherHeaderLen+16:etherHeaderLen+20])
	require.Equal(t, frame[etherHeaderLen:], result.Output[0][etherHeaderLen+20:])
	counters := moduleCounters(t, harness)
	require.Equal(t, []uint64{1}, counters["unrdup_unserved"])
	require.Equal(t, []uint64{1, uint64(len(frame))}, counters["unrdup_redistributed"])
	require.Equal(t, []uint64{1, uint64(len(result.Output[0]))}, counters["unrdup_clones_sent"])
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

// Test_Unrdup_RequiresCarrierDestinationMatch verifies that an otherwise
// served quote does not fan out when the carrier targets a different address.
func Test_Unrdup_RequiresCarrierDestinationMatch(t *testing.T) {
	harness := setupHarness(t, bothSources(), []netip.Addr{peerV4, peerV6})
	packet := withCarrierDestination(
		t, icmpError(t, net.IP(vip.AsSlice()), servicePort), "192.0.2.9",
	)

	result, err := harness.HandlePackets(packet)
	require.NoError(t, err)
	require.Empty(t, result.Output, "a mismatched carrier must not fan out")
	require.Len(t, result.Drop, 1, "the mismatched error is consumed")
}

// Test_Unrdup_ValidatesIPv4QuoteBeforeFanout verifies that peer selection
// requires a bounded quote with enough transport bytes to identify the flow.
func Test_Unrdup_ValidatesIPv4QuoteBeforeFanout(t *testing.T) {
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
		{"first-fragment-ports-past-declared-length", func() gopacket.Packet {
			raw := append([]byte(nil), firstFragmentRaw...)
			binary.BigEndian.PutUint16(raw[44:46], 20+2)
			sealCarrierIPv4(raw)
			return packetFromBytes(raw)
		}(), false},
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

// Test_Unrdup_DropsRealFragments verifies that real fragments never fan out
// but an IPv6 atomic fragment can still carry a served error.
func Test_Unrdup_DropsRealFragments(t *testing.T) {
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

// Test_Unrdup_RejectsUnsupportedICMPTypes verifies that a served quote does
// not override the rejection of an unsupported enclosing type.
func Test_Unrdup_RejectsUnsupportedICMPTypes(t *testing.T) {
	for _, test := range []struct {
		name   string
		typeID byte
	}{{"source_quench", 4}, {"redirect", 5}} {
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

// Test_Unrdup_ValidatesIPv6QuoteExtensions verifies that an extension walk
// must reach a usable quoted flow within its bounds before fanout.
func Test_Unrdup_ValidatesIPv6QuoteExtensions(t *testing.T) {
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

// Test_Unrdup_UsesInnerDestinationAfterDecapsulation verifies that peer
// selection checks the carrier destination rather than the tunnel endpoint.
func Test_Unrdup_UsesInnerDestinationAfterDecapsulation(t *testing.T) {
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
			name: "fragmented non-ICMP traffic",
			packet: func(t *testing.T) gopacket.Packet {
				eth := &layers.Ethernet{
					SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
					DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
					EthernetType: layers.EthernetTypeIPv4,
				}
				ip := &layers.IPv4{
					Version:    4,
					TTL:        64,
					Protocol:   layers.IPProtocolUDP,
					SrcIP:      client,
					DstIP:      net.IP(vip.AsSlice()),
					Id:         1,
					FragOffset: 4,
				}
				return xpacket.LayersToPacket(t, eth, ip, gopacket.Payload(make([]byte, 16)))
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

	harness := setupServices(t, bothSources(), []unrdupconfig.Service{
		{
			VIP:   vip,
			Peers: []netip.Addr{peerV4},
			Endpoints: []unrdupconfig.Endpoint{
				{Port: servicePort, Proto: ipprotoTCP},
				{Port: servicePort, Proto: ipprotoUDP},
				{Port: highestPort, Proto: ipprotoTCP},
			},
		},
		{
			VIP:       vip,
			Peers:     []netip.Addr{peerV6},
			Endpoints: []unrdupconfig.Endpoint{{Port: otherPort, Proto: ipprotoUDP}},
		},
		{
			VIP:   vip6,
			Peers: []netip.Addr{peerV4, peerV6},
			Endpoints: []unrdupconfig.Endpoint{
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

// Test_Unrdup_FailedUpdateKeepsThePublishedConfig verifies that an update
// the agent's memory cannot hold fails as exhausted and changes nothing.
//
// The update gives back every byte it took, and the published
// configuration keeps serving.
func Test_Unrdup_FailedUpdateKeepsThePublishedConfig(t *testing.T) {
	harness, agent := newHarness(t)
	backend := newBackend(t, harness, agent)
	sources := []xnetip.Network{mustNetwork(sourceV4)}
	services := []unrdupconfig.Service{{
		VIP:       vip,
		Peers:     []netip.Addr{peerV4},
		Endpoints: []unrdupconfig.Endpoint{{Port: servicePort, Proto: ipprotoTCP}},
	}}
	publishServices(t, backend, sources, services)
	wirePipeline(t, harness, agent)
	allocator := &agent.Agent.BlockAllocator
	free := agent.FreeSize()

	restore := nativetest.LeaveOnly(t, allocator)
	_, err := backend.Update(configName, moduleConfig(sources, services))
	restore()

	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	require.Equal(t, free, agent.FreeSize(), "the agent's free bytes")
	result, err := harness.HandlePackets(icmpError(t, net.IP(vip.AsSlice()), servicePort))
	require.NoError(t, err)
	require.Len(t, result.Output, 1, "the published configuration still clones")
	require.Len(t, result.Drop, 1, "the published configuration still consumes the error")
}

// Test_Unrdup_EmptyUpdateClearsPublishedServices verifies that an empty update
// replaces a live service set, not just an initially empty configuration.
func Test_Unrdup_EmptyUpdateClearsPublishedServices(t *testing.T) {
	harness, agent := newHarness(t)
	backend := newBackend(t, harness, agent)
	sources := []xnetip.Network{mustNetwork(sourceV4)}
	publishServices(t, backend, sources, []unrdupconfig.Service{{
		VIP:       vip,
		Peers:     []netip.Addr{peerV4},
		Endpoints: []unrdupconfig.Endpoint{{Port: servicePort, Proto: ipprotoTCP}},
	}})
	wirePipeline(t, harness, agent)
	frame := servedError().frame()
	before := runFrame(t, harness, frame)
	require.Len(t, before.Output, 1, "the published service clones")
	require.Len(t, before.Drop, 1, "the published service consumes the error")

	module, err := backend.Update(configName, moduleConfig(sources, nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = module.Free() })

	after := runFrame(t, harness, frame)
	require.Equal(t, [][]byte{frame}, after.Output, "the removed endpoint passes unchanged without clones")
	require.Empty(t, after.Drop)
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
	icmpEchoReply     = 0
	icmp6PacketTooBig = 2
	icmp6Echo         = 128
	icmp6EchoReply    = 129
	icmp6Redirect     = 137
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
		frame := ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(errorRouter4, m.Source, protoICMP, icmp))
		sealCarrierIPv4(frame)
		return frame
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
	frame := ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, m.Source, protoICMPv6, icmp))
	sealCarrierIPv6(frame)
	return frame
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

// echoFrame returns an echo request or reply of the type from the client
// to the VIP of its family, carrying an identifier, a sequence and a payload.
func echoFrame(icmpType uint8) []byte {
	message := append([]byte{icmpType, 0, 0, 0, 0x12, 0x34, 0, 1}, "yanet-unrdup-echo"...)
	if icmpType >= icmp6Echo {
		frame := ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorClient6, errorVIP6, protoICMPv6, message))
		sealCarrierIPv6(frame)
		return frame
	}
	frame := ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(errorClient4, vip, protoICMP, message))
	sealCarrierIPv4(frame)
	return frame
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
func (m errorCase) setup(t *testing.T) *nativetest.Dataplane {
	t.Helper()

	sources := []xnetip.Network{mustNetwork(netip.PrefixFrom(tunnelSource, cmp.Or(m.Bits4, 32)))}
	if m.Source6 {
		sources = append(sources, mustNetwork(sourceV6))
	}
	peers := []netip.Addr{peerV4, peerV6}[:m.Peers]
	endpoints := []unrdupconfig.Endpoint{{Port: servicePort, Proto: ipprotoTCP}}

	return setupServices(t, sources, []unrdupconfig.Service{
		{VIP: vip, Peers: peers, Endpoints: endpoints},
		{VIP: errorVIP6, Peers: peers, Endpoints: endpoints},
	})
}

// runFrame runs one round of the frame and returns what it put out and
// dropped.
func runFrame(t *testing.T, harness *nativetest.Dataplane, frame []byte) *nativetest.RoundResult {
	t.Helper()

	result, err := harness.Round(0, 0, frame)
	require.NoError(t, err)
	return result
}

// moduleCounters returns the values of the unrdup module counters by
// name, as the worker counted them.
func moduleCounters(t *testing.T, harness *nativetest.Dataplane) map[string][]uint64 {
	t.Helper()
	return nativetest.ValueCounters(harness.ModuleCounters(
		t,
		zone.ModulePosition{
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

// Test_Unrdup_HandlesNonRedistributedPackets verifies that unserved traffic
// and echo messages are told apart from malformed or misaddressed errors,
// which the accepted policy consumes.
func Test_Unrdup_HandlesNonRedistributedPackets(t *testing.T) {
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
		if quoted.Source.Is4() {
			sealCarrierIPv4(frame)
		} else {
			sealCarrierIPv6(frame)
		}
		return frame
	}
	served6Ext := with(servedError6(), func(quoted *quotedError) {
		quoted.Extension = true
		quoted.Quoted = quoted6FullExt
	})
	cases := []struct {
		name        string
		frame       []byte
		passthrough bool
	}{
		{
			name:        "not icmp",
			frame:       ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(errorClient4, vip, ipprotoTCP, make([]byte, 20))),
			passthrough: true,
		},
		{name: "icmp echo message", frame: with(servedError(), func(quoted *quotedError) { quoted.Type = icmpEcho }).frame(), passthrough: true},
		{name: "icmpv6 redirect", frame: with(servedError6(), func(quoted *quotedError) { quoted.Type = icmp6Redirect }).frame()},
		{name: "vip without a service", frame: with(servedError(), func(quoted *quotedError) { quoted.Source = unservedVIP }).frame(), passthrough: true},
		{name: "port without a service", frame: with(servedError(), func(quoted *quotedError) { quoted.Port = unservedPort }).frame(), passthrough: true},
		{name: "transport the port is not served over", frame: with(servedError(), func(quoted *quotedError) { quoted.Proto = ipprotoUDP }).frame(), passthrough: true},
		{name: "quoted packet of no transport", frame: with(servedError(), func(quoted *quotedError) { quoted.Proto = protoICMP }).frame()},
		{name: "quote ending before the ports", frame: with(servedError(), func(quoted *quotedError) { quoted.Quoted = quoted4NoPorts }).frame()},
		{name: "quote ending inside the ip header", frame: with(servedError(), func(quoted *quotedError) { quoted.Quoted = quoted4PartialIP }).frame()},
		{name: "error quoting nothing", frame: with(servedError(), func(quoted *quotedError) { quoted.Quoted = 0 }).frame()},
		{
			name:        "icmpv6 over ipv4",
			frame:       patched(servedError(), func(frame []byte) { frame[outer4At+9] = protoICMPv6 }),
			passthrough: true,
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

			if tc.passthrough {
				require.Equal(t, [][]byte{tc.frame}, result.Output, "the packet travels on untouched")
				require.Empty(t, result.Drop)
			} else {
				require.Empty(t, result.Output, "a malformed or misaddressed error is not forwarded")
				require.Len(t, result.Drop, 1, "the error is consumed")
			}
		})
	}
}

// echoMessages are the echo requests and replies the echo cases send to the
// VIP of their family.
var echoMessages = []struct {
	name     string
	icmpType uint8
}{
	{name: "ipv4 echo request", icmpType: icmpEcho},
	{name: "ipv4 echo reply", icmpType: icmpEchoReply},
	{name: "ipv6 echo request", icmpType: icmp6Echo},
	{name: "ipv6 echo reply", icmpType: icmp6EchoReply},
}

// Test_Unrdup_PassesEchoMessages verifies that an echo request or reply to
// a served VIP travels on untouched, in both families.
func Test_Unrdup_PassesEchoMessages(t *testing.T) {
	for _, tc := range echoMessages {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{}.setup(t)
			frame := echoFrame(tc.icmpType)

			result := runFrame(t, harness, frame)

			require.Equal(t, [][]byte{frame}, result.Output, "the message travels on untouched")
			require.Empty(t, result.Drop, "the message is not consumed")
		})
	}
}

// Test_Unrdup_LeavesEchoUncounted verifies that a passed echo message
// leaves the counter of malformed errors untouched.
func Test_Unrdup_LeavesEchoUncounted(t *testing.T) {
	for _, tc := range echoMessages {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{}.setup(t)

			runFrame(t, harness, echoFrame(tc.icmpType))

			require.Equal(t, []uint64{0}, moduleCounters(t, harness)["unrdup_malformed"])
		})
	}
}

// corruptEchoFrame returns the echo frame with its message checksum spoiled.
func corruptEchoFrame(icmpType uint8) []byte {
	frame := echoFrame(icmpType)
	checksumAt := etherHeaderLen + ipv4HeaderLen + 2
	if icmpType >= icmp6Echo {
		checksumAt = etherHeaderLen + ipv6HeaderLen + 2
	}
	binary.BigEndian.PutUint16(frame[checksumAt:], binary.BigEndian.Uint16(frame[checksumAt:])^0x5a5a)
	return frame
}

// Test_Unrdup_RejectsCorruptEcho verifies that an echo message with a bad
// checksum is still consumed as a malformed packet, before its type is read.
func Test_Unrdup_RejectsCorruptEcho(t *testing.T) {
	for _, tc := range echoMessages {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{}.setup(t)

			result := runFrame(t, harness, corruptEchoFrame(tc.icmpType))

			require.Empty(t, result.Output, "a corrupt echo message is not forwarded")
			require.Len(t, result.Drop, 1, "the message is consumed")
			require.Equal(t, []uint64{1}, moduleCounters(t, harness)["unrdup_malformed"], "consumed as malformed")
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
func cloneSource(t *testing.T, harness *nativetest.Dataplane, client netip.Addr) netip.Addr {
	t.Helper()

	frame := servedError().frame()
	copy(frame[inner4At+16:], client.AsSlice())
	sealCarrierIPv4(frame)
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

// Test_Unrdup_CountsRejectedErrors pins the reason an error is not redistributed.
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
				sealCarrierIPv4(frame)
				return frame
			}(),
			counter: "unrdup_unserved",
		},
		{
			name: "error addressed away from its own quote",
			frame: func() []byte {
				frame := servedError().frame()
				copy(frame[outer4At+16:], unservedVIP.AsSlice())
				sealCarrierIPv4(frame)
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
func receivedClone(t *testing.T, harness *nativetest.Dataplane) []byte {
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
		frame func(t *testing.T, harness *nativetest.Dataplane) []byte
		count bool
	}{
		{name: "clone of an error", frame: receivedClone, count: true},
		{
			name: "clone of no error",
			frame: func(t *testing.T, harness *nativetest.Dataplane) []byte {
				frame := receivedClone(t, harness)
				frame[outer4At+2*ipv4HeaderLen] = icmpEcho
				// Skip the tunnel header so the sealer targets the carried ICMP.
				sealCarrierIPv4(frame[ipv4HeaderLen:])
				return frame
			},
		},
		{
			name: "ipv6 error behind an extension header",
			frame: func(t *testing.T, harness *nativetest.Dataplane) []byte {
				inner := ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, errorVIP6, protoICMPv6,
					[]byte{icmp6PacketTooBig, 0, 0, 0, 0, 0, 0, 0}))
				sealCarrierIPv6(inner)
				icmp := ipv6Packet(errorRouter6, errorVIP6, protoHopOptions,
					append([]byte{protoICMPv6, 0, 0, 0, 0, 0, 0, 0}, inner[etherHeaderLen+ipv6HeaderLen:]...))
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

// Test_Unrdup_RequiresExactTunnelExtent verifies that bytes after the inner
// datagram preclude clone accounting only when declared inside the tunnel.
func Test_Unrdup_RequiresExactTunnelExtent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol uint8
		inner    []byte
	}{
		{"ipv4 inner", uint8(layers.IPProtocolIPv4), servedError().frame()},
		{"ipv6 inner", protoIPv6, servedError6().frame()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{Peers: 1}.setup(t)
			inner := tc.inner[etherHeaderLen:]
			tunnel := ipv4Packet(tunnelSource, peerV4, tc.protocol, inner)
			padded := append(ethernetFrame(layers.EthernetTypeIPv4, tunnel), 0)
			wrongExtent := append([]byte(nil), padded...)
			length := wrongExtent[outer4At+2:]
			binary.BigEndian.PutUint16(length, binary.BigEndian.Uint16(length)+1)
			sealCarrierIPv4(wrongExtent)

			for _, frame := range [][]byte{wrongExtent, padded} {
				result := runFrame(t, harness, frame)
				require.Equal(t, [][]byte{frame}, result.Output)
				require.Empty(t, result.Drop)
			}
			require.Equal(t, []uint64{1, uint64(len(padded))},
				moduleCounters(t, harness)["unrdup_tunneled_received"],
			)
		})
	}
}

// Test_Unrdup_RejectsLiveAH verifies that admission drops a reached AH
// before dispatch, but keeps normal extensions and uninspected fragments.
func Test_Unrdup_RejectsLiveAH(t *testing.T) {
	udp := []byte{0, 1, 0, 2, 0, 8, 0, 0}
	authentication := append([]byte{byte(layers.IPProtocolUDP), 1, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1}, udp...)
	for _, tc := range []struct {
		name  string
		frame []byte
		drop  bool
	}{
		{"ipv4", ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(errorRouter4, vip, protoAuthHeader, authentication)), true},
		{"ipv6", ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, errorVIP6, protoAuthHeader, authentication)), true},
		{"ipv6 after hop options", ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, errorVIP6, protoHopOptions,
			append([]byte{protoAuthHeader, 0, 0, 0, 0, 0, 0, 0}, authentication...))), true},
		{"ipv6 hop options without ah", ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, errorVIP6, protoHopOptions,
			append([]byte{byte(layers.IPProtocolUDP), 0, 0, 0, 0, 0, 0, 0}, udp...))), false},
		{"ipv6 noninitial fragment", ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(errorRouter6, errorVIP6, byte(layers.IPProtocolIPv6Fragment),
			append([]byte{protoAuthHeader, 0, 0, 8, 0, 0, 0, 1}, udp...))), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{Peers: 1}.setup(t)
			result := runFrame(t, harness, tc.frame)
			if tc.drop {
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{tc.frame}, result.Drop)
			} else {
				require.Equal(t, [][]byte{tc.frame}, result.Output)
				require.Empty(t, result.Drop)
			}
			require.Equal(t, []uint64{0}, moduleCounters(t, harness)["unrdup_malformed"])
		})
	}
}

// Test_Unrdup_ValidatesBaseBeforeFragment verifies that the version check
// classifies malformed ICMP before the fragment floor in both families.
func Test_Unrdup_ValidatesBaseBeforeFragment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fragment gopacket.Packet
	}{
		{"ipv4", withOuterIPv4Fragment(packetFromBytes(servedError().frame()), 0x2000)},
		{"ipv6", withOuterIPv6Fragment(packetFromBytes(servedError6().frame()), 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := errorCase{Peers: 1}.setup(t)
			frame := append([]byte(nil), tc.fragment.Data()...)
			require.Len(t, runFrame(t, harness, frame).Drop, 1)
			require.Equal(t, []uint64{0}, moduleCounters(t, harness)["unrdup_malformed"])
			frame[etherHeaderLen] ^= 0x10
			require.Len(t, runFrame(t, harness, frame).Drop, 1)
			require.Equal(t, []uint64{1}, moduleCounters(t, harness)["unrdup_malformed"])
		})
	}
}

// Test_Unrdup_JumboPeerCredits verifies that a skipped IPv4 peer leaves
// the IPv6 clone its full redirect budget and only complete clones count.
func Test_Unrdup_JumboPeerCredits(t *testing.T) {
	frame := make([]byte, 9000)
	copy(frame, servedError().frame())
	frame[len(frame)-1] = 0xab
	binary.BigEndian.PutUint16(frame[outer4At+2:], uint16(len(frame)-etherHeaderLen))
	sealCarrierIPv4(frame)

	source6 := netip.MustParsePrefix("2001:db8:a::1/128")
	sources := []xnetip.Network{mustNetwork(netip.PrefixFrom(tunnelSource, 32)), mustNetwork(source6)}
	inner := frame[etherHeaderLen:]
	const ipip = uint8(layers.IPProtocolIPv4)
	want4 := ethernetFrame(layers.EthernetTypeIPv4, ipv4Packet(tunnelSource, peerV4, ipip, inner))
	binary.BigEndian.PutUint16(want4[outer4At+4:], 1)
	sealCarrierIPv4(want4)
	want6 := ethernetFrame(layers.EthernetTypeIPv6, ipv6Packet(source6.Addr(), peerV6, ipip, inner))

	baseline := setupHarness(t, sources, []netip.Addr{peerV6})
	baselineResult := runFrame(t, baseline, frame)
	require.Equal(t, [][]byte{want6}, baselineResult.Output)
	require.Len(t, baselineResult.OutputDescriptors, 1)
	require.Len(t, baselineResult.DropDescriptors, 1)
	baselineCredits := baselineResult.OutputDescriptors[0].RecircRemaining
	remaining := baselineResult.DropDescriptors[0].RecircRemaining
	require.Positive(t, baselineCredits)
	require.Zero(t, baselineResult.OutstandingMbufs)

	// Round takes one buffer for the input before the module can clone.
	for _, tc := range []struct {
		name             string
		sources          []xnetip.Network
		budget           int
		allocationFailed uint64
		noSource         uint64
		output           [][]byte
	}{
		{"no buffer for either copy", sources, 1, 2, 0, nil},
		{"only IPv6 has a source", sources[1:], 2, 0, 1, [][]byte{want6}},
		{"both peers receive a copy", sources, 3, 0, 0, [][]byte{want4, want6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness := setupHarness(t, tc.sources, []netip.Addr{peerV4, peerV6})
			require.NoError(t, harness.SetAllocationBudget(tc.budget))
			result := runFrame(t, harness, frame)
			require.Equal(t, tc.output, result.Output)
			require.Len(t, result.OutputDescriptors, len(tc.output))
			if len(tc.output) != 0 {
				require.Equal(t, baselineCredits, result.OutputDescriptors[0].RecircRemaining)
			}
			if len(tc.output) == 2 {
				// The second clone takes half the source's remaining credits
				// and spends one on the forward sink's output redirect.
				require.Equal(t, remaining/2-1, result.OutputDescriptors[1].RecircRemaining)
			}
			require.Equal(t, [][]byte{frame}, result.Drop)
			var cloneBytes uint64
			for _, clone := range tc.output {
				cloneBytes += uint64(len(clone))
			}
			counters := moduleCounters(t, harness)
			require.Equal(t, []uint64{uint64(len(tc.output)), cloneBytes}, counters["unrdup_clones_sent"])
			require.Equal(t, []uint64{tc.allocationFailed}, counters["unrdup_clone_failed"])
			require.Equal(t, []uint64{tc.noSource}, counters["unrdup_peer_no_source"])
			require.Equal(t, []uint64{0}, counters["unrdup_encap_failed"])
			require.Zero(t, result.OutstandingMbufs)
		})
	}
}
