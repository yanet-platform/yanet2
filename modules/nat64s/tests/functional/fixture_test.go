package nat64s_test

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/modules/forward/tests/forwardtest"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// The endpoints of the scenarios: the client, the public address its flows
// translate to, and the remote.
//
// The prefix is a network-specific one: the remote is a documentation address,
// which only such a prefix may stand for (RFC 6052 3.1). The client lies
// outside it: a source under a configured prefix is a packet that loops.
const (
	clientAddress      = "2001:db8::1"
	otherClientAddress = "2001:db8::2"
	remoteAddress      = "192.0.2.34"
	otherRemoteAddress = "192.0.2.35"
	poolAddress        = "198.51.100.1"
	otherPoolAddress   = "198.51.100.2"
	nat64Prefix        = "2001:db8:64::/96"
	otherNat64Prefix   = "2001:db8:65::/96"
	wellKnownPrefix    = "64:ff9b::/96"

	sessionMapName = "sessions"
	configName     = "nat64s-0"

	// The slots of a table of the session map: as many sessions as it holds.
	sessionMapIndexSize = 1024

	// The device each side of the scenarios receives on.
	lanDevice = uint16(0)
	wanDevice = uint16(1)

	clientPort = uint16(50000)
	remotePort = uint16(443)
	echoID     = uint16(0x1234)
)

// startTime is the dataplane instant the scenarios open their sessions at.
var startTime = time.Unix(1_700_000_000, 0)

var (
	clientHardware  = net.HardwareAddr{0x00, 0x00, 0x00, 0x00, 0x00, 0x01}
	gatewayHardware = net.HardwareAddr{0x00, 0x11, 0x22, 0x33, 0x44, 0x55}
)

// fixture is the module wired end to end.
//
// It holds a session map, a configuration linked to it and a device per side,
// each running the module before a sink that forwards what survives to the
// device's output.
type fixture struct {
	harness  *nativetest.Dataplane
	owner    *agent.Agent
	sessions *fwstatemapshm.Map
}

// sessionConfig returns a whole configuration under the scenarios' prefix,
// translated to the pool address, with every limit left to its default.
func sessionConfig() nat64shm.Config {
	return nat64shm.Config{
		Prefixes: [][]byte{prefixNetwork(nat64Prefix)},
		Pool:     []netip.Addr{netip.MustParseAddr(poolAddress)},
		Map:      sessionMapName,
	}
}

// prefixNetwork returns the 12-byte network of a /96 prefix.
func prefixNetwork(prefix string) []byte {
	return slices.Clone(netip.MustParsePrefix(prefix).Addr().AsSlice()[:12])
}

// networkOrderAddress returns an IPv4 address as the word the shared
// memory holds: its bytes in network order.
func networkOrderAddress(address string) uint32 {
	octets := netip.MustParseAddr(address).As4()
	return binary.NativeEndian.Uint32(octets[:])
}

// synthesized returns the IPv4 address as it stands under the prefix.
func synthesized(prefix, address string) netip.Addr {
	embedded := netip.MustParsePrefix(prefix).Addr().As16()
	octets := netip.MustParseAddr(address).As4()
	copy(embedded[12:], octets[:])
	return netip.AddrFrom16(embedded)
}

// setupNAT64s wires the module of the configuration end to end and sets
// the dataplane clock to the start of the scenarios.
func setupNAT64s(t testing.TB, config nat64shm.Config) *fixture {
	t.Helper()
	return setupNAT64sPrepared(t, config, nil)
}

