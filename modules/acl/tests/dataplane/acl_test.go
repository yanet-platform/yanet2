// Package acl_test drives the acl dataplane handler through the shared
// dataplane harness.
//
// The handler works through its input batch by batch and resolves the rule
// of every packet in place: the classes of the device of the context
// resolve once per context, the addresses are read straight out of the
// packets, and the rule of a packet is the first match across the rules
// without networks, the family rules and the rules of its protocol path.
// The scenarios pin that each rule is charged with exactly its own packets
// and bytes whatever their order in a batch, on every protocol path of both
// address families; that a front of any size around the handler batch keeps
// its order and its totals; that an ICMP type is checked for the ICMP
// protocol of the address family of the packet alone; that the first
// matching rule wins across the three kinds of rules; that the rules scoped
// to a device resolve per port; that a later fragment takes the fragment
// rules; the actions of a matched rule; that an update of the rules takes
// effect on the next round; and that a frame of no address family follows
// the rules without networks alone.
package acl_test

import (
	"net"
	"slices"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// The module positions of the harness: main runs alone on the input chain
// of port0, side alone on the input chain of port1.
var (
	mainPath = zone.ModulePosition{
		Device: "port0", Pipeline: "in0", Function: "func0", Chain: "chain0",
		ModuleType: "acl", ModuleName: "main",
	}
	sidePath = zone.ModulePosition{
		Device: "port1", Pipeline: "in1", Function: "func1", Chain: "chain1",
		ModuleType: "acl", ModuleName: "side",
	}
)

// newAclHarness builds a two-port round whose input chain on port0 is the
// acl module main and on port1 the acl module side, both running the given
// rules; a forward module after each of them sends every packet that leaves
// the acl module out of its port. A packet an acl module denies, or no rule
// of it matches, never leaves the module. Worker 0 owns port0 and worker 1
// port1. The modules link no state map, so a rule checking state finds none.
func newAclHarness(
	t *testing.T,
	rules ...aclshm.ACLRule,
) (*nativetest.Dataplane, acl.Backend) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(64 * datasize.MB), DPMemory: uint64(4 * datasize.MB),
		Workers: 2,
		Devices: []string{"port0", "port1"},
		Modules: []string{"acl", "forward"},
		Assignments: []helperproto.Assignment{
			{DeviceID: 0, QueueID: 0}, {DeviceID: 1, QueueID: 0},
		},
	})
	owner := harness.AttachAgent(t, "acl-test", uint64(32*datasize.MB))
	backend := acl.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	forwardBackend := forward.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))

	require.NoError(t, updateAclRules(t, harness, backend, "side", rules))
	require.NoError(t, updateAclRules(t, harness, backend, "main", rules))
	// The forward module after an acl module sends what it leaves out
	// of the port the two run on.
	require.NoError(t, updateForwardRules(t, harness, forwardBackend, "after", "port0"))
	require.NoError(t, updateForwardRules(t, harness, forwardBackend, "sideOut", "port1"))

	port0Chain := cpconfig.ChainConfig{
		Name: "chain0",
		Modules: []cpconfig.ChainModuleConfig{
			{Type: "acl", Name: "main"},
			{Type: "forward", Name: "after"},
		},
	}
	require.NoError(t, harness.UpdateFunction(cpconfig.FunctionConfig{
		Name:   "func0",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: port0Chain}},
	}))
	port1Chain := cpconfig.ChainConfig{
		Name: "chain1",
		Modules: []cpconfig.ChainModuleConfig{
			{Type: "acl", Name: "side"},
			{Type: "forward", Name: "sideOut"},
		},
	}
	require.NoError(t, harness.UpdateFunction(cpconfig.FunctionConfig{
		Name:   "func1",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: port1Chain}},
	}))
	require.NoError(t, harness.UpdatePipeline(
		cpconfig.PipelineConfig{Name: "in0", Functions: []string{"func0"}},
	))
	require.NoError(t, harness.UpdatePipeline(
		cpconfig.PipelineConfig{Name: "in1", Functions: []string{"func1"}},
	))
	require.NoError(t, harness.UpdatePipeline(cpconfig.PipelineConfig{Name: "out"}))

	port := func(name, input string) cpconfig.DeviceConfig {
		return cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
		}
	}
	harness.UpdatePlainDevices(t, owner, port("port0", "in0"), port("port1", "in1"))
	return harness, backend
}

// updateForwardRules publishes one rule under the forward module of the
// given name: every packet to the target in the out mode.
func updateForwardRules(
	t *testing.T,
	harness *nativetest.Dataplane,
	backend forward.Backend,
	name, target string,
) error {
	t.Helper()
	handle, err := backend.Update(name, forward.RuleSet{
		Compiled: []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: target, Mode: forwardshm.ModeOut}},
	})
	if err != nil {
		return err
	}
	harness.RetainConfig(handle.Free)
	return nil
}

// updateAclRules publishes the rules under the acl module of the given
// name, replacing its previous rules.
func updateAclRules(
	t *testing.T,
	harness *nativetest.Dataplane,
	backend acl.Backend,
	name string,
	rules []aclshm.ACLRule,
) error {
	t.Helper()
	handle, err := backend.NewModule(name, rules, "", "")
	if err != nil {
		return err
	}
	harness.RetainConfig(handle.Free)
	return backend.UpdateModule(handle)
}

// segmentedRound runs the segments of the packets on worker 0, received on
// port0, and returns what the round put out and dropped.
func segmentedRound(
	t *testing.T,
	harness *nativetest.Dataplane,
	segments ...[][]byte,
) *nativetest.RoundResult {
	t.Helper()
	return segmentedRoundOn(t, harness, 0, 0, segments...)
}

// segmentedRoundOn runs the segments of the packets on the worker, received
// on the device, and returns what the round put out and dropped.
func segmentedRoundOn(
	t *testing.T,
	harness *nativetest.Dataplane,
	worker int,
	device uint16,
	segments ...[][]byte,
) *nativetest.RoundResult {
	t.Helper()
	result, err := harness.SegmentedRound(worker, device, segments...)
	require.NoError(t, err)
	require.Zero(t, result.OutstandingMbufs, "the round releases every mbuf it took")
	return result
}

// moduleCounter returns the value of the named module counter of one
// module position on one worker.
func moduleCounter(
	t *testing.T,
	harness *nativetest.Dataplane,
	path zone.ModulePosition,
	worker int,
	name string,
) uint64 {
	t.Helper()
	counters := harness.ModuleCounters(t, path, []string{name})
	for _, counter := range counters {
		if counter.Name != name {
			continue
		}
		require.Len(t, counter.Values, 2, "the counter has a slot per worker")
		require.Len(t, counter.Values[worker], 1, "the counter holds one value")
		return counter.Values[worker][0]
	}
	require.FailNow(t, "counter not found", "%q", name)
	return 0
}

// requireModuleCounters asserts that every named module counter of the
// position holds the expected value on the worker.
func requireModuleCounters(
	t *testing.T,
	harness *nativetest.Dataplane,
	path zone.ModulePosition,
	worker int,
	want map[string]uint64,
) {
	t.Helper()
	for name, expected := range want {
		require.Equal(
			t, expected, moduleCounter(t, harness, path, worker, name),
			"counter %q on worker %d", name, worker,
		)
	}
}

