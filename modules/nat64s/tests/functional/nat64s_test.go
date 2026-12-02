package nat64s_test

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane"
	nat64spb "github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64spb/v1"
	fwstatemap "github.com/yanet-platform/yanet2/objects/fwstate/controlplane"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
)

// The endpoints of the scenarios: the client, the public addresses its
// flows are translated to, and the remote, as IPv4 and as embedded under
// the NAT64 prefix. The public addresses are also given in the wire form,
// big-endian integers.
const (
	clientAddress        = "2001:db8::1"
	poolAddress          = "198.51.100.1"
	poolAddressWire      = 0xc6336401
	otherPoolAddress     = "198.51.100.2"
	otherPoolAddressWire = 0xc6336402
	remoteAddress4       = "192.0.2.34"
	remoteAddress6       = "2001:db8:64::c000:222"
	// The scenarios' prefix: the Well-Known Prefix stands for global
	// IPv4 addresses only (RFC 6052 3.1), these remotes for documentation.
	nat64Prefix = "2001:db8:64::/96"
)

var (
	clientHardware  = xerror.Unwrap(net.ParseMAC("00:00:00:00:00:01"))
	gatewayHardware = xerror.Unwrap(net.ParseMAC("00:11:22:33:44:55"))
)

// mustIPv6Prefix builds the wire prefix of valid text, panicking on a
// programming error in the test data.
func mustIPv6Prefix(value string) *commonpb.IPv6Prefix {
	prefix, err := commonpb.NewIPv6PrefixFromPrefix(netip.MustParsePrefix(value))
	if err != nil {
		panic(err)
	}
	return prefix
}

// sessionConfig is a whole config under the scenarios' prefix, translated
// to the public address of the scenarios.
func sessionConfig(mapName string) *nat64spb.Config {
	return sessionConfigFromPool(mapName, poolAddressWire)
}

// sessionConfigFromPool is sessionConfig, translated to the given public
// address in its wire form.
func sessionConfigFromPool(mapName string, pool uint32) *nat64spb.Config {
	return &nat64spb.Config{
		Prefixes: []*commonpb.IPv6Prefix{mustIPv6Prefix(nat64Prefix)},
		Pool:     []*commonpb.IPv4Address{{Addr: pool}},
		Map:      mapName,
	}
}

// sessionMapType is the type the session maps are registered under: the
// fwstate map service's nat64 kind.
const sessionMapType = "nat64state_map"

// setupNAT64sHarness wires the module end to end, down to its service over
// the real backend, next to the map service its session maps come from.
//
// The maps are standalone objects the fwstate map service creates and the
// configs link by name; the scenarios create them as a deployment does.
// The maps are created small: the default sizing needs a block as large
// as the allocator's largest, which a sanitizer build cannot provide.
func setupNAT64sHarness(
	t *testing.T,
) (*dataplaneut.Harness, *ffi.Agent, *fwstatemap.FWStateMapService, *nat64s.NAT64sService) {
	t.Helper()

	return setupNAT64sHarnessInZone(t, 16*datasize.MB)
}

// setupNAT64sHarnessInZone is setupNAT64sHarness in an agent zone of the
// given size.
func setupNAT64sHarnessInZone(
	t *testing.T,
	zone datasize.ByteSize,
) (*dataplaneut.Harness, *ffi.Agent, *fwstatemap.FWStateMapService, *nat64s.NAT64sService) {
	t.Helper()

	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(64 * datasize.MB),
		DPMemory:      uint64(4 * datasize.MB),
		WorkerCount:   1,
		Devices:       []string{"port0"},
		Modules:       []string{"nat64s", "forward"},
		DevicesToLoad: []string{"plain"},
		ObjectsToLoad: []string{sessionMapType},
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)

	agent, err := harness.SharedMemory().AgentAttach(
		"nat64s-functional-test",
		0,
		zone,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	// Both services share the agent here; a deployment gives each its own.
	// The map service is the native control plane's: it takes the native
	// view of the agent the cgo module attached, and hands its
	// publications to the harness's workers.
	maps := fwstatemap.NewFWStateMapService(
		harness.NativeAgent(t, agent),
		fwstatemap.WithUpdateOptions(cpconfig.WithDelivery(harness.NativeDelivery(t))),
	)
	registry := nat64s.NewMapRegistry(agent)
	service := nat64s.NewNAT64sService(nat64s.NewBackend(agent, registry))

	return harness, agent, maps, service
}