// setupNAT64sPrepared is setupNAT64s with a hook on the built configuration
// before anything publishes it.
func setupNAT64sPrepared(
	t testing.TB,
	config nat64shm.Config,
	prepare func(module *layout.CpModule),
) *fixture {
	t.Helper()

	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		DPMemory:    uint64(4 * datasize.MB),
		Workers:     1,
		Devices:     []string{"lan", "wan"},
		Modules:     []string{"nat64s", "forward"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"nat64state_map"},
	})
	owner := harness.AttachAgent(t, "nat64s-functional", uint64(16*datasize.MB))

	// The map is created small.
	//
	// The default sizing takes about 240 MiB, far beyond the agent's arena of
	// this fixture.
	sessions, err := fwstatemapshm.NewMap(owner, sessionMapName, fwstatemapshm.KindNAT64,
		fwstatemapshm.Config{IndexSize: sessionMapIndexSize, ExtraBucketCount: 64, WorkerCount: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sessions.Free() })
	require.NoError(t, cpconfig.UpdateObjects(harness.Instance(), []*layout.CpObject{sessions.Object()}, cpconfig.WithDelivery(harness.Deliver)))

	module, err := nat64shm.NewConfig(owner, configName, config)
	require.NoError(t, err)
	if prepare != nil {
		prepare(module)
	}
	m := &fixture{harness: harness, owner: owner, sessions: sessions}
	m.publish(t, module)

	for _, side := range []struct{ device, pipeline string }{{"lan", "lan-in"}, {"wan", "wan-in"}} {
		sink := "sink-" + side.device
		forwardtest.PublishSink(t, harness, owner, sink, forwardtest.IPRules(side.device))
		harness.WireInput(t, owner, side.device, side.pipeline, []cpconfig.ChainModuleConfig{
			{Type: "nat64s", Name: configName},
			{Type: "forward", Name: sink},
		})
	}
	require.NoError(t, harness.SetTime(startTime))
	return m
}

// publish retains the built configuration and publishes it in place of the
// one of its name the dataplane runs.
func (m *fixture) publish(t testing.TB, module *layout.CpModule) {
	t.Helper()
	m.harness.RetainConfig(func() error { return nat64shm.FreeConfig(module) })
	require.NoError(t, cpconfig.UpdateModules(m.harness.Instance(), []*layout.CpModule{module}, cpconfig.WithDelivery(m.harness.Deliver)))
}

// republish builds the configuration under the module's name and publishes
// it, as an update of the running one.
func (m *fixture) republish(t testing.TB, config nat64shm.Config) {
	t.Helper()
	module, err := nat64shm.NewConfig(m.owner, configName, config)
	require.NoError(t, err)
	m.publish(t, module)
}

// lanRound runs the frames in from the client's side and returns what the
// device put out and dropped.
func (m *fixture) lanRound(t testing.TB, frames ...[]byte) *nativetest.RoundResult {
	t.Helper()
	result, err := m.harness.Round(0, lanDevice, frames...)
	require.NoError(t, err)
	return result
}

// wanRound is lanRound from the remote's side.
func (m *fixture) wanRound(t testing.TB, frames ...[]byte) *nativetest.RoundResult {
	t.Helper()
	result, err := m.harness.Round(0, wanDevice, frames...)
	require.NoError(t, err)
	return result
}

// advanceTo moves the dataplane clock to the instant.
func (m *fixture) advanceTo(t testing.TB, instant time.Time) {
	t.Helper()
	require.NoError(t, m.harness.SetTime(instant))
}

// moduleCounter returns what the module counted under the counter's name,
// summed over its positions and their workers.
func (m *fixture) moduleCounter(t testing.TB, name string) uint64 {
	t.Helper()
	pinned, err := m.harness.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	total := uint64(0)
	for position := range pinned.ModulePositions("nat64s") {
		counters, err := pinned.ModuleCounters(position, []string{name})
		require.NoError(t, err)
		for _, counter := range counters {
			for _, values := range counter.Values {
				total += values[0]
			}
		}
	}
	return total
}

// counterNames are the module's counters, in the order of its slots.
var counterNames = []string{
	"nat64s_translated_v6_to_v4",
	"nat64s_translated_v4_to_v6",
	"nat64s_wan_state_miss",
	"nat64s_no_state_link",
	"nat64s_pool_empty",
	"nat64s_no_prefix",
	"nat64s_hairpin_loop",
	"nat64s_not_syn",
	"nat64s_insert_failed",
	"nat64s_fragmented",
	"nat64s_malformed",
	"nat64s_icmp_unsupported",
	"nat64s_non_global",
	"nat64s_session_gone",
	"nat64s_hairpinned",
	"nat64s_hairpin_missed",
}