// requireRuleCounters asserts that every named rule counter of the position
// holds, on the worker, the expected packets and bytes.
func requireRuleCounters(
	t *testing.T,
	harness *nativetest.Dataplane,
	path zone.ModulePosition,
	worker int,
	want map[string][2]uint64,
) {
	t.Helper()
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	byName := map[string]zone.Counter{}
	for _, counter := range harness.RuleCounters(t, path, names) {
		byName[counter.Name] = counter
	}
	for name, expected := range want {
		counter, found := byName[name]
		require.True(t, found, "rule counter %q of the module", name)
		require.Len(t, counter.Values, 2, "the counter has a slot per worker")
		require.GreaterOrEqual(t, len(counter.Values[worker]), 2, "a counter holds packets and bytes")
		require.Equal(t, expected[0], counter.Values[worker][0], "counter %q on worker %d: packets", name, worker)
		require.Equal(t, expected[1], counter.Values[worker][1], "counter %q on worker %d: bytes", name, worker)
	}
}

// requireOutput asserts that the packets leaving the module are exactly
// the expected ones, in their order.
func requireOutput(t *testing.T, want, got [][]byte) {
	t.Helper()
	require.Len(t, got, len(want), "the packets leaving the module")
	for idx := range want {
		require.Equal(t, want[idx], got[idx], "the packet leaving at %d", idx)
	}
}

// charged returns the packets and bytes the frames charge to a rule.
func charged(frames ...[]byte) [2]uint64 {
	var packets, bytes uint64
	for _, frame := range frames {
		packets++
		bytes += uint64(len(frame))
	}
	return [2]uint64{packets, bytes}
}

// singleSegments keeps each frame whole in its own segment.
func singleSegments(frames [][]byte) [][][]byte {
	segments := make([][][]byte, len(frames))
	for idx, frame := range frames {
		segments[idx] = [][]byte{frame}
	}
	return segments
}

// ethernet returns the Ethernet header of a frame carrying the type.
func ethernet(etherType layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: etherType,
	}
}

// ipv4 returns the IPv4 header of a datagram between the addresses.
func ipv4(src, dst string, protocol layers.IPProtocol) *layers.IPv4 {
	return &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: protocol,
		SrcIP:    net.ParseIP(src).To4(),
		DstIP:    net.ParseIP(dst).To4(),
	}
}

// ipv6 returns the IPv6 header of a datagram between the addresses.
func ipv6(src, dst string, nextHeader layers.IPProtocol) *layers.IPv6 {
	return &layers.IPv6{
		Version:    6,
		NextHeader: nextHeader,
		HopLimit:   64,
		SrcIP:      net.ParseIP(src).To16(),
		DstIP:      net.ParseIP(dst).To16(),
	}
}

// payload returns pad zero bytes as the payload of a packet.
func payload(pad int) gopacket.Payload {
	return gopacket.Payload(make([]byte, pad))
}

// tcpFlags are the bits of the flags byte of a TCP segment.
type tcpFlags uint8

const (
	tcpFIN tcpFlags = 0x01
	tcpSYN tcpFlags = 0x02
	tcpRST tcpFlags = 0x04
	tcpPSH tcpFlags = 0x08
	tcpACK tcpFlags = 0x10
	tcpURG tcpFlags = 0x20
	tcpECE tcpFlags = 0x40
	tcpCWR tcpFlags = 0x80
)

// tcpHeader returns the header of a TCP segment between the ports, with the
// flags byte.
func tcpHeader(sport, dport uint16, flags tcpFlags) *layers.TCP {
	return &layers.TCP{
		SrcPort: layers.TCPPort(sport),
		DstPort: layers.TCPPort(dport),
		FIN:     flags&tcpFIN != 0,
		SYN:     flags&tcpSYN != 0,
		RST:     flags&tcpRST != 0,
		PSH:     flags&tcpPSH != 0,
		ACK:     flags&tcpACK != 0,
		URG:     flags&tcpURG != 0,
		ECE:     flags&tcpECE != 0,
		CWR:     flags&tcpCWR != 0,
	}
}

// tcpSegment returns a TCP segment of the IP version between the
// addresses, with the flags byte and pad bytes of payload.
func tcpSegment(
	t *testing.T,
	version int,
	src, dst string,
	sport, dport uint16,
	flags tcpFlags,
	pad int,
) []byte {
	t.Helper()
	tcp := tcpHeader(sport, dport, flags)
	if version == 6 {
		ip := ipv6(src, dst, layers.IPProtocolTCP)
		require.NoError(t, tcp.SetNetworkLayerForChecksum(ip))
		return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv6), ip, tcp, payload(pad)).Data()
	}
	ip := ipv4(src, dst, layers.IPProtocolTCP)
	require.NoError(t, tcp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv4), ip, tcp, payload(pad)).Data()
}

// udp4 returns a UDP datagram over IPv4 between the addresses, padded
// with pad bytes.
func udp4(t *testing.T, src, dst string, sport, dport uint16, pad int) []byte {
	t.Helper()
	ip := ipv4(src, dst, layers.IPProtocolUDP)
	udp := &layers.UDP{SrcPort: layers.UDPPort(sport), DstPort: layers.UDPPort(dport)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv4), ip, udp, payload(pad)).Data()
}

// udp6 returns a UDP datagram over IPv6 between the addresses, padded
// with pad bytes.
func udp6(t *testing.T, src, dst string, sport, dport uint16, pad int) []byte {
	t.Helper()
	ip := ipv6(src, dst, layers.IPProtocolUDP)
	udp := &layers.UDP{SrcPort: layers.UDPPort(sport), DstPort: layers.UDPPort(dport)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv6), ip, udp, payload(pad)).Data()
}

// icmp returns an ICMP message of the type and code over the IP version
// between the addresses, carried by the given protocol and padded with pad
// bytes. The protocol is the one of the version, or the one of the other
// version where a test keeps the type of a packet from being checked.
func icmp(
	t *testing.T,
	version int,
	src, dst string,
	protocol layers.IPProtocol,
	kind, code uint8,
	pad int,
) []byte {
	t.Helper()
	if version == 6 {
		ip := ipv6(src, dst, protocol)
		message := &layers.ICMPv6{TypeCode: layers.CreateICMPv6TypeCode(kind, code)}
		require.NoError(t, message.SetNetworkLayerForChecksum(ip))
		return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv6), ip, message, payload(pad)).Data()
	}
	ip := ipv4(src, dst, protocol)
	message := &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(kind, code)}
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv4), ip, message, payload(pad)).Data()
}

// greProtocolType is the protocol type of the GRE header of a test packet.
//
// It names a protocol the packet decoder of the tests leaves alone, so the
// payload of the packet decodes as a payload instead of failing on it.
const greProtocolType = 0x88b7

// gre returns a GRE packet of the IP version: its four byte header with
// no options, then pad bytes. A GRE packet is a packet whose transport
// byte no path of the module reads.
func gre(t *testing.T, version int, src, dst string, pad int) []byte {
	t.Helper()
	etherType := layers.EthernetTypeIPv4
	data := append([]byte{0x00, 0x00, greProtocolType >> 8, greProtocolType & 0xff}, make([]byte, pad)...)
	if version == 6 {
		etherType = layers.EthernetTypeIPv6
	}
	var ip gopacket.SerializableLayer = ipv4(src, dst, layers.IPProtocolGRE)
	if version == 6 {
		ip = ipv6(src, dst, layers.IPProtocolGRE)
	}
	return xpacket.LayersToPacket(t, ethernet(etherType), ip, gopacket.Payload(data)).Data()
}

// fragment4 returns an IPv4 datagram between the addresses as a fragment
// with the given offset in eight byte units, followed by another fragment
// or not, carrying pad bytes.
func fragment4(t *testing.T, src, dst string, offset uint16, more bool, pad int) []byte {
	t.Helper()
	ip := ipv4(src, dst, layers.IPProtocolUDP)
	ip.FragOffset = offset
	if more {
		ip.Flags |= layers.IPv4MoreFragments
	}
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv4), ip, payload(pad)).Data()
}