// createSessionMap creates a small session map through the map service.
func createSessionMap(t *testing.T, maps *fwstatemap.FWStateMapService, name string) {
	t.Helper()

	_, err := maps.CreateMap(t.Context(), &fwstatemappb.CreateMapRequest{
		Name:             name,
		Kind:             fwstatemappb.Kind_NAT64,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	})
	require.NoError(t, err)
}

// sessionMapStats returns the statistics of the named session map's lan
// and wan tables.
func sessionMapStats(
	t *testing.T,
	maps *fwstatemap.FWStateMapService,
) (*fwstatemappb.MapStats, *fwstatemappb.MapStats) {
	t.Helper()

	resp, err := maps.GetMapStats(
		t.Context(),
		&fwstatemappb.GetMapStatsRequest{Name: "sessions"},
	)
	require.NoError(t, err)
	return resp.GetStats(), resp.GetWanStats()
}

// wireNAT64sPipeline routes a device's traffic through the nat64s config
// and out of the device again.
func wireNAT64sPipeline(
	t *testing.T,
	harness *dataplaneut.Harness,
	agent *ffi.Agent,
	configName string,
) {
	t.Helper()

	sinkName := configName + "-sink"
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
		{
			Target:  "port0",
			Mode:    forwardshm.ModeOut,
			Counter: "sink_l2",
			Devices: filter.Devices{{Name: "port0"}},
		},
	}
	// The forward control plane builds its configs natively: through the
	// harness's view of the agent, handing the workers their contexts as
	// the harness needs.
	sinkHandle, err := forward.NewBackend(
		harness.NativeAgent(t, agent),
		cpconfig.WithDelivery(harness.NativeDelivery(t)),
	).Update(sinkName, forward.RuleSet{Compiled: sinkRules})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	require.NoError(t, agent.UpdateFunction(ffi.FunctionConfig{
		Name: configName,
		Chains: []ffi.FunctionChainConfig{{
			Weight: 1,
			Chain: ffi.ChainConfig{
				Name: configName + "_chain",
				Modules: []ffi.ChainModuleConfig{
					{Type: "nat64s", Name: configName},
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
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: configName, Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
}

// tcpSegment carries the TCP fields the scenarios vary.
type tcpSegment struct {
	SrcPort layers.TCPPort
	DstPort layers.TCPPort
	SYN     bool
	ACK     bool
	FIN     bool
	RST     bool
}

// frame6 builds an Ethernet frame from the client carrying an IPv6 packet
// with the TCP segment, its checksum computed over that IPv6 header.
func frame6(t *testing.T, src, dst string, segment tcpSegment) gopacket.Packet {
	t.Helper()

	ip := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolTCP,
		SrcIP:      net.ParseIP(src),
		DstIP:      net.ParseIP(dst),
	}
	tcp := tcpSegmentLayer(segment)
	tcp.SetNetworkLayerForChecksum(ip)

	return xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       clientHardware,
			DstMAC:       gatewayHardware,
			EthernetType: layers.EthernetTypeIPv6,
		},
		ip,
		tcp,
	)
}

// frame4 builds an Ethernet frame from the gateway carrying an IPv4 packet
// with the TCP segment, its checksum computed over that IPv4 header.
func frame4(t *testing.T, src, dst string, segment tcpSegment) gopacket.Packet {
	t.Helper()

	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolTCP,
		SrcIP:    net.ParseIP(src),
		DstIP:    net.ParseIP(dst),
	}
	tcp := tcpSegmentLayer(segment)
	tcp.SetNetworkLayerForChecksum(ip)

	return xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       gatewayHardware,
			DstMAC:       clientHardware,
			EthernetType: layers.EthernetTypeIPv4,
		},
		ip,
		tcp,
	)
}

// tcpSegmentLayer builds the segment's header.
func tcpSegmentLayer(segment tcpSegment) *layers.TCP {
	return &layers.TCP{
		SrcPort: segment.SrcPort,
		DstPort: segment.DstPort,
		SYN:     segment.SYN,
		ACK:     segment.ACK,
		FIN:     segment.FIN,
		RST:     segment.RST,
		Window:  0xffff,
	}
}

// udpDatagram carries the UDP fields the scenarios vary.
type udpDatagram struct {
	SrcPort layers.UDPPort
	DstPort layers.UDPPort
}

// frame6UDP builds an Ethernet frame from the client carrying an IPv6
// packet with the UDP datagram, its checksum computed over that IPv6
// header.
func frame6UDP(t *testing.T, src, dst string, datagram udpDatagram) gopacket.Packet {
	t.Helper()

	ip := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolUDP,
		SrcIP:      net.ParseIP(src),
		DstIP:      net.ParseIP(dst),
	}
	udp := &layers.UDP{
		SrcPort: datagram.SrcPort,
		DstPort: datagram.DstPort,
	}
	udp.SetNetworkLayerForChecksum(ip)

	return xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       clientHardware,
			DstMAC:       gatewayHardware,
			EthernetType: layers.EthernetTypeIPv6,
		},
		ip,
		udp,
	)
}