// movedCounters returns the sum of the module's counters, over every slot and
// position.
//
// A packet the module drops before it translates anything moves that sum by
// one alone. A hairpin the wan side refuses moves three: the lan
// translation, the wan side's reason and the missed hairpin.
func (m *fixture) movedCounters(t testing.TB) uint64 {
	t.Helper()
	total := uint64(0)
	for _, name := range counterNames {
		total += m.moduleCounter(t, name)
	}
	return total
}

// serialize returns the wire bytes of the layers, with their lengths and
// checksums computed.
func serialize(t testing.TB, frame ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// ethernet returns the frame header of an IP family, from the client to the
// gateway.
func ethernet(family layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{SrcMAC: clientHardware, DstMAC: gatewayHardware, EthernetType: family}
}

// ipHeader returns the IP header of the family of the addresses, with its
// network view and Ethernet type.
func ipHeader(source, destination netip.Addr, protocol layers.IPProtocol) (gopacket.SerializableLayer, gopacket.NetworkLayer, layers.EthernetType) {
	if source.Is4() {
		header := &layers.IPv4{Version: 4, TTL: 64, Protocol: protocol, SrcIP: net.IP(source.AsSlice()), DstIP: net.IP(destination.AsSlice())}
		return header, header, layers.EthernetTypeIPv4
	}
	header := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: protocol, SrcIP: net.IP(source.AsSlice()), DstIP: net.IP(destination.AsSlice())}
	return header, header, layers.EthernetTypeIPv6
}

// checksummed returns the layers with every transport layer told the
// network layer its checksum is computed over.
func checksummed(t testing.TB, network gopacket.NetworkLayer, transport ...gopacket.SerializableLayer) []gopacket.SerializableLayer {
	for _, layer := range transport {
		if checker, ok := layer.(interface {
			SetNetworkLayerForChecksum(gopacket.NetworkLayer) error
		}); ok {
			require.NoError(t, checker.SetNetworkLayerForChecksum(network))
		}
	}
	return transport
}

// udpFrame returns a UDP datagram of the payload between the endpoints of
// one address family.
func udpFrame(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16, payload []byte) []byte {
	t.Helper()
	header, network, family := ipHeader(source, destination, layers.IPProtocolUDP)
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header},
		checksummed(t, network, &layers.UDP{SrcPort: layers.UDPPort(sourcePort), DstPort: layers.UDPPort(destinationPort)}, gopacket.Payload(payload))...)...)
}

// tcpFlags are the flags a scenario's segment carries.
type tcpFlags struct {
	syn, ack, fin, rst, psh bool
}

// tcpFrame returns a TCP segment of the flags between the endpoints of one
// address family.
func tcpFrame(t testing.TB, source, destination netip.Addr, sourcePort, destinationPort uint16, flags tcpFlags) []byte {
	t.Helper()
	header, network, family := ipHeader(source, destination, layers.IPProtocolTCP)
	segment := &layers.TCP{
		SrcPort: layers.TCPPort(sourcePort),
		DstPort: layers.TCPPort(destinationPort),
		Seq:     1,
		Ack:     1,
		SYN:     flags.syn,
		ACK:     flags.ack,
		FIN:     flags.fin,
		RST:     flags.rst,
		PSH:     flags.psh,
		Window:  0xffff,
	}
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, checksummed(t, network, segment)...)...)
}