// fragment6 returns an IPv6 datagram between the addresses as a fragment
// with the given offset in eight byte units, followed by another fragment
// or not, carrying pad bytes.
func fragment6(t *testing.T, src, dst string, offset uint16, more bool, pad int) []byte {
	t.Helper()
	ip := ipv6(src, dst, layers.IPProtocolIPv6Fragment)
	fragment := &layers.IPv6Fragment{
		NextHeader:     layers.IPProtocolNoNextHeader,
		FragmentOffset: offset,
		MoreFragments:  more,
		Identification: 1,
	}
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv6), ip, fragment, payload(pad)).Data()
}

// arp returns an ARP request: a frame no address family classifies.
func arp(t *testing.T) []byte {
	t.Helper()
	request := &layers.ARP{
		AddrType:          layers.LinkTypeEthernet,
		Protocol:          layers.EthernetTypeIPv4,
		HwAddressSize:     6,
		ProtAddressSize:   4,
		Operation:         layers.ARPRequest,
		SourceHwAddress:   []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		SourceProtAddress: []byte{192, 0, 2, 1},
		DstHwAddress:      []byte{0, 0, 0, 0, 0, 0},
		DstProtAddress:    []byte{192, 0, 2, 2},
	}
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeARP), request).Data()
}

// acting returns a rule counted under name, applying its actions in
// order.
func acting(name string, kinds ...uint32) aclshm.ACLRule {
	actions := make([]aclshm.ACLAction, 0, len(kinds))
	for _, kind := range kinds {
		actions = append(actions, aclshm.ACLAction{Kind: kind})
	}
	return aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: actions, Counter: name}
}

// allow returns a rule counting and then allowing every packet it
// matches, under name.
func allow(name string) aclshm.ACLRule {
	return acting(name, aclshm.ActionCount, aclshm.ActionAllow)
}

// deny returns a rule counting and then denying every packet it matches,
// under name.
func deny(name string) aclshm.ACLRule {
	return acting(name, aclshm.ActionCount, aclshm.ActionDeny)
}

/*
 * A rule of an address family names both of its address sides: the other
 * side of a rule matching one network, and both sides of a rule matching
 * any address, take the unspecified network of the family. The protocol
 * and the port conditions absent from a rule are the explicit whole
 * domains: an empty condition set matches nothing.
 */
var (
	anySource4 = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	anySource6 = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	anyProtos  = filter.ProtoRanges{{From: 0, To: 255}}
	anyPorts   = filter.PortRanges{{From: 0, To: 65535}}
)

// anyTransport matches all IP protocols unless a number was selected.
func anyTransport(item *aclshm.ACLRule) {
	item.Kind = aclshm.RuleKindL3
	if len(item.ProtoRanges) == 0 {
		item.ProtoRanges = anyProtos
	}
}

// requireHeader narrows a rule to the given transport header.
func requireHeader(item *aclshm.ACLRule, header aclshm.Transport) {
	item.Kind = aclshm.RuleKindL4
	item.ProtoRanges = nil
	item.Transports = []aclshm.Transport{header}
	item.SrcPortRanges, item.DstPortRanges = anyPorts, anyPorts
}

var tcpCondition = aclshm.Transport{Protocol: aclshm.TransportTCP}
var udpHeader = aclshm.Transport{Protocol: aclshm.TransportUDP}
var synHeader = aclshm.Transport{
	Protocol: aclshm.TransportTCP,
	TCPFlags: aclshm.TCPFlags{Value: 1 << 1, Mask: 1<<1 | 1<<4},
}

// src4Rule returns an allow rule of the IPv4 family matching one source
// network and any destination.
func src4Rule(name, network string) aclshm.ACLRule {
	item := allow(name)
	anyTransport(&item)
	item.Src4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(network)}
	item.Dst4s = anySource4
	return item
}

// dst4Rule returns an allow rule of the IPv4 family matching one
// destination network and any source.
func dst4Rule(name, network string) aclshm.ACLRule {
	item := allow(name)
	anyTransport(&item)
	item.Src4s = anySource4
	item.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(network)}
	return item
}

// src6Rule returns an allow rule of the IPv6 family matching one source
// network and any destination.
func src6Rule(name, network string) aclshm.ACLRule {
	item := allow(name)
	anyTransport(&item)
	item.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}
	item.Dst6s = anySource6
	return item
}

// dst6Rule returns an allow rule of the IPv6 family matching one
// destination network and any source.
func dst6Rule(name, network string) aclshm.ACLRule {
	item := allow(name)
	anyTransport(&item)
	item.Src6s = anySource6
	item.Dst6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}
	return item
}

// src4Deny returns a rule of the IPv4 family denying one source network
// and any destination.
func src4Deny(name, network string) aclshm.ACLRule {
	item := deny(name)
	anyTransport(&item)
	item.Src4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(network)}
	item.Dst4s = anySource4
	return item
}

// src6Deny returns a rule of the IPv6 family denying one source network
// and any destination.
func src6Deny(name, network string) aclshm.ACLRule {
	item := deny(name)
	anyTransport(&item)
	item.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}
	item.Dst6s = anySource6
	return item
}

// deviceRule returns an allow rule matching every packet of the devices,
// whatever its addresses: a rule without networks.
func deviceRule(name string, devices ...string) aclshm.ACLRule {
	item := allow(name)
	for _, device := range devices {
		item.Devices = append(item.Devices, filter.Device{Name: device})
	}
	return item
}

// anyFamily leaves the addresses of a rule unconstrained in both address
// families.
func anyFamily(item *aclshm.ACLRule) {
	item.Src4s, item.Dst4s = anySource4, anySource4
	item.Src6s, item.Dst6s = anySource6, anySource6
}

// protoRule returns an allow rule matching the protocol whatever its
// transport byte and addresses.
func protoRule(name string, proto uint8) aclshm.ACLRule {
	item := allow(name)
	anyFamily(&item)
	item.ProtoRanges = filter.ProtoRanges{{From: uint16(proto), To: uint16(proto)}}
	anyTransport(&item)
	return item
}