// echoRequest carries the ICMPv6 echo fields the scenarios vary.
type echoRequest struct {
	Identifier uint16
	Sequence   uint16
}

// frame6Echo builds an Ethernet frame from the client carrying an IPv6
// packet with the echo request, its checksum computed over that IPv6
// header.
func frame6Echo(t *testing.T, src, dst string, echo echoRequest) gopacket.Packet {
	t.Helper()

	ip := &layers.IPv6{
		Version:    6,
		HopLimit:   64,
		NextHeader: layers.IPProtocolICMPv6,
		SrcIP:      net.ParseIP(src),
		DstIP:      net.ParseIP(dst),
	}
	icmp := layers.ICMPv6{
		TypeCode: layers.CreateICMPv6TypeCode(layers.ICMPv6TypeEchoRequest, 0),
	}
	icmp.SetNetworkLayerForChecksum(ip)
	request := layers.ICMPv6Echo{
		Identifier: echo.Identifier,
		SeqNumber:  echo.Sequence,
	}

	return xpacket.LayersToPacket(
		t,
		&layers.Ethernet{
			SrcMAC:       clientHardware,
			DstMAC:       gatewayHardware,
			EthernetType: layers.EthernetTypeIPv6,
		},
		ip,
		&icmp,
		&request,
	)
}

// soleOutput asserts the round emitted exactly one packet and returns it
// parsed.
func soleOutput(t *testing.T, result *dataplaneut.Result) gopacket.Packet {
	t.Helper()

	require.Len(t, result.Output, 1)
	require.Empty(t, result.Drop)

	return xpacket.ParseEtherPacket(result.Output[0].RawData)
}

// Test_NAT64sService_UpdateConfig_PublishesTranslatingConfig verifies that
// a config published through the service translates a client's packet from
// its public address and routes the remote's reply back to the client: the
// session tables the config names are linked, and the public address
// reaches the dataplane as the address that was sent.
func Test_NAT64sService_UpdateConfig_PublishesTranslatingConfig(t *testing.T) {
	harness, agent, maps, service := setupNAT64sHarness(t)
	createSessionMap(t, maps, "sessions")

	_, err := service.UpdateConfig(t.Context(), &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)
	wireNAT64sPipeline(t, harness, agent, "t0")

	// The client's port lies below the default window, so the session's
	// port is a translated one.
	result, err := harness.HandlePackets(frame6(
		t,
		clientAddress,
		remoteAddress6,
		tcpSegment{SrcPort: 80, DstPort: 443, SYN: true},
	))
	require.NoError(t, err)
	translated := soleOutput(t, result)
	ipv4, ok := translated.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
	require.True(t, ok, "the client's packet must leave as IPv4")
	require.Equal(t, poolAddress, ipv4.SrcIP.String())
	require.Equal(t, remoteAddress4, ipv4.DstIP.String())
	outbound, ok := translated.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.True(t, ok, "the client's packet must keep its TCP segment")
	require.Equal(t, layers.TCPPort(443), outbound.DstPort)
	require.GreaterOrEqual(t, uint16(outbound.SrcPort), uint16(1024))

	result, err = harness.HandlePackets(frame4(
		t,
		remoteAddress4,
		poolAddress,
		tcpSegment{SrcPort: 443, DstPort: outbound.SrcPort, SYN: true, ACK: true},
	))
	require.NoError(t, err)
	returned := soleOutput(t, result)
	ipv6, ok := returned.Layer(layers.LayerTypeIPv6).(*layers.IPv6)
	require.True(t, ok, "the remote's reply must leave as IPv6")
	require.Equal(t, clientAddress, ipv6.DstIP.String())
	require.Equal(t, remoteAddress6, ipv6.SrcIP.String())
	inbound, ok := returned.Layer(layers.LayerTypeTCP).(*layers.TCP)
	require.True(t, ok, "the remote's reply must keep its TCP segment")
	require.Equal(t, layers.TCPPort(80), inbound.DstPort)
	require.Equal(t, layers.TCPPort(443), inbound.SrcPort)
}

// dumpStream is the server stream of one session dump, as the gateway
// drives it: the handler's one receive decodes the request it carries.
type dumpStream struct {
	nat64spb.NAT64SService_ShowSessionsServer

	ctx     context.Context
	request *nat64spb.ShowSessionsRequest
	pages   []*nat64spb.SessionsPage
}