// echoFrame returns an ICMP echo carrying a fixed two-byte payload between
// the endpoints of one address family: a reply, or a request.
func echoFrame(t testing.TB, source, destination netip.Addr, identifier uint16, reply bool) []byte {
	t.Helper()
	payload := gopacket.Payload{0xca, 0xfe}
	if source.Is4() {
		header, network, family := ipHeader(source, destination, layers.IPProtocolICMPv4)
		kind := uint8(layers.ICMPv4TypeEchoRequest)
		if reply {
			kind = uint8(layers.ICMPv4TypeEchoReply)
		}
		echo := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(kind, 0), Id: identifier, Seq: 7}
		return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, checksummed(t, network, echo, payload)...)...)
	}
	header, network, family := ipHeader(source, destination, layers.IPProtocolICMPv6)
	kind := uint8(layers.ICMPv6TypeEchoRequest)
	if reply {
		kind = uint8(layers.ICMPv6TypeEchoReply)
	}
	echo := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(kind, 0)}
	body := &layers.ICMPv6Echo{Identifier: identifier, SeqNumber: 7}
	return serialize(t, append([]gopacket.SerializableLayer{ethernet(family), header}, checksummed(t, network, echo, body, payload)...)...)
}

// oneOutput returns the one packet the round put out, and requires that it
// dropped nothing.
func oneOutput(t testing.TB, result *nativetest.RoundResult) gopacket.Packet {
	t.Helper()
	require.Empty(t, result.Drop, "the round dropped a frame")
	require.Len(t, result.Output, 1, "the round put out one frame")
	return xpacket.ParseEtherPacket(result.Output[0])
}

// allDropped requires that the round dropped every frame and put nothing
// out.
func allDropped(t testing.TB, result *nativetest.RoundResult, count int) {
	t.Helper()
	require.Len(t, result.Drop, count, "the round dropped every frame")
	require.Empty(t, result.Output, "the round put nothing out")
}

// endpoints returns the source and destination addresses and ports of a
// translated UDP or TCP packet.
func endpoints(t testing.TB, packet gopacket.Packet) (source, destination netip.Addr, sourcePort, destinationPort uint16) {
	t.Helper()
	switch network := packet.NetworkLayer().(type) {
	case *layers.IPv4:
		source, destination = netip.AddrFrom4([4]byte(network.SrcIP.To4())), netip.AddrFrom4([4]byte(network.DstIP.To4()))
	case *layers.IPv6:
		source, destination = netip.AddrFrom16([16]byte(network.SrcIP.To16())), netip.AddrFrom16([16]byte(network.DstIP.To16()))
	default:
		t.Fatalf("the packet carries no IP header: %T", packet.NetworkLayer())
	}
	switch transport := packet.TransportLayer().(type) {
	case *layers.UDP:
		return source, destination, uint16(transport.SrcPort), uint16(transport.DstPort)
	case *layers.TCP:
		return source, destination, uint16(transport.SrcPort), uint16(transport.DstPort)
	}
	t.Fatalf("the packet carries no UDP or TCP segment: %T", packet.TransportLayer())
	return netip.Addr{}, netip.Addr{}, 0, 0
}