// Test_AclHandle_InterleavedBatchChargesEachRuleItsOwnPackets verifies that
// one batch of packets alternating between the rules of every protocol
// path of both address families charges every rule with exactly its own
// packets and bytes and lets every packet out, in the order it came.
func Test_AclHandle_InterleavedBatchChargesEachRuleItsOwnPackets(t *testing.T) {
	tcpHttps := protoRule("tcp443", 6)
	requireHeader(&tcpHttps, tcpCondition)
	tcpHttps.DstPortRanges = filter.PortRanges{{From: 443, To: 443}}
	udpPort := protoRule("udpPort", 17)
	requireHeader(&udpPort, udpHeader)
	udpPort.DstPortRanges = filter.PortRanges{{From: 40053, To: 40053}}
	icmpEcho := protoRule("icmp4echo", 1)
	requireHeader(&icmpEcho, aclshm.Transport{Protocol: aclshm.TransportICMPv4, ICMPTypes: []uint32{8}})
	gre4 := protoRule("gre4", 47)
	gre4.Src6s, gre4.Dst6s = nil, nil
	// An unrestricted UDP header still excludes later fragments.
	udpVacuous := protoRule("udp4vac", 17)
	requireHeader(&udpVacuous, udpHeader)
	udpVacuous.Src4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.3.0.0/16")}
	udpVacuous.Src6s, udpVacuous.Dst6s = nil, nil
	udpAny := protoRule("udp6any", 17)
	udpAny.Src4s, udpAny.Dst4s = nil, nil
	// The tcp rule restricting the flags alone takes the without-ports
	// joint of its path, which keeps the flags.
	tcpSyn := protoRule("tcp4syn", 6)
	requireHeader(&tcpSyn, synHeader)

	harness, _ := newAclHarness(t,
		tcpHttps, udpPort, icmpEcho, gre4, udpVacuous, udpAny, tcpSyn,
	)

	kinds := []struct {
		name  string
		frame func(idx int) []byte
	}{
		{"tcp443", func(idx int) []byte {
			return tcpSegment(t, 4, "10.0.0.1", "10.0.0.2", 40000, 443, tcpACK, idx%3)
		}},
		{"udpPort", func(idx int) []byte {
			return udp6(t, "2001:db8::1", "2001:db8::2", 40000, 40053, idx%5)
		}},
		{"icmp4echo", func(idx int) []byte {
			return icmp(t, 4, "10.0.0.1", "10.0.0.2", layers.IPProtocolICMPv4, layers.ICMPv4TypeEchoRequest, 0, idx%7)
		}},
		{"gre4", func(idx int) []byte { return gre(t, 4, "10.0.0.1", "10.0.0.2", idx%11) }},
		{"udp6any", func(idx int) []byte {
			return udp6(t, "2001:db8::1", "2001:db8::2", 40000, 40001, idx%13)
		}},
		{"tcp4syn", func(idx int) []byte {
			return tcpSegment(t, 4, "10.0.0.1", "10.0.0.2", 40000, 80, tcpSYN, idx%17)
		}},
		{"udp4vac", func(idx int) []byte {
			return udp4(t, "10.3.0.1", "10.0.0.2", 40000, 40001, idx%19)
		}},
	}

	frames := make([][]byte, 0, 21)
	want := map[string][2]uint64{}
	for idx := range 21 {
		kind := kinds[idx%len(kinds)]
		frame := kind.frame(idx)
		frames = append(frames, frame)
		own := want[kind.name]
		own[0]++
		own[1] += uint64(len(frame))
		want[kind.name] = own
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output, "every packet leaves in the order it came")
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, want)
	requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
		"acl_action_allow": 21,
		"acl_action_deny":  0,
		"acl_no_match":     0,
	})
}

// Test_AclHandle_LongInterleavedBatchKeepsEveryPacket verifies that a
// batch longer than the handler takes at once, alternating between rules,
// charges every rule with exactly its own packets and bytes across the
// handler batches and keeps every packet exactly once.
func Test_AclHandle_LongInterleavedBatchKeepsEveryPacket(t *testing.T) {
	gre6 := protoRule("gre6", 47)
	gre6.Src4s, gre6.Dst4s = nil, nil
	harness, _ := newAclHarness(t,
		gre6,
		src4Rule("src4", "10.1.0.0/16"),
		src6Rule("src6", "2001:db8:2::/48"),
		dst4Rule("dst4", "10.2.0.0/16"),
	)

	frames := make([][]byte, 0, 150)
	want := map[string][2]uint64{}
	for idx := range 150 {
		var name string
		var frame []byte
		switch idx % 4 {
		case 0:
			name, frame = "gre6", gre(t, 6, "2001:db8::1", "2001:db8:9::1", idx%3)
		case 1:
			name, frame = "src4", gre(t, 4, "10.1.0.1", "10.9.0.1", idx%5)
		case 2:
			name, frame = "src6", udp6(t, "2001:db8:2::1", "2001:db8:9::1", 40000, 40001, idx%7)
		default:
			name, frame = "dst4", udp4(t, "10.9.0.1", "10.2.0.1", 40000, 40001, idx%11)
		}
		frames = append(frames, frame)
		own := want[name]
		own[0]++
		own[1] += uint64(len(frame))
		want[name] = own
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output, "every packet leaves once, in the order it came")
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, want)
	requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{"acl_action_allow": 150})
}

// Test_AclHandle_BatchBoundariesKeepOrderAndTotals verifies that a front of
// any size around the handler batch lets its allowed packets out and drops
// the others, both in the order they came, and that every rule and the
// module count exactly their packets and bytes, whether the decision changes
// where a batch ends or a run of one decision crosses it.
func Test_AclHandle_BatchBoundariesKeepOrderAndTotals(t *testing.T) {
	kinds := []struct {
		rule  string
		allow bool
		frame func(pad int) []byte
	}{
		{"allow4", true, func(pad int) []byte { return udp4(t, "10.1.0.1", "10.9.0.1", 40000, 40001, pad) }},
		{"deny6", false, func(pad int) []byte { return udp6(t, "2001:db8:2::1", "2001:db8:9::1", 40000, 40001, pad) }},
		{"allow6", true, func(pad int) []byte { return udp6(t, "2001:db8:3::1", "2001:db8:9::1", 40000, 40001, pad) }},
		{"unmatched", false, func(pad int) []byte { return udp4(t, "10.8.0.1", "10.9.0.1", 40000, 40001, pad) }},
	}
	cases := []struct {
		name  string
		count int
		run   int
	}{
		{"no packet", 0, 1},
		{"one packet", 1, 1},
		{"one packet short of a batch", 63, 1},
		{"a full batch", 64, 1},
		{"one packet past a batch with a new decision", 65, 1},
		{"one packet past a batch ending a run", 65, 5},
		{"two full batches with a new decision between them", 128, 1},
		{"two full batches with a run across them", 128, 5},
		{"one packet past two batches with a new decision", 129, 1},
		{"one packet past two batches ending a run", 129, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := newAclHarness(t,
				src4Rule("allow4", "10.1.0.0/16"),
				src6Deny("deny6", "2001:db8:2::/48"),
				src6Rule("allow6", "2001:db8:3::/48"),
			)

			// The padding tells every packet of a kind from the others.
			var frames, output, drop [][]byte
			taken := map[string][][]byte{}
			for idx := range tc.count {
				kind := kinds[idx/tc.run%len(kinds)]
				frame := kind.frame(idx)
				frames = append(frames, frame)
				taken[kind.rule] = append(taken[kind.rule], frame)
				if kind.allow {
					output = append(output, frame)
				} else {
					drop = append(drop, frame)
				}
			}

			// A stage runs the chain even when nothing was received.
			result, err := harness.RunStage(nativetest.Stage{}, frames...)
			require.NoError(t, err)
			require.Equal(t, output, result.Output, "the allowed packets leave in the order they came")
			require.Equal(t, drop, result.Drop, "the other packets drop in the order they came")

			requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
				"allow4": charged(taken["allow4"]...),
				"deny6":  charged(taken["deny6"]...),
				"allow6": charged(taken["allow6"]...),
			})
			requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
				"acl_action_allow": uint64(len(output)),
				"acl_action_deny":  uint64(len(taken["deny6"])),
				"acl_no_match":     uint64(len(taken["unmatched"])),
			})
			for name, counted := range map[string][][]byte{"rx": frames, "tx": output, "drop": drop} {
				total := charged(counted...)
				harness.RequireModuleCounter(t, mainPath, name, total[0], total[1])
			}
		})
	}
}