func (m *dumpStream) Context() context.Context { return m.ctx }

func (m *dumpStream) RecvMsg(message any) error {
	request, ok := message.(*nat64spb.ShowSessionsRequest)
	if !ok {
		return fmt.Errorf("unexpected request type %T", message)
	}
	request.Name = m.request.GetName()
	request.PageSize = m.request.GetPageSize()
	return nil
}

func (m *dumpStream) Send(page *nat64spb.SessionsPage) error {
	m.pages = append(m.pages, page)
	return nil
}

// sessionBase is the instant the sessions of the dump scenarios open at;
// the dump reads them sessionLater after it.
const (
	sessionBase  = 1_000_000
	sessionLater = 5 * time.Second
)

// dumpHarness is a published config with its pipeline, whose sessions the
// scenarios create by packets, the dataplane's clock standing at
// sessionBase.
type dumpHarness struct {
	harness *dataplaneut.Harness
	service *nat64s.NAT64sService
}

// newDumpHarness publishes the config with every lifetime knob away from
// its default and from the others, so a session's lifetime names the knob
// it ages on.
func newDumpHarness(t *testing.T) dumpHarness {
	t.Helper()
	harness, agent, maps, service := setupNAT64sHarness(t)
	createSessionMap(t, maps, "sessions")

	config := sessionConfig("sessions")
	config.UdpTimeout = 400
	config.IcmpTimeout = 50
	config.TcpTransitoryTimeout = 300
	config.TcpEstablishedTimeout = 8000
	_, err := service.UpdateConfig(t.Context(), &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: config,
	})
	require.NoError(t, err)
	wireNAT64sPipeline(t, harness, agent, "t0")
	// The dataplane's clock stands still unless the scenario moves it.
	harness.SetCurrentTime(time.Unix(0, sessionBase))
	return dumpHarness{harness: harness, service: service}
}

// send runs one frame through the pipeline and returns its sole output.
func (m dumpHarness) send(t *testing.T, frame gopacket.Packet) gopacket.Packet {
	t.Helper()
	result, err := m.harness.HandlePackets(frame)
	require.NoError(t, err)
	return soleOutput(t, result)
}

// open sends the client's TCP segment from the given port to the remote.
func (m dumpHarness) open(t *testing.T, port layers.TCPPort, segment tcpSegment) gopacket.Packet {
	t.Helper()
	segment.SrcPort = port
	segment.DstPort = 443
	return m.send(t, frame6(t, clientAddress, remoteAddress6, segment))
}

// answer sends the remote's segment back to the session's external port.
func (m dumpHarness) answer(t *testing.T, external layers.TCPPort, segment tcpSegment) {
	t.Helper()
	segment.SrcPort = 443
	segment.DstPort = external
	m.send(t, frame4(t, remoteAddress4, poolAddress, segment))
}

// dump streams the config's sessions at the current clock, a page of the
// given size at a time.
func (m dumpHarness) dump(t *testing.T, pageSize uint32) *dumpStream {
	t.Helper()
	request := &nat64spb.ShowSessionsRequest{Name: "t0", PageSize: pageSize}
	stream := &dumpStream{ctx: t.Context(), request: request}
	require.NoError(t, m.service.ShowSessions(request, stream))
	return stream
}