// onesComplementSum returns the one's-complement sum of the bytes, folded.
func onesComplementSum(bytes []byte) uint16 {
	sum := uint32(0)
	for idx := 0; idx+1 < len(bytes); idx += 2 {
		sum += uint32(binary.BigEndian.Uint16(bytes[idx:]))
	}
	if len(bytes)%2 != 0 {
		sum += uint32(bytes[len(bytes)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return uint16(sum)
}

// requireValidChecksums verifies the header checksum of an IPv4 packet and
// the checksum of its UDP or TCP segment.
//
// An IPv6 packet has no header checksum; its segment's is verified together
// with the pseudo-header of its source and destination.
func requireValidChecksums(t testing.TB, packet gopacket.Packet) {
	t.Helper()
	segment := append(slices.Clone(packet.TransportLayer().LayerContents()), packet.TransportLayer().LayerPayload()...)
	var pseudo []byte
	switch network := packet.NetworkLayer().(type) {
	case *layers.IPv4:
		require.Equal(t, uint16(0xffff), onesComplementSum(network.LayerContents()), "the IPv4 header checksum")
		length := binary.BigEndian.AppendUint16(nil, uint16(len(segment)))
		pseudo = slices.Concat(network.SrcIP.To4(), network.DstIP.To4(), []byte{0, byte(network.Protocol)}, length)
	case *layers.IPv6:
		length := binary.BigEndian.AppendUint32(nil, uint32(len(segment)))
		pseudo = slices.Concat(network.SrcIP.To16(), network.DstIP.To16(), length, []byte{0, 0, 0, byte(network.NextHeader)})
	default:
		t.Fatalf("the packet carries no IP header: %T", packet.NetworkLayer())
	}
	offset := 0
	switch packet.TransportLayer().(type) {
	case *layers.UDP:
		offset = 6
	case *layers.TCP:
		offset = 16
	default:
		t.Fatalf("the packet carries no UDP or TCP segment: %T", packet.TransportLayer())
	}
	require.NotZero(t, binary.BigEndian.Uint16(segment[offset:]), "the segment carries a checksum")
	require.Equal(t, uint16(0xffff), onesComplementSum(slices.Concat(pseudo, segment)), "the transport checksum")
}

// requireValidICMPChecksum verifies the checksum of a packet's ICMP message.
//
// Over the message alone for ICMPv4, and over the message and the
// pseudo-header of its IPv6 packet for ICMPv6.
func requireValidICMPChecksum(t testing.TB, packet gopacket.Packet) {
	t.Helper()
	var message, pseudo []byte
	if v4 := packet.Layer(layers.LayerTypeICMPv4); v4 != nil {
		message = slices.Concat(v4.LayerContents(), v4.LayerPayload())
	} else {
		v6 := packet.Layer(layers.LayerTypeICMPv6)
		require.NotNil(t, v6, "the packet carries an ICMP message")
		header := packet.NetworkLayer().(*layers.IPv6)
		message = slices.Concat(v6.LayerContents(), v6.LayerPayload())
		length := binary.BigEndian.AppendUint32(nil, uint32(len(message)))
		pseudo = slices.Concat(header.SrcIP.To16(), header.DstIP.To16(), length, []byte{0, 0, 0, byte(layers.IPProtocolICMPv6)})
	}
	require.NotZero(t, binary.BigEndian.Uint16(message[2:4]), "the message carries a checksum")
	require.Equal(t, uint16(0xffff), onesComplementSum(slices.Concat(pseudo, message)), "the ICMP checksum")
}

// session is one entry of a session table as the dataplane left it.
type session struct {
	createdAt, updatedAt time.Time
	// lastTTL is the time left to the entry's deadline at its last packet.
	lastTTL     time.Duration
	reopening   bool
	foundOver   bool
	firstFin    bool
	established bool
	lanClosed   bool
	wanClosed   bool
	reset       bool
	lanFlags    uint8
	wanFlags    uint8
	// pad1 and spare are the bytes and bits no field holds; every refresh
	// writes them zero.
	pad1, spare   uint16
	ip4           netip.Addr
	port, cliPort uint16
	src6          netip.Addr
	prefix        netip.Prefix
}

// deadline returns the instant the entry expires at.
func (m *session) deadline() time.Time {
	return m.updatedAt.Add(m.lastTTL)
}

// decodeSession returns the entry as the dataplane wrote it, its instants
// read from the nanoseconds the record stores them as.
func decodeSession(value *layout.Nat64stateValue) *session {
	word := binary.LittleEndian.Uint64(value.Bits16[:])
	var address [4]byte
	binary.NativeEndian.PutUint32(address[:], value.Ip4)
	var network [16]byte
	copy(network[:], value.Prefix[:])
	return &session{
		createdAt:   time.Unix(0, int64(value.CreatedAt)),
		updatedAt:   time.Unix(0, int64(value.UpdatedAt)),
		lastTTL:     time.Duration(word & ((1 << 48) - 1)),
		reopening:   word&(1<<48) != 0,
		foundOver:   word&(1<<49) != 0,
		firstFin:    word&(1<<50) != 0,
		established: word&(1<<51) != 0,
		lanClosed:   word&(1<<52) != 0,
		wanClosed:   word&(1<<53) != 0,
		reset:       word&(1<<54) != 0,
		lanFlags:    value.LanFlags,
		wanFlags:    value.WanFlags,
		pad1:        value.Pad1,
		spare:       uint16(word >> 55),
		ip4:         netip.AddrFrom4(address),
		port:        value.Port,
		cliPort:     value.CliPort,
		src6:        netip.AddrFrom16(value.Src6),
		prefix:      netip.PrefixFrom(netip.AddrFrom16(network), 96),
	}
}

// lanValue returns the lan entry of the flow as stored, the one the newest
// layer holds, or nil when no layer holds it.
func lanValue(table *layout.Fwtable, key layout.Nat64stateLanKey) *layout.Nat64stateValue {
	for layer := table.Head.Get(); layer != nil; layer = layer.Next.Get() {
		for idx := range atomic.LoadUint32(&layer.KeyCursor) {
			stored := (*layout.Nat64stateLanKey)(statemap.Key(layer, idx))
			if *stored == key {
				return (*layout.Nat64stateValue)(statemap.Value(layer, idx))
			}
		}
	}
	return nil
}

// lanSession returns the lan entry of the flow, the one the newest layer
// holds, or nil when no layer holds it.
func lanSession(t testing.TB, table *layout.Fwtable, key layout.Nat64stateLanKey) *session {
	t.Helper()
	value := lanValue(table, key)
	if value == nil {
		return nil
	}
	return decodeSession(value)
}

// forgetLanClosed clears from the lan entry of the scenarios' TCP flow the
// mark of the client's closed half.
//
// It leaves the wan entry alone with that half, as a client's FIN whose lan
// write found no room does, but on its usual lifetime: the module retires
// such a wan entry to a second, which changes nothing for a remote's
// segment that follows within it. No packet sequence builds the state
// here: the one layer of the fixture never refuses the lan write of a
// standing entry, and a client's FIN without one is dropped as opening
// none before the first write.
func forgetLanClosed(t testing.TB, nat64s *fixture) {
	t.Helper()
	key := lanKeyOf(netip.MustParseAddr(clientAddress), clientPort, synthesized(nat64Prefix, remoteAddress), remotePort, protocolTCP)
	value := lanValue(nat64s.sessions.Tables()[0], key)
	require.NotNil(t, value, "the lan entry")
	const lanClosed = 1 << 52
	word := binary.LittleEndian.Uint64(value.Bits16[:])
	binary.LittleEndian.PutUint64(value.Bits16[:], word&^lanClosed)
}

// wanValue is lanValue for the wan entry of a translated flow.
func wanValue(table *layout.Fwtable, key layout.Nat64stateWanKey) *layout.Nat64stateValue {
	for layer := table.Head.Get(); layer != nil; layer = layer.Next.Get() {
		for idx := range atomic.LoadUint32(&layer.KeyCursor) {
			stored := (*layout.Nat64stateWanKey)(statemap.Key(layer, idx))
			if *stored == key {
				return (*layout.Nat64stateValue)(statemap.Value(layer, idx))
			}
		}
	}
	return nil
}

// wanSession is lanSession for the wan entry of a translated flow.
func wanSession(t testing.TB, table *layout.Fwtable, key layout.Nat64stateWanKey) *session {
	t.Helper()
	value := wanValue(table, key)
	if value == nil {
		return nil
	}
	return decodeSession(value)
}

// entries counts the entries written in the table's layers.
func entries(table *layout.Fwtable) int {
	count := 0
	for layer := table.Head.Get(); layer != nil; layer = layer.Next.Get() {
		count += int(atomic.LoadUint32(&layer.KeyCursor))
	}
	return count
}

// lanKeyOf returns the key of a client's flow as the lan table holds it.
func lanKeyOf(source netip.Addr, sourcePort uint16, destination netip.Addr, destinationPort uint16, protocol uint16) layout.Nat64stateLanKey {
	return layout.Nat64stateLanKey{
		Hdr:     layout.FwStateKeyHdr{Proto: protocol, SrcPort: sourcePort, DstPort: destinationPort},
		SrcAddr: [16]byte(source.As16()),
		DstAddr: [16]byte(destination.As16()),
	}
}

// wanKeyOf returns the key of its translated flow, from the pool address on
// the external port, as the wan table holds it.
func wanKeyOf(externalPort uint16, remote netip.Addr, remotePort uint16, protocol uint16) layout.Nat64stateWanKey {
	return layout.Nat64stateWanKey{
		Hdr:        layout.FwStateKeyHdr{Proto: protocol, SrcPort: externalPort, DstPort: remotePort},
		LocalAddr:  networkOrderAddress(poolAddress),
		RemoteAddr: networkOrderAddress(remote.String()),
	}
}

// clientSession returns the lan entry of the scenarios' client flow, or
// nil without one.
func (m *fixture) clientSession(t testing.TB, protocol uint16, destinationPort uint16) *session {
	t.Helper()
	client := netip.MustParseAddr(clientAddress)
	return lanSession(t, m.sessions.Tables()[0], lanKeyOf(client, clientPort, synthesized(nat64Prefix, remoteAddress), destinationPort, protocol))
}

// remoteSession returns the wan entry of the client flow translated to the
// external port, or nil without one.
func (m *fixture) remoteSession(t testing.TB, externalPort uint16, protocol uint16, destinationPort uint16) *session {
	t.Helper()
	return wanSession(t, m.sessions.Tables()[1], wanKeyOf(externalPort, netip.MustParseAddr(remoteAddress), destinationPort, protocol))
}

// echoSession returns the entry of the client's echo: the lan entry under the
// identifier the client chose.
//
// For the external entry it is the wan entry, under the identifier the echo
// left with.
func (m *fixture) echoSession(t testing.TB, external bool, identifier uint16) *session {
	t.Helper()
	tables := m.sessions.Tables()
	if external {
		return wanSession(t, tables[1], wanKeyOf(identifier, netip.MustParseAddr(remoteAddress), identifier, protocolICMP))
	}
	return lanSession(t, tables[0], lanKeyOf(netip.MustParseAddr(clientAddress), identifier, synthesized(nat64Prefix, remoteAddress), identifier, protocolICMP))
}

// tupleHash returns the module's hash of a client's transport identity.
//
// It is replicated for the scenarios to predict the external address and the
// external port a flow starts from.
func tupleHash(source netip.Addr, sourcePort uint16, protocol uint16) uint64 {
	tuple := make([]byte, 0, 20)
	tuple = binary.LittleEndian.AppendUint16(tuple, protocol)
	tuple = binary.LittleEndian.AppendUint16(tuple, sourcePort)
	address := source.As16()
	tuple = append(tuple, address[:]...)
	hash := uint64(0xcbf29ce484222325)
	for _, octet := range tuple {
		hash = (hash ^ uint64(octet)) * 0x100000001b3
	}
	return hash
}

// derivedPoolAddress returns the pool address a client endpoint's flows
// translate from, the one the module's hash of its tuple picks.
func derivedPoolAddress(source netip.Addr, sourcePort uint16, protocol uint16, pool []netip.Addr) netip.Addr {
	return pool[tupleHash(source, sourcePort, protocol)%uint64(len(pool))]
}

// derivedPort returns the external port a client endpoint's flow of the
// protocol starts from in the window when its source port lies outside it.
//
// It is the one the module's hash of its tuple picks among the ports of the
// source port's parity.
func derivedPort(source netip.Addr, sourcePort uint16, protocol uint16, windowLo, windowHi uint32) uint16 {
	first := windowLo + ((uint32(sourcePort) ^ windowLo) & 1)
	if first >= windowHi {
		first = windowLo
	}
	count := (windowHi - first + 1) / 2
	return uint16(first + 2*uint32(tupleHash(source, sourcePort, protocol)%uint64(count)))
}