// Test_AclHandle_FirstMatchAcrossPlainAndPathRules verifies that a UDP
// packet matching a rule of the plain filter and a rule of the udp path
// takes the rule that comes first in the ruleset, whichever of the two it
// is, while a packet of the plain rule alone takes it.
func Test_AclHandle_FirstMatchAcrossPlainAndPathRules(t *testing.T) {
	ports := deny("udp6ports")
	anyFamily(&ports)
	requireHeader(&ports, udpHeader)
	ports.DstPortRanges = filter.PortRanges{{From: 40053, To: 40053}}
	plain := protoRule("udp6any", 17)

	toPort := udp6(t, "2001:db8::1", "2001:db8::2", 40000, 40053, 0)
	elsewhere := udp6(t, "2001:db8::1", "2001:db8::2", 40000, 40001, 0)
	cases := []struct {
		name      string
		rules     []aclshm.ACLRule
		output    [][]byte
		denied    [][]byte
		wantRules map[string][2]uint64
	}{
		{
			name:      "path rule before plain rule",
			rules:     []aclshm.ACLRule{ports, plain},
			output:    [][]byte{elsewhere},
			denied:    [][]byte{toPort},
			wantRules: map[string][2]uint64{"udp6ports": charged(toPort), "udp6any": charged(elsewhere)},
		},
		{
			name:      "plain rule before path rule",
			rules:     []aclshm.ACLRule{plain, ports},
			output:    [][]byte{toPort, elsewhere},
			wantRules: map[string][2]uint64{"udp6ports": {}, "udp6any": charged(toPort, elsewhere)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := newAclHarness(t, tc.rules...)

			result := segmentedRound(t, harness, singleSegments([][]byte{toPort, elsewhere})...)
			requireOutput(t, tc.output, result.Output)
			require.ElementsMatch(t, tc.denied, result.Drop)
			requireRuleCounters(t, harness, mainPath, 0, tc.wantRules)
			requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
				"acl_action_allow": uint64(len(tc.output)),
				"acl_action_deny":  uint64(len(tc.denied)),
			})
		})
	}
}

// Test_AclHandle_FirstMatchAcrossDeviceAndAddressRules verifies that a
// packet matching a rule without networks and a rule by its addresses takes
// the rule that comes first in the ruleset, whichever of the two it is.
func Test_AclHandle_FirstMatchAcrossDeviceAndAddressRules(t *testing.T) {
	address := src6Deny("address", "2001:db8::/32")
	device := deviceRule("device", "port0")

	frame := udp6(t, "2001:db8::1", "2001:db8::2", 40000, 40001, 0)
	cases := []struct {
		name      string
		rules     []aclshm.ACLRule
		output    [][]byte
		wantRules map[string][2]uint64
	}{
		{
			name:      "device rule before address rule",
			rules:     []aclshm.ACLRule{device, address},
			output:    [][]byte{frame},
			wantRules: map[string][2]uint64{"device": charged(frame), "address": {}},
		},
		{
			name:      "address rule before device rule",
			rules:     []aclshm.ACLRule{address, device},
			wantRules: map[string][2]uint64{"device": {}, "address": charged(frame)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := newAclHarness(t, tc.rules...)

			result := segmentedRound(t, harness, singleSegments([][]byte{frame})...)
			requireOutput(t, tc.output, result.Output)
			require.Len(t, result.Drop, 1-len(tc.output))
			requireRuleCounters(t, harness, mainPath, 0, tc.wantRules)
		})
	}
}

// Test_AclHandle_DeviceScopeResolvesPerPortContext verifies that one
// ruleset running on two ports classifies each packet with the device of
// the port it entered: a rule scoped to a port by its addresses matches on
// that port alone, a packet of the other port takes the rule without
// networks of that port, and a packet no rule matches drops.
func Test_AclHandle_DeviceScopeResolvesPerPortContext(t *testing.T) {
	scoped := src6Rule("port0net", "2001:db8:1::/48")
	scoped.Devices = filter.Devices{{Name: "port0"}}
	harness, _ := newAclHarness(t, scoped, deviceRule("port1all", "port1"))

	inScope := udp6(t, "2001:db8:1::1", "2001:db8::2", 40000, 40001, 0)
	outOfScope := udp6(t, "2001:db8:9::1", "2001:db8::2", 40000, 40001, 3)

	result := segmentedRoundOn(t, harness, 0, 0, singleSegments([][]byte{inScope, outOfScope})...)
	require.Equal(t, [][]byte{inScope}, result.Output, "on port0 the packet in scope leaves")
	require.Equal(t, [][]byte{outOfScope}, result.Drop, "on port0 the packet out of scope matches no rule")
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"port0net": charged(inScope),
		"port1all": {},
	})
	requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
		"acl_action_allow": 1,
		"acl_no_match":     1,
	})

	result = segmentedRoundOn(t, harness, 1, 1, singleSegments([][]byte{inScope, outOfScope})...)
	require.Equal(t, [][]byte{inScope, outOfScope}, result.Output, "on port1 both packets leave by the rule of the port")
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, sidePath, 1, map[string][2]uint64{
		"port0net": {},
		"port1all": charged(inScope, outOfScope),
	})
	requireModuleCounters(t, harness, sidePath, 1, map[string]uint64{
		"acl_action_allow": 2,
		"acl_no_match":     0,
	})
}

// Test_AclHandle_LaterFragmentsTakeTheFragmentRules verifies that a later
// fragment, which carries no transport header, resolves by its addresses
// in both address families: a rule for later fragments alone takes a later
// fragment and no other packet, a rule for the other packets alone takes
// one of those, and a rule of the plain protocols takes the fragments of
// its network.
func Test_AclHandle_LaterFragmentsTakeTheFragmentRules(t *testing.T) {
	later := src4Rule("later", "10.1.0.0/16")
	later.Fragment = filter.FragmentFrag
	first := src4Rule("first", "10.2.0.0/16")
	first.Fragment = filter.FragmentNone
	harness, _ := newAclHarness(t, later, first, src6Rule("any6", "2001:db8::/32"))

	byLater := fragment4(t, "10.1.0.1", "10.9.0.1", 1, true, 16)
	wholeOfLater := gre(t, 4, "10.1.0.1", "10.9.0.1", 4)
	byFirst := fragment4(t, "10.2.0.1", "10.9.0.1", 0, true, 20)
	laterOfFirst := fragment4(t, "10.2.0.1", "10.9.0.1", 2, false, 8)
	byAny := fragment6(t, "2001:db8::1", "2001:db8:9::1", 1, true, 16)
	frames := [][]byte{byLater, wholeOfLater, byFirst, laterOfFirst, byAny}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, [][]byte{byLater, byFirst, byAny}, result.Output)
	require.ElementsMatch(t, [][]byte{wholeOfLater, laterOfFirst}, result.Drop, "no rule matches these two")
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"later": charged(byLater),
		"first": charged(byFirst),
		"any6":  charged(byAny),
	})
	requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
		"acl_action_allow": 3,
		"acl_no_match":     2,
	})
}

// Test_AclHandle_ZeroSourceMatchesDeny verifies that an explicit zero
// source hits the deny rule while a miss drops without charging that rule.
func Test_AclHandle_ZeroSourceMatchesDeny(t *testing.T) {
	cases := []struct {
		name                    string
		rules                   []aclshm.ACLRule
		bySource, byDestination []byte
		zeroSource, unmatched   []byte
	}{
		{
			name: "IPv6",
			rules: []aclshm.ACLRule{
				src6Rule("realSource", "2001:db8::/32"),
				dst6Rule("realDestination", "2001:db8:ff::/48"),
				src6Deny("zeroSource", "::/8"),
			},
			bySource:      udp6(t, "2001:db8::1", "2001:db8:9::1", 40000, 40001, 0),
			byDestination: udp6(t, "2001:dead::1", "2001:db8:ff::2", 40000, 40001, 1),
			zeroSource:    udp6(t, "::", "2001:db8:9::1", 40000, 40001, 2),
			unmatched:     udp6(t, "2001:dead::1", "::", 40000, 40001, 3),
		},
		{
			name: "IPv4",
			rules: []aclshm.ACLRule{
				src4Rule("realSource", "10.1.0.0/16"),
				dst4Rule("realDestination", "10.2.0.0/16"),
				src4Deny("zeroSource", "0.0.0.0/8"),
			},
			bySource:      gre(t, 4, "10.1.0.1", "10.9.0.1", 0),
			byDestination: gre(t, 4, "10.9.0.1", "10.2.0.1", 32),
			zeroSource:    gre(t, 4, "0.0.0.0", "10.9.0.1", 40),
			unmatched:     gre(t, 4, "10.9.0.1", "0.0.0.0", 48),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := newAclHarness(t, tc.rules...)

			frames := [][]byte{tc.bySource, tc.byDestination, tc.zeroSource, tc.unmatched}
			result, err := harness.Round(0, 0, frames...)
			require.NoError(t, err)
			require.Zero(t, result.OutstandingMbufs)
			require.Equal(t, frames[:2], result.Output)
			require.ElementsMatch(t, frames[2:], result.Drop)
			requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
				"realSource":      {1, uint64(len(tc.bySource))},
				"realDestination": {1, uint64(len(tc.byDestination))},
				"zeroSource":      {1, uint64(len(tc.zeroSource))},
			})
			requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
				"acl_action_allow": 2,
				"acl_action_deny":  1,
				"acl_no_match":     1,
			})
		})
	}
}