// Test_NAT64sService_ShowSessions_DumpsTheSessionsOfThePipeline verifies
// that a dump reads the sessions the dataplane holds for a config, every
// field of them: the flows, the external identity, the latches and the
// lifetime each session ages on, which is the knob of its protocol and
// state among those the config named.
func Test_NAT64sService_ShowSessions_DumpsTheSessionsOfThePipeline(t *testing.T) {
	d := newDumpHarness(t)

	// A UDP datagram and an echo request, a TCP session only opened, one
	// opened and answered, and, on answered sessions, a client's FIN, a
	// FIN from both ends, and a reset from the remote.
	d.send(t, frame6UDP(t, clientAddress, remoteAddress6, udpDatagram{
		SrcPort: 80, DstPort: 53,
	}))
	d.send(t, frame6Echo(t, clientAddress, remoteAddress6, echoRequest{
		Identifier: 81, Sequence: 1,
	}))
	d.open(t, 82, tcpSegment{SYN: true})
	answered := d.open(t, 83, tcpSegment{SYN: true})
	d.answer(t, answered.Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort, tcpSegment{SYN: true, ACK: true})
	halfClosed := d.open(t, 84, tcpSegment{SYN: true})
	external := halfClosed.Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort
	d.answer(t, external, tcpSegment{SYN: true, ACK: true})
	d.open(t, 84, tcpSegment{FIN: true, ACK: true})
	closing := d.open(t, 85, tcpSegment{SYN: true})
	external = closing.Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort
	d.answer(t, external, tcpSegment{SYN: true, ACK: true})
	d.open(t, 85, tcpSegment{FIN: true, ACK: true})
	d.answer(t, external, tcpSegment{FIN: true, ACK: true})
	parked := d.open(t, 86, tcpSegment{SYN: true})
	external = parked.Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort
	d.answer(t, external, tcpSegment{SYN: true, ACK: true})
	d.answer(t, external, tcpSegment{RST: true})

	d.harness.AdvanceTime(sessionLater)
	stream := d.dump(t, 1024)

	// One page holds every session; the empty page that ends the stream
	// is not sent.
	require.Len(t, stream.pages, 1)
	page := stream.pages[0]
	require.Len(t, page.Sessions, 7)
	now := uint64(sessionBase) + uint64(sessionLater)
	require.Equal(t, now, page.Now)

	byPort := map[uint32]*nat64spb.Session{}
	for _, session := range page.Sessions {
		byPort[session.ClientPort] = session
	}
	require.Equal(t, []uint32{80, 81, 82, 83, 84, 85, 86}, sortedPorts(page), "every session must come back")

	established := func(session *nat64spb.Session) {
		t.Helper()
		require.Equal(t, uint32(6), session.Proto)
		require.Equal(t, clientAddress, netip.AddrFrom16([16]byte(session.ClientAddr.Addr)).String())
		require.Equal(t, remoteAddress6, netip.AddrFrom16([16]byte(session.RemoteAddr.Addr)).String())
		require.Equal(t, uint32(443), session.RemotePort)
		require.True(t, session.Established)
	}

	// A UDP session ages on the UDP knob.
	udp := byPort[80]
	require.Equal(t, uint32(17), udp.Proto)
	require.Equal(t, uint32(53), udp.RemotePort)
	require.False(t, udp.Established)
	require.False(t, udp.ClientClosed)
	require.False(t, udp.RemoteClosed)
	require.False(t, udp.ResetParked)
	require.Equal(t, uint64(400)*1000000000, udp.ExpiresAt-udp.UpdatedAt)

	// An echo session on the ICMP knob; its ports are the identifier.
	echo := byPort[81]
	require.Equal(t, uint32(1), echo.Proto)
	require.Equal(t, uint32(81), echo.RemotePort)
	require.Equal(t, uint64(50)*1000000000, echo.ExpiresAt-echo.UpdatedAt)

	// A session the remote has not answered on the transitory knob.
	opened := byPort[82]
	require.False(t, opened.Established)
	require.False(t, opened.ClientClosed)
	require.False(t, opened.RemoteClosed)
	require.False(t, opened.ResetParked)
	require.Equal(t, uint64(300)*1000000000, opened.ExpiresAt-opened.UpdatedAt)

	// An answered session on the established knob, with its external
	// identity and its times.
	session := byPort[83]
	established(session)
	require.False(t, session.ClientClosed)
	require.False(t, session.RemoteClosed)
	require.False(t, session.ResetParked)
	require.Equal(t, uint32(poolAddressWire), session.ExternalAddr.Addr)
	require.Equal(t, uint32(answered.Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort), session.ExternalPort)
	require.Equal(t, uint64(8000)*1000000000, session.ExpiresAt-session.UpdatedAt)
	require.Equal(t, uint64(sessionBase), session.CreatedAt)
	require.Equal(t, uint64(sessionBase), session.UpdatedAt)
	require.Equal(t, uint64(sessionLater), now-session.UpdatedAt)

	// A half-closed session keeps the established lifetime: its open
	// half may still carry data.
	half := byPort[84]
	established(half)
	require.True(t, half.ClientClosed)
	require.False(t, half.RemoteClosed)
	require.False(t, half.ResetParked)
	require.Equal(t, uint64(8000)*1000000000, half.ExpiresAt-half.UpdatedAt)

	// A session both ends closed, and one a reset parked, age on the
	// transitory lifetime.
	closed := byPort[85]
	require.True(t, closed.Established)
	require.True(t, closed.ClientClosed)
	require.True(t, closed.RemoteClosed)
	require.False(t, closed.ResetParked)
	require.Equal(t, uint64(300)*1000000000, closed.ExpiresAt-closed.UpdatedAt)

	reset := byPort[86]
	established(reset)
	require.False(t, reset.ClientClosed)
	require.False(t, reset.RemoteClosed)
	require.True(t, reset.ResetParked)
	require.Equal(t, uint64(300)*1000000000, reset.ExpiresAt-reset.UpdatedAt)
}