// Test_AclHandle_ActionsOfAMatchedRuleApplyInOrder verifies that the
// actions of a matched rule apply in order until a terminal one: counting
// charges the rule alone and goes on, a state check without a linked map finds
// no state and goes on, logging goes on, allowing lets the packet out, a
// rule that reaches no terminal action denies its packet, and denying drops
// it.
func Test_AclHandle_ActionsOfAMatchedRuleApplyInOrder(t *testing.T) {
	counted := acting("counted", aclshm.ActionCount, aclshm.ActionAllow)
	counted.Src4s = anySource4
	counted.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.1.0.0/16")}
	countedDeny := acting("countedDeny", aclshm.ActionCount, aclshm.ActionDeny)
	countedDeny.Src4s = anySource4
	countedDeny.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.2.0.0/16")}
	checked := acting("checked", aclshm.ActionCheckState, aclshm.ActionAllow)
	checked.Src4s = anySource4
	checked.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.3.0.0/16")}
	unterminated := acting("unterminated", aclshm.ActionCheckState)
	unterminated.Src4s = anySource4
	unterminated.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.4.0.0/16")}
	created := acting("created", aclshm.ActionCreateState, aclshm.ActionAllow)
	created.Src4s = anySource4
	created.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.5.0.0/16")}
	logged := acting("logged", aclshm.ActionLog, aclshm.ActionAllow)
	logged.Src4s = anySource4
	logged.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.6.0.0/16")}
	for _, item := range []*aclshm.ACLRule{
		&counted, &countedDeny, &checked, &unterminated, &created, &logged,
	} {
		anyTransport(item)
	}
	harness, _ := newAclHarness(t, counted, countedDeny, checked, unterminated, created, logged)

	countedPacket := gre(t, 4, "10.9.0.1", "10.1.0.1", 1)
	deniedPacket := gre(t, 4, "10.9.0.1", "10.2.0.1", 2)
	checkedPacket := gre(t, 4, "10.9.0.1", "10.3.0.1", 3)
	unterminatedPacket := gre(t, 4, "10.9.0.1", "10.4.0.1", 4)
	createdPacket := gre(t, 4, "10.9.0.1", "10.5.0.1", 5)
	loggedPacket := gre(t, 4, "10.9.0.1", "10.6.0.1", 6)
	unmatchedPacket := gre(t, 4, "10.9.0.1", "10.9.0.1", 7)
	frames := [][]byte{
		countedPacket, deniedPacket, checkedPacket, unterminatedPacket,
		createdPacket, loggedPacket, unmatchedPacket,
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, [][]byte{countedPacket, checkedPacket, createdPacket, loggedPacket}, result.Output)
	require.ElementsMatch(t, [][]byte{deniedPacket, unterminatedPacket, unmatchedPacket}, result.Drop)
	// A rule counts its packet through its counting action alone.
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"counted":      charged(countedPacket),
		"countedDeny":  charged(deniedPacket),
		"checked":      {},
		"unterminated": {},
		"created":      {},
		"logged":       {},
	})
	requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
		"acl_action_allow":        4,
		"acl_action_deny":         2,
		"acl_action_check_miss":   2,
		"acl_action_create_state": 1,
		"acl_action_non_term":     1,
		"acl_no_match":            1,
	})
}

// Test_AclHandle_RuleUpdateTakesEffectOnNextRound verifies that an update
// of the rules takes effect on the next round: the packet the first rules
// allowed is denied by the updated ones and the packet they added is
// allowed, each charged to its rule.
func Test_AclHandle_RuleUpdateTakesEffectOnNextRound(t *testing.T) {
	harness, backend := newAclHarness(t, src6Rule("old", "2001:db8:1::/48"))

	formerly := udp6(t, "2001:db8:1::1", "2001:db8:9::1", 40000, 40001, 1)
	added := udp6(t, "2001:db8:2::1", "2001:db8:9::1", 40000, 40001, 3)
	round := func(frame []byte) int {
		return len(segmentedRound(t, harness, singleSegments([][]byte{frame})...).Output)
	}
	require.Equal(t, 1, round(formerly), "the first rules allow their packet")
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{"old": charged(formerly)})

	require.NoError(t, updateAclRules(t, harness, backend, "main", []aclshm.ACLRule{
		src6Deny("denied", "2001:db8:1::/48"),
		src6Rule("added", "2001:db8:2::/48"),
	}))
	require.Equal(t, 0, round(formerly), "the updated rules deny the packet the first ones allowed")
	require.Equal(t, 1, round(added), "the updated rules allow the packet they match")
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"denied": charged(formerly),
		"added":  charged(added),
	})
}

// Test_AclHandle_NonIpFrameFollowsTheRulesWithoutNetworks verifies that a
// frame of no address family, in the middle of a batch, follows the rules
// without networks alone: such a rule of its port lets it out with the
// packets around it, and without one it matches no rule and drops while
// the packets around it take their own rules.
func Test_AclHandle_NonIpFrameFollowsTheRulesWithoutNetworks(t *testing.T) {
	request := arp(t)
	addressed := udp6(t, "2001:db8:1::1", "2001:db8:9::1", 40000, 40001, 2)
	cases := []struct {
		name      string
		rules     []aclshm.ACLRule
		output    [][]byte
		wantRules map[string][2]uint64
		wantNoM   uint64
	}{
		{
			name:      "rule without networks",
			rules:     []aclshm.ACLRule{src6Rule("src6", "2001:db8:1::/48"), deviceRule("line", "port0")},
			output:    [][]byte{addressed, request, addressed},
			wantRules: map[string][2]uint64{"line": charged(request), "src6": charged(addressed, addressed)},
		},
		{
			name:      "no rule without networks",
			rules:     []aclshm.ACLRule{src6Rule("src6", "2001:db8:1::/48")},
			output:    [][]byte{addressed, addressed},
			wantRules: map[string][2]uint64{"src6": charged(addressed, addressed)},
			wantNoM:   1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := newAclHarness(t, tc.rules...)

			result := segmentedRound(t, harness, singleSegments([][]byte{addressed, request, addressed})...)
			requireOutput(t, tc.output, result.Output)
			requireRuleCounters(t, harness, mainPath, 0, tc.wantRules)
			requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{"acl_no_match": tc.wantNoM})
		})
	}
}