// Test_NAT64sService_ShowSessions_SkipsTheSessionExpiredByTheInstant
// verifies that a session whose lifetime ran out by the instant of the
// dump is not shown, while one that outlived that instant is.
func Test_NAT64sService_ShowSessions_SkipsTheSessionExpiredByTheInstant(t *testing.T) {
	d := newDumpHarness(t)
	d.open(t, 82, tcpSegment{SYN: true})
	answered := d.open(t, 83, tcpSegment{SYN: true})
	d.answer(
		t,
		answered.Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort,
		tcpSegment{SYN: true, ACK: true},
	)

	// Past the transitory lifetime of the session the remote has not
	// answered, well short of the established one.
	d.harness.AdvanceTime(600 * time.Second)
	stream := d.dump(t, 1024)

	require.Len(t, stream.pages, 1)
	require.Equal(
		t,
		[]uint32{83},
		sortedPorts(stream.pages[0]),
		"only the session still live at the instant of the dump must come back",
	)
}

// Test_NAT64sService_ShowSessions_ReadsALongPageInOneCall verifies that
// a page longer than one window of the read comes back whole: the
// sessions of a config are copied out window by window under one lock,
// and a page past a window's end crosses into the next.
func Test_NAT64sService_ShowSessions_ReadsALongPageInOneCall(t *testing.T) {
	d := newDumpHarness(t)

	// Seventy sessions, six more than a window of the read holds.
	for port := layers.TCPPort(80); port < 150; port++ {
		d.open(t, port, tcpSegment{SYN: true})
	}

	stream := d.dump(t, 1024)
	require.Len(t, stream.pages, 1)
	require.Len(t, stream.pages[0].Sessions, 70)
}

// growingStream is the server stream of a dump whose pages let the
// dataplane create one more session each, as a busy dataplane would while
// a dump is walked. After the first page the clock has not moved: the new
// session was created at the instant of the dump, in a slot beyond where
// the table ended then. After the second page the clock has moved on: that
// one was created after the instant.
type growingStream struct {
	*dumpStream
	t     *testing.T
	d     dumpHarness
	sends int
}

func (m *growingStream) Send(page *nat64spb.SessionsPage) error {
	m.sends++
	switch m.sends {
	case 1:
		m.d.open(m.t, 84, tcpSegment{SYN: true})
	case 2:
		m.d.harness.AdvanceTime(10 * time.Second)
		m.d.open(m.t, 85, tcpSegment{SYN: true})
	}
	return m.dumpStream.Send(page)
}

// Test_NAT64sService_ShowSessions_ShowsTheTableAsItStoodAtItsStart
// verifies that a dump walks the table as it stood at its first page: it
// ends where the table ended then, and shows no session created after the
// instant of that page, however the table grows while it is walked. A page
// at a time, the cursor carries the walk across the pages.
func Test_NAT64sService_ShowSessions_ShowsTheTableAsItStoodAtItsStart(t *testing.T) {
	d := newDumpHarness(t)
	for port := layers.TCPPort(80); port < 83; port++ {
		d.open(t, port, tcpSegment{SYN: true})
	}

	request := &nat64spb.ShowSessionsRequest{Name: "t0", PageSize: 1}
	stream := &growingStream{
		dumpStream: &dumpStream{ctx: t.Context(), request: request},
		t:          t,
		d:          d,
	}
	require.NoError(t, d.service.ShowSessions(request, stream))

	// Three sessions stood at the start: three pages of one, in the
	// table's order, and nothing of the two created meanwhile.
	require.Len(
		t,
		stream.pages,
		3,
		"the dump must end where the table ended at its first page: got pages %s",
		pagesPorts(stream.pages),
	)
	for idx, port := range []uint32{80, 81, 82} {
		require.Equal(
			t,
			[]uint32{port},
			sortedPorts(stream.pages[idx]),
			"page %d must hold session %d alone",
			idx,
			port,
		)
	}
}

// pagesPorts lists the client ports of each page of a dump, page by page.
func pagesPorts(pages []*nat64spb.SessionsPage) string {
	out := make([]string, 0, len(pages))
	for _, page := range pages {
		out = append(out, fmt.Sprint(sortedPorts(page)))
	}
	return strings.Join(out, " ")
}

// sortedPorts lists the client ports of a page's sessions, in order.
func sortedPorts(page *nat64spb.SessionsPage) []uint32 {
	ports := make([]uint32, 0, len(page.Sessions))
	for _, session := range page.Sessions {
		ports = append(ports, session.ClientPort)
	}
	slices.Sort(ports)
	return ports
}