// Test_AclHandle_ICMPTypeChecksRequireMatchingIPFamily verifies that a rule
// of an ICMP type reaches a packet only through the ICMP protocol of its own
// address family: an echo request of each family takes the rule, while a
// packet carrying the ICMP protocol of the other family over the same type
// bytes takes none of the rules of a type.
func Test_AclHandle_ICMPTypeChecksRequireMatchingIPFamily(t *testing.T) {
	types := []uint32{layers.ICMPv4TypeEchoRequest, layers.ICMPv6TypeEchoRequest}
	typed := deny("typed")
	anyFamily(&typed)
	typed.Kind = aclshm.RuleKindL4
	typed.Transports = []aclshm.Transport{{Protocol: aclshm.TransportICMPv4, ICMPTypes: types}, {Protocol: aclshm.TransportICMPv6, ICMPTypes: types}}
	untyped := allow("untyped")
	anyFamily(&untyped)
	anyTransport(&untyped)

	harness, _ := newAclHarness(t, typed, untyped)

	// The type bytes stay identical, so the verdict depends on the
	// protocol numbers alone. An echo message carries its identifier
	// and sequence number behind its first four bytes, so no frame
	// is padded shorter than that.
	var echo4, echo6 uint8 = layers.ICMPv4TypeEchoRequest, layers.ICMPv6TypeEchoRequest
	frames := [][]byte{
		icmp(t, 4, "192.0.2.1", "198.51.100.1", layers.IPProtocolICMPv4, echo4, 0, 5),
		icmp(t, 4, "192.0.2.1", "198.51.100.1", layers.IPProtocolICMPv6, echo4, 0, 6),
		icmp(t, 6, "2001:db8::1", "2001:db8::2", layers.IPProtocolICMPv6, echo6, 0, 7),
		icmp(t, 6, "2001:db8::1", "2001:db8::2", layers.IPProtocolICMPv4, echo6, 0, 8),
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	requireOutput(t, [][]byte{frames[1], frames[3]}, result.Output)
	require.ElementsMatch(t, [][]byte{frames[0], frames[2]}, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"typed":   charged(frames[0], frames[2]),
		"untyped": charged(frames[1], frames[3]),
	})
	requireModuleCounters(t, harness, mainPath, 0, map[string]uint64{
		"acl_action_allow": 2,
		"acl_action_deny":  2,
	})
}

// Test_AclHandle_TCPv6SegmentsTakeTheTCPPath verifies that a TCP segment over
// IPv6 is matched by the rules of its ports and of its flags: a segment to
// the port of one rule and a segment carrying the flags of the other each
// take it, while a UDP datagram of the same port and a TCP segment over
// IPv4 take neither.
func Test_AclHandle_TCPv6SegmentsTakeTheTCPPath(t *testing.T) {
	https := protoRule("tcp6https", 6)
	https.Src4s, https.Dst4s = nil, nil
	requireHeader(&https, tcpCondition)
	https.DstPortRanges = filter.PortRanges{{From: 443, To: 443}}
	syn := protoRule("tcp6syn", 6)
	syn.Src4s, syn.Dst4s = nil, nil
	requireHeader(&syn, synHeader)

	harness, _ := newAclHarness(t,
		https,
		syn,
		src6Rule("any6", "2001:db8::/32"),
		src4Rule("any4", "10.0.0.0/8"),
	)

	kinds := []struct {
		name  string
		frame []byte
	}{
		{"tcp6https", tcpSegment(t, 6, "2001:db8::1", "2001:db8::2", 40000, 443, tcpACK, 1)},
		{"tcp6syn", tcpSegment(t, 6, "2001:db8::1", "2001:db8::2", 40000, 80, tcpSYN, 2)},
		{"any6", udp6(t, "2001:db8::1", "2001:db8::2", 40000, 443, 3)},
		{"any4", tcpSegment(t, 4, "10.0.0.1", "10.0.0.2", 40000, 443, tcpACK, 4)},
	}
	frames := make([][]byte, 0, 2*len(kinds))
	want := map[string][2]uint64{}
	for range 2 {
		for _, kind := range kinds {
			frames = append(frames, kind.frame)
			own := want[kind.name]
			own[0]++
			own[1] += uint64(len(kind.frame))
			want[kind.name] = own
		}
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	requireOutput(t, frames, result.Output)
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, want)
}

// Test_AclHandle_MixedTransportWinners verifies that flags, ports and
// network rules compete in first-match order.
func Test_AclHandle_MixedTransportWinners(t *testing.T) {
	https := src4Rule("https", "10.0.0.0/8")
	requireHeader(&https, tcpCondition)
	https.DstPortRanges = filter.PortRanges{{From: 443, To: 443}}
	syn := deny("syn")
	anyFamily(&syn)
	requireHeader(&syn, synHeader)
	harness, _ := newAclHarness(t, src4Rule("network", "192.0.2.0/24"), https, syn, src4Rule("fallback", "0.0.0.0/0"))

	const server = "203.0.113.1"
	network := tcpSegment(t, 4, "192.0.2.1", server, 40000, 443, tcpSYN, 0)
	rejected := tcpSegment(t, 4, "198.51.100.1", server, 40000, 443, tcpSYN, 1)
	accepted := tcpSegment(t, 4, "10.0.0.1", server, 40000, 443, tcpSYN, 2)
	fallback := tcpSegment(t, 4, "198.51.100.1", server, 40000, 443, tcpACK, 3)
	frames := [][]byte{rejected, network, accepted, fallback}
	result := segmentedRound(t, harness, singleSegments(frames)...)
	requireOutput(t, [][]byte{network, accepted, fallback}, result.Output)
	require.ElementsMatch(t, [][]byte{rejected}, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"network": charged(network), "https": charged(accepted),
		"syn": charged(rejected), "fallback": charged(fallback),
	})
}

// Test_AclHandle_SharedTransportRow verifies that a network rule shadows
// a UDP port match only for its own source.
func Test_AclHandle_SharedTransportRow(t *testing.T) {
	restricted := deny("restricted")
	anyFamily(&restricted)
	requireHeader(&restricted, udpHeader)
	restricted.DstPortRanges = filter.PortRanges{{From: 40053, To: 40053}}
	harness, _ := newAclHarness(t,
		src6Rule("unrelated", "2001:db8:ffff::/48"),
		src6Rule("network", "2001:db8:1::/48"),
		restricted,
		protoRule("udp", 17),
	)
	const destination = "2001:db8::53"
	allowed := udp6(t, "2001:db8:1::1", destination, 10100, 40053, 1)
	blocked := udp6(t, "2001:db8:2::1", destination, 10100, 40053, 2)
	other := udp6(t, "2001:db8:2::1", destination, 10100, 40054, 3)
	frames := [][]byte{blocked, allowed, other, blocked, allowed}
	result := segmentedRound(t, harness, singleSegments(frames)...)
	requireOutput(t, [][]byte{allowed, other, allowed}, result.Output)
	require.ElementsMatch(t, [][]byte{blocked, blocked}, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"unrelated": {}, "network": charged(allowed, allowed),
		"restricted": charged(blocked, blocked), "udp": charged(other),
	})
}

// Test_AclHandle_PortThenFlags verifies that TCP flag decisions, terminal
// ports and the plain fallback select the right rules in the same batch.
func Test_AclHandle_PortThenFlags(t *testing.T) {
	web := allow("web")
	anyFamily(&web)
	requireHeader(&web, tcpCondition)
	web.DstPortRanges = filter.PortRanges{{From: 443, To: 443}}
	syn := deny("syn")
	anyFamily(&syn)
	requireHeader(&syn, synHeader)
	syn.DstPortRanges = filter.PortRanges{{From: 80, To: 80}}
	harness, _ := newAclHarness(t, web, syn, protoRule("fallback", 6))

	var accepted, rejected, fallback [][]byte
	for _, pair := range []struct {
		version  int
		src, dst string
	}{{4, "192.0.2.1", "203.0.113.1"}, {6, "2001:db8::1", "2001:db8::2"}} {
		frame := func(port uint16, flags tcpFlags) []byte {
			return tcpSegment(t, pair.version, pair.src, pair.dst, 40000, port, flags, 1)
		}
		accepted = append(accepted, frame(443, tcpSYN))
		rejected = append(rejected, frame(80, tcpSYN))
		fallback = append(fallback, frame(80, tcpACK), frame(22, tcpSYN))
	}
	frames := [][]byte{rejected[0], accepted[1], fallback[0], accepted[0], rejected[1], fallback[1], fallback[2], fallback[3]}
	result := segmentedRound(t, harness, singleSegments(frames)...)
	requireOutput(t, [][]byte{accepted[1], fallback[0], accepted[0], fallback[1], fallback[2], fallback[3]}, result.Output)
	require.ElementsMatch(t, rejected, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"web": charged(accepted...), "syn": charged(rejected...), "fallback": charged(fallback...),
	})
}