// Test_NAT64sService_UpdateConfig_MissingMapIsRefused verifies that a
// config naming a session map nobody created is refused as a failed
// precondition naming the map, and publishes nothing: the module links
// maps, the map service creates them.
func Test_NAT64sService_UpdateConfig_MissingMapIsRefused(t *testing.T) {
	_, _, _, service := setupNAT64sHarness(t)
	ctx := t.Context()

	_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, "nat64state_map:sessions")

	list, err := service.ListConfigs(ctx, &nat64spb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Empty(t, list.GetConfigs(), "the refused config must publish nothing")
}

// Test_NAT64sService_UpdateConfig_RefusesTheMapOfAPublishedConfig verifies
// that a session map a published config links is refused for another one,
// whoever published the linking config.
//
// A control plane that starts over holds no record of the configs its
// predecessor published. The published configuration stands in for them:
// the refusal names the holder, and with that config deleted the map is
// free for the next one.
func Test_NAT64sService_UpdateConfig_RefusesTheMapOfAPublishedConfig(t *testing.T) {
	_, agent, maps, earlier := setupNAT64sHarness(t)
	ctx := t.Context()
	createSessionMap(t, maps, "sessions")
	_, err := earlier.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)

	// A second config of the same control plane is refused the same map.
	_, err = earlier.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t1",
		Config: sessionConfig("sessions"),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)

	// The restarted control plane: a service of its own over the same
	// dataplane, holding no record of the config.
	later := nat64s.NewNAT64sService(
		nat64s.NewBackend(agent, nat64s.NewMapRegistry(agent)),
	)
	_, err = later.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t1",
		Config: sessionConfig("sessions"),
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.ErrorContains(t, err, `"sessions" is linked by config "t0"`)

	_, err = earlier.DeleteConfig(ctx, &nat64spb.DeleteConfigRequest{
		Name: "t0",
	})
	require.NoError(t, err)

	_, err = later.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t1",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err, "a map nobody links anymore is free")
}

// Test_NAT64sService_DeleteConfig_LetsTheMapGo verifies that a config
// keeps its map for as long as it is published, the map service refusing
// to delete it meanwhile, and lets it go with its deletion.
func Test_NAT64sService_DeleteConfig_LetsTheMapGo(t *testing.T) {
	_, _, maps, service := setupNAT64sHarness(t)
	ctx := t.Context()
	createSessionMap(t, maps, "sessions")
	_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)

	_, err = maps.DeleteMap(ctx, &fwstatemappb.DeleteMapRequest{
		Name: "sessions",
	})
	require.Equal(
		t,
		codes.FailedPrecondition,
		status.Code(err),
		"a published config keeps its map where it is",
	)

	_, err = service.DeleteConfig(ctx, &nat64spb.DeleteConfigRequest{
		Name: "t0",
	})
	require.NoError(t, err)

	_, err = maps.DeleteMap(ctx, &fwstatemappb.DeleteMapRequest{
		Name: "sessions",
	})
	require.NoError(t, err)
}

// Test_SessionMap_AttachedLayerKeepsTheSessions verifies, through the map
// service's handlers, what an operator driving a live instance's map sees:
// the statistics of both tables, a layer attached to a live map, a session
// of the layer before still answering and moving to the attached one as it
// does, and a sweep reclaiming the layer before once its last deadline has
// passed.
func Test_SessionMap_AttachedLayerKeepsTheSessions(t *testing.T) {
	harness, agent, maps, service := setupNAT64sHarness(t)
	ctx := t.Context()
	createSessionMap(t, maps, "sessions")
	_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
		Name:   "t0",
		Config: sessionConfig("sessions"),
	})
	require.NoError(t, err)
	wireNAT64sPipeline(t, harness, agent, "t0")

	// open sends the client's SYN from a port and returns the external
	// port the session was given.
	open := func(port layers.TCPPort) layers.TCPPort {
		t.Helper()
		result, err := harness.HandlePackets(frame6(
			t,
			clientAddress,
			remoteAddress6,
			tcpSegment{SrcPort: port, DstPort: 443, SYN: true},
		))
		require.NoError(t, err)
		return soleOutput(t, result).Layer(layers.LayerTypeTCP).(*layers.TCP).SrcPort
	}
	// answer sends the remote's SYN-ACK to the session's external port and
	// returns what leaves for the client.
	answer := func(external layers.TCPPort) gopacket.Packet {
		t.Helper()
		result, err := harness.HandlePackets(frame4(
			t,
			remoteAddress4,
			poolAddress,
			tcpSegment{SrcPort: 443, DstPort: external, SYN: true, ACK: true},
		))
		require.NoError(t, err)
		return soleOutput(t, result)
	}

	first := open(80)
	returned := answer(first)
	require.Equal(t, clientAddress, returned.Layer(layers.LayerTypeIPv6).(*layers.IPv6).DstIP.String())

	// One session, one entry in each table.
	lan, wan := sessionMapStats(t, maps)
	require.Equal(t, uint64(1), lan.GetTotalElements())
	require.Equal(t, uint64(1), wan.GetTotalElements())
	require.Equal(t, uint32(1), lan.GetLayerCount())

	// An operator attaches a layer, which becomes the head of both tables.
	_, err = maps.InsertLayer(ctx, &fwstatemappb.InsertLayerRequest{
		Name:             "sessions",
		IndexSize:        1024,
		ExtraBucketCount: 64,
	})
	require.NoError(t, err)
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint32(2), lan.GetLayerCount())
	require.Equal(t, uint32(2), wan.GetLayerCount())
	require.Equal(t, uint64(0), lan.GetTotalElements(), "the attached layer is empty")

	// The session of the layer before keeps answering, and its refresh
	// moves it to the attached layer; a session opened afterwards lands
	// there directly.
	returned = answer(first)
	require.Equal(t, clientAddress, returned.Layer(layers.LayerTypeIPv6).(*layers.IPv6).DstIP.String())
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint64(1), lan.GetTotalElements())
	require.Equal(t, uint64(1), wan.GetTotalElements())
	second := open(81)
	answer(second)
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint64(2), lan.GetTotalElements())
	require.Equal(t, uint64(2), wan.GetTotalElements())

	// The layer before keeps its entry of the moved session until that
	// entry's deadline passes: a sweep reclaims nothing yet.
	maps.SweepStaleLayers(ctx)
	lan, _ = sessionMapStats(t, maps)
	require.Equal(t, uint32(2), lan.GetLayerCount())

	// Past the lifetime of every entry it held the layer has drained, and
	// the sweep reclaims it from both tables.
	now, ok := agent.DPConfig().CurrentTime()
	require.True(t, ok)
	harness.SetCurrentTime(time.Unix(0, int64(now)).Add(4 * time.Hour))
	maps.SweepStaleLayers(ctx)
	lan, wan = sessionMapStats(t, maps)
	require.Equal(t, uint32(1), lan.GetLayerCount())
	require.Equal(t, uint32(1), wan.GetLayerCount())
	require.Equal(t, uint32(0), lan.GetStaleLayerCount())
	require.Equal(t, uint32(0), wan.GetStaleLayerCount())
}

// Test_NAT64sService_UpdateConfig_OversizedArraysReportResourceExhausted
// verifies that a config whose pool or prefix list the agent's zone has no
// room for is refused as the resource running out, and publishes nothing.
func Test_NAT64sService_UpdateConfig_OversizedArraysReportResourceExhausted(t *testing.T) {
	_, _, _, service := setupNAT64sHarnessInZone(t, datasize.MB)
	ctx := t.Context()

	// The pool takes more than the zone holds: 300,000 entries, four
	// bytes each. The prefixes cannot: a config holds at most a few, and
	// more is refused as an invalid argument before anything is allocated.
	const entries = 300_000

	pool := make([]*commonpb.IPv4Address, 0, entries)
	for number := range entries {
		pool = append(pool, &commonpb.IPv4Address{
			Addr: uint32(0x0a000000) + uint32(number),
		})
	}
	for _, tc := range []struct {
		name    string
		config  *nat64spb.Config
		refused string
	}{
		{
			name:    "pool",
			config:  &nat64spb.Config{Prefixes: sessionConfig("s0").GetPrefixes(), Pool: pool, Map: "s0"},
			refused: "failed to allocate the pool",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.UpdateConfig(ctx, &nat64spb.UpdateConfigRequest{
				Name:   "t0",
				Config: tc.config,
			})
			require.Error(t, err)
			require.Equal(
				t,
				codes.ResourceExhausted,
				status.Code(err),
				"a config the zone has no room for must say so",
			)
			require.ErrorContains(
				t,
				err,
				tc.refused,
				"the list the zone could not hold must be the one named",
			)
		})
	}

	list, err := service.ListConfigs(ctx, &nat64spb.ListConfigsRequest{})
	require.NoError(t, err)
	require.Empty(t, list.GetConfigs(), "the refused configs must publish nothing")
}