// Test_AclHandle_IPv6DestinationTermination verifies that a destination-only
// network match preserves port checks and other destinations still use the source.
func Test_AclHandle_IPv6DestinationTermination(t *testing.T) {
	const (
		server  = "2001:db8:2::1234"
		other   = "2001:db8:2::1235"
		trusted = "2001:db8:1::1"
		unknown = "2001:db8:3::1"
	)
	https := dst6Rule("https", server+"/128")
	requireHeader(&https, tcpCondition)
	https.DstPortRanges = filter.PortRanges{{From: 443, To: 443}}
	block := dst6Rule("block", server+"/128")
	block.Actions = deny("block").Actions
	harness, _ := newAclHarness(t, https, block,
		src6Rule("trusted", "2001:db8:1::/48"), src6Deny("fallback", "::/0"))

	web := tcpSegment(t, 6, unknown, server, 40000, 443, tcpACK, 0)
	allowed := udp6(t, trusted, other, 40000, 443, 1)
	blocked := tcpSegment(t, 6, trusted, server, 40000, 80, tcpACK, 2)
	rejected := udp6(t, unknown, other, 40000, 443, 3)
	frames := [][]byte{web, allowed, blocked, rejected}
	result := segmentedRound(t, harness, singleSegments(frames)...)
	requireOutput(t, [][]byte{web, allowed}, result.Output)
	require.ElementsMatch(t, [][]byte{blocked, rejected}, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"https": charged(web), "trusted": charged(allowed),
		"block": charged(blocked), "fallback": charged(rejected),
	})
}

// Test_AclHandle_IPv6MixedDestinations verifies that every packet of a batch
// takes its own rule, in its own place, whichever packets have a destination
// that decides alone and whichever need their source too.
//
// Neighbours always take different rules, which depend on the protocol, the
// source and the destination. So a class read from another packet or a result
// put in the place of another one charges a wrong rule.
func Test_AclHandle_IPv6MixedDestinations(t *testing.T) {
	const (
		server  = "2001:db8:a::1"
		anycast = "2001:db8:b::1"
		office  = "2001:db8:c::1"
		lab     = "2001:db8:d::1"
		staff   = "2001:db8:1::1"
		guest   = "2001:db8:2::1"
		unknown = "2001:db8:3::1"
	)
	networks := func(item aclshm.ACLRule, src, dst string) aclshm.ACLRule {
		anyTransport(&item)
		item.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(src)}
		item.Dst6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(dst)}
		return item
	}
	serverTCP := networks(allow("serverTCP"), "::/0", "2001:db8:a::/48")
	requireHeader(&serverTCP, tcpCondition)
	officeTCP := networks(allow("officeTCP"), "2001:db8:1::/48", "2001:db8:c::/48")
	requireHeader(&officeTCP, tcpCondition)
	guestUDP := networks(allow("guestUDP"), "2001:db8:2::/48", "::/0")
	requireHeader(&guestUDP, udpHeader)
	ipv4 := allow("ipv4")
	anyTransport(&ipv4)
	ipv4.Src4s, ipv4.Dst4s = anySource4, anySource4
	rules := []aclshm.ACLRule{
		ipv4,
		serverTCP,
		networks(deny("server"), "::/0", "2001:db8:a::/48"),
		networks(allow("anycast"), "::/0", "2001:db8:b::/48"),
		officeTCP,
		networks(allow("lab"), "2001:db8:1::/48", "2001:db8:d::/48"),
		guestUDP,
		networks(deny("rest"), "::/0", "::/0"),
	}

	type kind struct {
		rule     string
		allow    bool
		tcp      bool
		src, dst string
	}
	// The destination of these decides alone.
	decided := []kind{
		{"serverTCP", true, true, staff, server},
		{"server", false, false, guest, server},
		{"anycast", true, false, unknown, anycast},
	}
	// These need their source as well.
	undecided := []kind{
		{"officeTCP", true, true, staff, office},
		{"guestUDP", true, false, guest, lab},
		{"rest", false, false, staff, office},
		{"lab", true, true, staff, lab},
		{"rest", false, true, guest, office},
		{"lab", true, false, staff, lab},
		{"rest", false, true, unknown, lab},
	}
	cases := []struct {
		name string
		// needsSource tells whether the packet needs its source.
		needsSource func(idx, count int) bool
		// ipv4 puts an IPv4 packet before every third of the others.
		ipv4 bool
	}{
		{name: "every destination decides", needsSource: func(int, int) bool { return false }},
		{name: "no destination decides", needsSource: func(int, int) bool { return true }},
		{name: "every second destination decides", needsSource: func(idx, _ int) bool { return idx%2 == 0 }},
		{name: "destinations decide in runs of five", needsSource: func(idx, _ int) bool { return idx/5%2 == 0 }},
		{name: "all but the first destination decide", needsSource: func(idx, _ int) bool { return idx == 0 }},
		{name: "all but the last destination decide", needsSource: func(idx, count int) bool { return idx == count-1 }},
		{name: "only the first destination decides", needsSource: func(idx, _ int) bool { return idx != 0 }},
		{name: "only the last destination decides", needsSource: func(idx, count int) bool { return idx != count-1 }},
		{name: "IPv4 packets in between", needsSource: func(idx, _ int) bool { return idx%2 == 0 }, ipv4: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _ := newAclHarness(t, rules...)
			taken := map[string][][]byte{"ipv4": nil}
			for _, kind := range slices.Concat(decided, undecided) {
				taken[kind.rule] = nil
			}
			for _, count := range []int{0, 1, 2, 7, 8, 9, 31, 32, 63, 64, 65, 128, 129} {
				var frames, output, drop [][]byte
				// Adds a frame that the rule takes.
				add := func(rule string, allow bool, frame []byte) {
					frames = append(frames, frame)
					taken[rule] = append(taken[rule], frame)
					if allow {
						output = append(output, frame)
					} else {
						drop = append(drop, frame)
					}
				}
				// The padding tells the packets of a kind apart.
				for idx := range count {
					if tc.ipv4 && idx%3 == 0 {
						add("ipv4", true, udp4(t, "192.0.2.1", "192.0.2.2", 40000, 443, idx))
					}
					kinds := decided
					if tc.needsSource(idx, count) {
						kinds = undecided
					}
					kind := kinds[idx%len(kinds)]
					frame := udp6(t, kind.src, kind.dst, 40000, 443, idx)
					if kind.tcp {
						frame = tcpSegment(t, 6, kind.src, kind.dst, 40000, 443, tcpACK, idx)
					}
					add(kind.rule, kind.allow, frame)
				}

				result, err := harness.RunStage(nativetest.Stage{}, frames...)
				require.NoError(t, err)
				require.Equal(t, output, result.Output, "%d IPv6 packets: the allowed ones leave in the order they came", count)
				require.Equal(t, drop, result.Drop, "%d IPv6 packets: the others drop in the order they came", count)

				want := map[string][2]uint64{}
				for rule, frames := range taken {
					want[rule] = charged(frames...)
				}
				requireRuleCounters(t, harness, mainPath, 0, want)
			}
		})
	}
}
