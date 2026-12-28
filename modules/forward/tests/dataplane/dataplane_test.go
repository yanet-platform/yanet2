// Package forward_test drives the forward dataplane handler through the
// shared dataplane harness.
//
// A handler takes a batch of packets off its input in one walk and
// places every run of packets that matched the same rule in one step:
// the scenarios pin that each rule is charged with exactly its own
// packets and bytes whatever their order in the batch, that the first
// matching rule wins between the line and the family rules, that each
// mode sends its packets to the input of the target, to its output or
// on through the chain, that the line rule of a port resolves from the
// context of that port afresh after a rule update, that a run ends where
// its target has gone, and that a zero source can match a rule.
package forward_test

import (
	"fmt"
	"net"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// The redirect budget of the harness's packets.
const forwardRecircLimit = 4

// The module positions of the harness: main and tail share the input
// chain of port0, sink runs alone on the input chain of port1.
var (
	mainPath = zone.ModulePosition{
		Device: "port0", Pipeline: "in0", Function: "func0", Chain: "chain0",
		ModuleType: "forward", ModuleName: "main",
	}
	tailPath = zone.ModulePosition{
		Device: "port0", Pipeline: "in0", Function: "func0", Chain: "chain0",
		ModuleType: "forward", ModuleName: "tail",
	}
	sinkPath = zone.ModulePosition{
		Device: "port1", Pipeline: "in1", Function: "func1", Chain: "chain1",
		ModuleType: "forward", ModuleName: "sink",
	}
)

// newForwardHarness builds a two-port round whose input chain on port0 is
// the forward module main followed by the forward module tail, and on
// port1 the forward module sink; both ports output through an empty
// pipeline.
//
// Tail counts every packet that leaves main unmatched or in the no mode
// under "chain"; sink counts every packet that reaches the input of
// port1 under "port1in". Both send their packets out of the round. The
// rules publish under main, through the returned backend of the returned
// agent. Worker 0 owns port0 and worker 1 port1.
func newForwardHarness(
	t *testing.T,
	rules ...forwardshm.ForwardRule,
) (*nativetest.Dataplane, forward.Backend, *agent.Agent) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory: uint64(64 * datasize.MB), DPMemory: uint64(4 * datasize.MB),
		PacketRecircLimit: forwardRecircLimit,
		Workers:           2,
		Devices:           []string{"port0", "port1"},
		DeviceTypes:       []string{"plain"},
		Modules:           []string{"forward"},
		Assignments: []helperproto.Assignment{
			{DeviceID: 0, QueueID: 0}, {DeviceID: 1, QueueID: 0},
		},
	})
	owner := harness.AttachAgent(t, "forward", uint64(16*datasize.MB))
	var backend forward.Backend = forward.NewBackend(
		owner,
		cpconfig.WithDelivery(harness.Deliver),
	)

	require.NoError(t, updateForwardRules(t, harness, backend, "tail",
		[]forwardshm.ForwardRule{rule("chain", "port0", forwardshm.ModeOut)}))
	require.NoError(t, updateForwardRules(t, harness, backend, "sink",
		[]forwardshm.ForwardRule{rule("port1in", "port1", forwardshm.ModeOut)}))
	require.NoError(t, updateForwardRules(t, harness, backend, "main", rules))

	port0Chain := cpconfig.ChainConfig{
		Name: "chain0",
		Modules: []cpconfig.ChainModuleConfig{
			{Type: "forward", Name: "main"},
			{Type: "forward", Name: "tail"},
		},
	}
	require.NoError(t, harness.UpdateFunction(cpconfig.FunctionConfig{
		Name:   "func0",
		Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: port0Chain}},
	}))
	port1Chain := cpconfig.ChainConfig{
		Name:    "chain1",
		Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: "sink"}},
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
	return harness, backend, owner
}

// updateForwardRules publishes the rules under the forward module of the
// given name, replacing its previous rules.
func updateForwardRules(
	t testing.TB,
	harness *nativetest.Dataplane,
	backend forward.Backend,
	name string,
	rules []forwardshm.ForwardRule,
) error {
	t.Helper()
	handle, err := backend.Update(name, forward.RuleSet{Compiled: rules})
	if err != nil {
		return err
	}
	harness.RetainConfig(handle.Free)
	return nil
}

// segmentedRound runs the segments of the packets on worker 0, received on
// port0, and returns what the round put out and dropped.
func segmentedRound(
	t *testing.T,
	harness *nativetest.Dataplane,
	segments ...[][]byte,
) *nativetest.RoundResult {
	t.Helper()
	result, err := harness.SegmentedRound(0, 0, segments...)
	require.NoError(t, err)
	require.Zero(t, result.OutstandingMbufs, "the round releases every mbuf it took")
	return result
}

// ruleCounter returns the packets and bytes the named counter of one
// module position counted on one worker.
func ruleCounter(
	t *testing.T,
	harness *nativetest.Dataplane,
	path zone.ModulePosition,
	worker int,
	name string,
) (packets, bytes uint64) {
	t.Helper()
	counters := harness.ModuleCounters(t, path, []string{name})
	for _, counter := range counters {
		if counter.Name != name {
			continue
		}
		require.Len(t, counter.Values, 2, "the counter has a slot per worker")
		require.GreaterOrEqual(t, len(counter.Values[worker]), 2, "a counter holds packets and bytes")
		return counter.Values[worker][0], counter.Values[worker][1]
	}
	require.FailNow(t, "counter not found", "%q", name)
	return 0, 0
}

// requireRuleCounters asserts that every named counter of the position
// holds, on the worker, the expected packets and bytes.
func requireRuleCounters(
	t *testing.T,
	harness *nativetest.Dataplane,
	path zone.ModulePosition,
	worker int,
	want map[string][2]uint64,
) {
	t.Helper()
	for name, expected := range want {
		packets, bytes := ruleCounter(t, harness, path, worker, name)
		require.Equal(t, expected[0], packets, "counter %q on worker %d: packets", name, worker)
		require.Equal(t, expected[1], bytes, "counter %q on worker %d: bytes", name, worker)
	}
}

// singleSegments keeps each frame whole in its own segment, the shape the
// segmented rounds take.
func singleSegments(frames [][]byte) [][][]byte {
	segments := make([][][]byte, len(frames))
	for idx, frame := range frames {
		segments[idx] = [][]byte{frame}
	}
	return segments
}

// outputByPort lays out the frames as the harness reports a round whose
// packets leave through both ports: the packets of port0 first and those
// of port1 after, each port keeping the order its packets came in.
func outputByPort(port0, port1 [][]byte) [][]byte {
	output := make([][]byte, 0, len(port0)+len(port1))
	output = append(output, port0...)
	output = append(output, port1...)
	return output
}

// ethernet returns the Ethernet header of a frame carrying the type.
func ethernet(etherType layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: etherType,
	}
}

// udp6 returns a UDP datagram over IPv6 between the addresses, tagged
// with the VLAN id when it is not zero and padded with pad bytes.
func udp6(t *testing.T, vlan uint16, src, dst string, pad int) []byte {
	t.Helper()
	ip := &layers.IPv6{
		Version:    6,
		NextHeader: layers.IPProtocolUDP,
		HopLimit:   64,
		SrcIP:      net.ParseIP(src).To16(),
		DstIP:      net.ParseIP(dst).To16(),
	}
	udp := &layers.UDP{SrcPort: 32768, DstPort: 40000}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	payload := gopacket.Payload(make([]byte, pad))
	if vlan == 0 {
		return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeIPv6), ip, udp, payload).Data()
	}
	tag := &layers.Dot1Q{VLANIdentifier: vlan, Type: layers.EthernetTypeIPv6}
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeDot1Q), tag, ip, udp, payload).Data()
}

// icmp4 returns an ICMP echo request over IPv4 to the destination, padded
// with pad bytes.
func icmp4(t *testing.T, src, dst string, pad int) []byte {
	t.Helper()
	ip := &layers.IPv4{
		Version:  4,
		TTL:      64,
		Protocol: layers.IPProtocolICMPv4,
		SrcIP:    net.ParseIP(src).To4(),
		DstIP:    net.ParseIP(dst).To4(),
	}
	echo := &layers.ICMPv4{
		TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0),
	}
	return xpacket.LayersToPacket(
		t, ethernet(layers.EthernetTypeIPv4), ip, echo, gopacket.Payload(make([]byte, pad)),
	).Data()
}

// arp returns an ARP request, tagged with the VLAN id when it is not
// zero: a frame no address family classifies.
func arp(t *testing.T, vlan uint16) []byte {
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
	if vlan == 0 {
		return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeARP), request).Data()
	}
	tag := &layers.Dot1Q{VLANIdentifier: vlan, Type: layers.EthernetTypeARP}
	return xpacket.LayersToPacket(t, ethernet(layers.EthernetTypeDot1Q), tag, request).Data()
}

// rule returns a rule to the target in the mode, counted under name.
func rule(name, target string, mode forwardshm.ForwardMode) forwardshm.ForwardRule {
	return forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: target, Mode: mode, Counter: name}
}

// outRule returns a rule to port1 in the out mode, counted under name.
func outRule(name string) forwardshm.ForwardRule {
	return rule(name, "port1", forwardshm.ModeOut)
}

// vlanRule returns an out rule matching the VLAN ids from and to.
func vlanRule(name string, from, to uint16) forwardshm.ForwardRule {
	item := outRule(name)
	item.VlanRanges = filter.VlanRanges{{From: from, To: to}}
	return item
}

// src6Rule returns an out rule matching one source network; the
// destination of the rule is the whole address family.
func src6Rule(name, network string) forwardshm.ForwardRule {
	item := outRule(name)
	item.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}
	item.Dst6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	return item
}

// dst6Rule returns an out rule matching one destination network; the
// source of the rule is the whole address family.
func dst6Rule(name, network string) forwardshm.ForwardRule {
	item := outRule(name)
	item.Src6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	item.Dst6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(network)}
	return item
}

// src4Rule returns an out rule matching one source network; the
// destination of the rule is the whole address family.
func src4Rule(name, network string) forwardshm.ForwardRule {
	item := outRule(name)
	item.Src4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(network)}
	item.Dst4s = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	return item
}

// dst4Rule returns an out rule matching one destination network; the
// source of the rule is the whole address family.
func dst4Rule(name, network string) forwardshm.ForwardRule {
	item := outRule(name)
	item.Src4s = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	item.Dst4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(network)}
	return item
}

// Test_ForwardHandle_InterleavedBatchChargesEachRuleItsOwnPackets verifies
// that one batch of packets alternating between rules charges every rule
// with exactly its own packets and bytes and sends every packet out in
// the order it came.
func Test_ForwardHandle_InterleavedBatchChargesEachRuleItsOwnPackets(t *testing.T) {
	harness, _, _ := newForwardHarness(t,
		src6Rule("src6one", "2001:db8:1::/48"),
		src6Rule("src6two", "2001:db8:2::/48"),
		dst4Rule("dst4", "10.9.0.0/16"),
		dst6Rule("dst6three", "2001:db8:3::/48"),
	)

	frames := make([][]byte, 0, 12)
	want := map[string][2]uint64{}
	for idx := range 12 {
		var frame []byte
		var name string
		switch idx % 4 {
		case 0:
			name, frame = "src6one", udp6(t, 0, "2001:db8:1::1", "2001:db8:ff::1", idx%13)
		case 1:
			name, frame = "src6two", udp6(t, 0, "2001:db8:2::1", "2001:db8:ff::1", idx%11)
		case 2:
			name, frame = "dst4", icmp4(t, "172.16.0.1", "10.9.1.1", idx%7)
		default:
			name, frame = "dst6three", udp6(t, 0, "2001:db8:9::1", "2001:db8:3::1", idx%5)
		}
		frames = append(frames, frame)
		charged := want[name]
		charged[0]++
		charged[1] += uint64(len(frame))
		want[name] = charged
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output, "every packet leaves in the order it came")
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, want)
}

// Test_ForwardHandle_LongBatchOfRunsKeepsEveryPacket verifies that a
// batch longer than the handler takes at once, made of runs of one rule
// each that cross the handler batches, charges every rule with its own
// packets and bytes and keeps every packet exactly once.
func Test_ForwardHandle_LongBatchOfRunsKeepsEveryPacket(t *testing.T) {
	harness, _, _ := newForwardHarness(t,
		vlanRule("vlan", 100, 200),
		src6Rule("src6", "2001:db8:1::/48"),
		dst4Rule("dst4", "10.9.0.0/16"),
		dst6Rule("dst6", "2001:db8:3::/48"),
	)

	// Four runs, the last of the first rule again: 150 packets over
	// three handler batches.
	kinds := []struct {
		name  string
		count int
		frame func(idx int) []byte
	}{
		{"vlan", 40, func(idx int) []byte { return udp6(t, 150, "2001:db8:9::1", "2001:db8:ff::1", idx%3) }},
		{"src6", 35, func(idx int) []byte { return udp6(t, 0, "2001:db8:1::2", "2001:db8:ff::1", idx%9) }},
		{"dst4", 30, func(idx int) []byte { return icmp4(t, "172.16.0.1", "10.9.2.1", idx%7) }},
		{"vlan", 45, func(idx int) []byte { return udp6(t, 200, "2001:db8:9::1", "2001:db8:ff::1", idx%5) }},
	}
	frames := make([][]byte, 0, 150)
	want := map[string][2]uint64{}
	for _, kind := range kinds {
		for idx := range kind.count {
			frame := kind.frame(idx)
			frames = append(frames, frame)
			charged := want[kind.name]
			charged[0]++
			charged[1] += uint64(len(frame))
			want[kind.name] = charged
		}
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output, "every packet leaves once, in the order it came")
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, want)
}

// Test_ForwardHandle_LineAndFamilyRulesKeepTheFirstMatch verifies that a
// packet matching a VLAN rule and an address rule takes the rule that
// comes first, whichever of the two the address rule is.
func Test_ForwardHandle_LineAndFamilyRulesKeepTheFirstMatch(t *testing.T) {
	line := vlanRule("vlan", 100, 200)
	family := src6Rule("addr", "2001:db8::/32")
	cases := []struct {
		name  string
		rules []forwardshm.ForwardRule
		want  string
	}{
		{
			name:  "VLAN rule before address rule",
			rules: []forwardshm.ForwardRule{line, family},
			want:  "vlan",
		},
		{
			name:  "address rule before VLAN rule",
			rules: []forwardshm.ForwardRule{family, line},
			want:  "addr",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _, _ := newForwardHarness(t, tc.rules...)
			frame := udp6(t, 150, "2001:db8::1", "2001:db8::2", 0)

			result := segmentedRound(t, harness, [][]byte{frame})
			require.Equal(t, [][]byte{frame}, result.Output)

			want := map[string][2]uint64{}
			for _, name := range []string{"vlan", "addr"} {
				want[name] = [2]uint64{}
			}
			want[tc.want] = [2]uint64{1, uint64(len(frame))}
			requireRuleCounters(t, harness, mainPath, 0, want)
		})
	}
}

// Test_ForwardHandle_FirstMatchWithSharedTargets verifies that even when
// all rules send to the same output, only the first matching rule counts
// the packet. Only misses reach the rest of the chain.
func Test_ForwardHandle_FirstMatchWithSharedTargets(t *testing.T) {
	fallback := outRule("fallback")
	otherPort := outRule("other")
	otherPort.Devices = filter.Devices{{Name: "port1"}}
	lastVlan := vlanRule("last", 4095, 4095)
	all4 := src4Rule("all4", "0.0.0.0/0")
	all6 := src6Rule("all6", "::/0")
	singleVlan := all6
	singleVlan.VlanRanges = filter.VlanRanges{{From: 2048, To: 2048}}
	destination4 := dst4Rule("destination4", "192.0.2.2/32")
	destination6 := dst6Rule("destination6", "2001:db8::2/128")
	taggedDestination := destination6
	taggedDestination.VlanRanges = lastVlan.VlanRanges
	source6 := src6Rule("source6", "2001:db8::1/128")

	// Distinct frame lengths expose a swap of two winners in the byte counts.
	nonIP := arp(t, 0)
	ipv4 := icmp4(t, "192.0.2.1", "192.0.2.2", 40)
	other4 := icmp4(t, "192.0.2.1", "192.0.2.3", 48)
	ipv6 := udp6(t, 0, "2001:db8::1", "2001:db8::2", 1)
	otherSource := udp6(t, 0, "2001:db8::3", "2001:db8::2", 2)
	otherDestination := udp6(t, 0, "2001:db8::1", "2001:db8::3", 3)
	neither := udp6(t, 0, "2001:db8::3", "2001:db8::3", 4)
	middle := udp6(t, 2048, "2001:db8::1", "2001:db8::2", 5)
	tagged := udp6(t, 4095, "2001:db8::1", "2001:db8::2", 1)
	taggedMiss := udp6(t, 4095, "2001:db8::1", "2001:db8::3", 3)

	const miss = ""
	type match struct {
		frame   []byte
		counter string
	}
	cases := []struct {
		name    string
		rules   []forwardshm.ForwardRule
		packets []match
	}{
		{
			name:    "an earlier L2 rule shadows both family wildcards",
			rules:   []forwardshm.ForwardRule{fallback, all4, all6},
			packets: []match{{nonIP, "fallback"}, {ipv4, "fallback"}, {tagged, "fallback"}},
		},
		{
			name:    "every packet misses a rule for another port",
			rules:   []forwardshm.ForwardRule{otherPort},
			packets: []match{{ipv6, miss}, {nonIP, miss}, {ipv4, miss}},
		},
		{
			name:    "only the last VLAN selects a different L2 rule",
			rules:   []forwardshm.ForwardRule{lastVlan, fallback},
			packets: []match{{ipv6, "fallback"}, {tagged, "last"}, {nonIP, "fallback"}},
		},
		{
			name:    "only the IPv4 wildcard beats L2",
			rules:   []forwardshm.ForwardRule{all4, fallback},
			packets: []match{{ipv4, "all4"}, {nonIP, "fallback"}, {ipv6, "fallback"}},
		},
		{
			name:    "family wildcards beat L2 only on their own family",
			rules:   []forwardshm.ForwardRule{all4, all6, fallback},
			packets: []match{{ipv4, "all4"}, {nonIP, "fallback"}, {ipv6, "all6"}},
		},
		{
			name:    "the last VLAN takes precedence over an IPv6 wildcard",
			rules:   []forwardshm.ForwardRule{lastVlan, all6, fallback},
			packets: []match{{tagged, "last"}, {ipv6, "all6"}, {ipv4, "fallback"}},
		},
		{
			name:    "an IPv6 wildcard beats L2 on just one interior VLAN",
			rules:   []forwardshm.ForwardRule{singleVlan, fallback},
			packets: []match{{ipv6, "fallback"}, {middle, "all6"}, {tagged, "fallback"}},
		},
		{
			name:  "an IPv6 destination wins regardless of source or VLAN",
			rules: []forwardshm.ForwardRule{destination6, fallback},
			packets: []match{
				{ipv6, "destination6"}, {ipv4, "fallback"}, {otherSource, "destination6"},
				{otherDestination, "fallback"}, {nonIP, "fallback"}, {tagged, "destination6"},
			},
		},
		{
			name:    "a matching IPv6 destination loses to an earlier L2 rule",
			rules:   []forwardshm.ForwardRule{fallback, destination6},
			packets: []match{{ipv6, "fallback"}, {otherDestination, "fallback"}},
		},
		{
			name:    "one VLAN changes the IPv6 winner without changing the L2 rule",
			rules:   []forwardshm.ForwardRule{taggedDestination, fallback},
			packets: []match{{ipv6, "fallback"}, {tagged, "destination6"}, {taggedMiss, "fallback"}},
		},
		{
			name:    "an IPv4 wildcard beats the fallback of an IPv6 destination",
			rules:   []forwardshm.ForwardRule{all4, destination6, fallback},
			packets: []match{{ipv4, "all4"}, {ipv6, "destination6"}, {nonIP, "fallback"}},
		},
		{
			name:    "only the IPv6 source matters at a common destination",
			rules:   []forwardshm.ForwardRule{source6, fallback},
			packets: []match{{ipv6, "source6"}, {otherSource, "fallback"}, {otherDestination, "source6"}},
		},
		{
			name:  "one IPv6 source overrides the destination",
			rules: []forwardshm.ForwardRule{source6, destination6, fallback},
			packets: []match{
				{ipv6, "source6"}, {otherSource, "destination6"},
				{otherDestination, "source6"}, {neither, "fallback"},
			},
		},
		{
			name:    "IPv4 still needs an address when IPv6 matches every address",
			rules:   []forwardshm.ForwardRule{destination4, all6},
			packets: []match{{ipv4, "destination4"}, {ipv6, "all6"}, {other4, miss}, {nonIP, miss}},
		},
		{
			name:  "both families distinguish addresses from misses",
			rules: []forwardshm.ForwardRule{destination4, source6, destination6},
			packets: []match{
				{ipv4, "destination4"}, {ipv6, "source6"}, {other4, miss},
				{otherSource, "destination6"}, {otherDestination, "source6"}, {neither, miss}, {nonIP, miss},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness, _, _ := newForwardHarness(t, tc.rules...)
			want := map[string][2]uint64{}
			for _, rule := range tc.rules {
				want[rule.Counter] = [2]uint64{}
			}
			frames := make([][]byte, len(tc.packets))
			var unmatched, matched [][]byte
			var chainBytes uint64
			for idx, packet := range tc.packets {
				frames[idx] = packet.frame
				if packet.counter == miss {
					unmatched = append(unmatched, packet.frame)
					chainBytes += uint64(len(packet.frame))
					continue
				}
				matched = append(matched, packet.frame)
				charge := want[packet.counter]
				charge[0]++
				charge[1] += uint64(len(packet.frame))
				want[packet.counter] = charge
			}

			result := segmentedRound(t, harness, singleSegments(frames)...)
			require.Empty(t, result.Drop)
			require.Equal(t, outputByPort(unmatched, matched), result.Output)
			requireRuleCounters(t, harness, mainPath, 0, want)
			requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
				"chain": {uint64(len(unmatched)), chainBytes},
			})
			requireRuleCounters(t, harness, sinkPath, 0, map[string][2]uint64{
				"port1in": {0, 0},
			})
			output := harness.Counters(t, []zone.CounterTag{
				{Key: "device", Value: "port1"}, {Key: "kind", Value: "device"},
			}, []string{"output_rx"})
			require.Len(t, output, 1)
			require.Equal(t, uint64(len(matched)), output[0].Values[0][0])
		})
	}
}

// Test_ForwardHandle_UnmatchedAndNoModePacketsGoOnThroughTheChain verifies
// that a packet no rule matches and a packet of a rule in the no mode
// both leave the module for the next one, counted by that rule alone,
// while the packets around them take their own rules: each of the two
// ports receives its packets in the order they came.
func Test_ForwardHandle_UnmatchedAndNoModePacketsGoOnThroughTheChain(t *testing.T) {
	none := rule("none", "port1", forwardshm.ModeNone)
	none.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/48")}
	none.Dst6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	harness, _, _ := newForwardHarness(t, dst6Rule("out", "2001:db8:2::/48"), none)

	matched := udp6(t, 0, "2001:db8:9::1", "2001:db8:2::1", 3)
	inChain := udp6(t, 0, "2001:db8:1::1", "2001:db8:9::1", 5)
	unmatched := udp6(t, 0, "2001:db8:9::1", "2001:db8:9::1", 7)
	frames := [][]byte{matched, inChain, unmatched, matched}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, outputByPort(
		[][]byte{inChain, unmatched},
		[][]byte{matched, matched},
	), result.Output)
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"out":  {2, 2 * uint64(len(matched))},
		"none": {1, uint64(len(inChain))},
	})
	// The chain counts the packet of the no mode and the unmatched one.
	requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
		"chain": {2, uint64(len(inChain)) + uint64(len(unmatched))},
	})
}

// Test_ForwardHandle_ModesSendToInputOutputOrChain verifies that a rule in
// the in mode sends its packet to the input of its target, where the
// next module counts it on the worker that routes it; the out mode sends
// it out of the target without that module; and the no mode leaves it in
// the chain.
func Test_ForwardHandle_ModesSendToInputOutputOrChain(t *testing.T) {
	in := dst6Rule("in", "2001:db8:1::/48")
	in.Mode = forwardshm.ModeIn
	out := dst6Rule("out", "2001:db8:2::/48")
	none := dst6Rule("none", "2001:db8:3::/48")
	none.Mode = forwardshm.ModeNone
	harness, _, _ := newForwardHarness(t, in, out, none)

	toInput := udp6(t, 0, "2001:db8:9::1", "2001:db8:1::1", 2)
	toOutput := udp6(t, 0, "2001:db8:9::1", "2001:db8:2::1", 4)
	toChain := udp6(t, 0, "2001:db8:9::1", "2001:db8:3::1", 6)
	frames := [][]byte{toOutput, toInput, toChain}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, outputByPort(
		[][]byte{toChain},
		[][]byte{toOutput, toInput},
	), result.Output)
	require.Empty(t, result.Drop)

	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"in":   {1, uint64(len(toInput))},
		"out":  {1, uint64(len(toOutput))},
		"none": {1, uint64(len(toChain))},
	})
	// Only the packet of the in mode reaches the input of port1, on
	// the worker that routes it: the entry it lands on is the one of
	// the routing worker.
	requireRuleCounters(t, harness, sinkPath, 0, map[string][2]uint64{
		"port1in": {1, uint64(len(toInput))},
	})
	requireRuleCounters(t, harness, sinkPath, 1, map[string][2]uint64{
		"port1in": {0, 0},
	})
	// Only the packet of the no mode goes on through the chain.
	requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
		"chain": {1, uint64(len(toChain))},
	})
}

// Test_ForwardHandle_DeviceAndVlanRuleMatchOnTheirPortOnly verifies that
// one ruleset running on two ports classifies each packet with the device
// of the port it entered: a rule scoped to a VLAN and a port matches on
// that port only, on both workers.
func Test_ForwardHandle_DeviceAndVlanRuleMatchOnTheirPortOnly(t *testing.T) {
	portRule := func(port string) forwardshm.ForwardRule {
		item := rule(port+"vlan", port, forwardshm.ModeOut)
		item.Devices = filter.Devices{{Name: port}}
		item.VlanRanges = filter.VlanRanges{{From: 7, To: 7}}
		return item
	}
	rules := []forwardshm.ForwardRule{portRule("port0"), portRule("port1")}
	harness, backend, _ := newForwardHarness(t, rules...)
	// The module of port1 runs the same rules as the one of port0.
	require.NoError(t, updateForwardRules(t, harness, backend, "sink", rules))

	frame := udp6(t, 7, "2001:db8::1", "2001:db8::2", 0)
	for worker := range 2 {
		result, err := harness.SegmentedRound(worker, uint16(worker), [][]byte{frame})
		require.NoError(t, err)
		require.Equal(t, [][]byte{frame}, result.Output, "worker %d", worker)
	}

	own, other := "port0vlan", "port1vlan"
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		own:   {1, uint64(len(frame))},
		other: {0, 0},
	})
	requireRuleCounters(t, harness, sinkPath, 1, map[string][2]uint64{
		other: {1, uint64(len(frame))},
		own:   {0, 0},
	})
}

// Test_ForwardHandle_SharedRulesFollowEachDeviceAcrossUpdates verifies that
// one configuration can bypass both networks on one port and need both on
// the other. Swapping the ports must not invalidate a reader of the old rules.
func Test_ForwardHandle_SharedRulesFollowEachDeviceAcrossUpdates(t *testing.T) {
	harness, backend, _ := newForwardHarness(t, outRule("initial"))
	// Run main on both inputs, not two copies of the same rules.
	require.NoError(t, harness.UpdateFunction(cpconfig.FunctionConfig{
		Name: "func1",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name:    "chain1",
				Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: "main"}},
			},
		}},
	}))
	second := sinkPath
	second.ModuleName = "main"
	rules := func(port string) []forwardshm.ForwardRule {
		fixed := rule(port, "port0", forwardshm.ModeOut)
		fixed.Devices = filter.Devices{{Name: port}}
		return []forwardshm.ForwardRule{
			fixed, dst4Rule(port+"v4", "192.0.2.0/24"), src6Rule(port+"v6", "2001:db8::/32"),
			outRule(port + "rest"),
		}
	}
	frames := [][]byte{
		icmp4(t, "198.51.100.1", "192.0.2.1", 40),
		udp6(t, 0, "2001:db8::1", "2001:db8::2", 7),
		icmp4(t, "198.51.100.1", "192.0.3.1", 51),
		udp6(t, 0, "2001:db9::1", "2001:db8::2", 9),
	}
	egress := func(worker int) [2]uint64 {
		t.Helper()
		var totals [2]uint64
		for idx, name := range []string{"port0", "port1"} {
			output := harness.Counters(t, []zone.CounterTag{
				{Key: "device", Value: name}, {Key: "kind", Value: "device"},
			}, []string{"output_rx"})
			require.Len(t, output, 1)
			totals[idx] = output[0].Values[worker][0]
		}
		return totals
	}
	run := func(fixed int, port string) {
		t.Helper()
		for worker, path := range []zone.ModulePosition{mainPath, second} {
			output := egress(worker)
			result, err := harness.Round(worker, uint16(worker), frames...)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Equal(t, frames, result.Output)
			want := map[string][2]uint64{port: {}, port + "v4": {}, port + "v6": {}, port + "rest": {}}
			requireRuleCounters(t, harness, path, 1-worker, want)
			if worker == fixed {
				output[0] += 4
				want[port] = [2]uint64{4, uint64(len(frames[0]) + len(frames[1]) + len(frames[2]) + len(frames[3]))}
			} else {
				output[1] += 4
				want[port+"v4"] = [2]uint64{1, uint64(len(frames[0]))}
				want[port+"v6"] = [2]uint64{1, uint64(len(frames[1]))}
				want[port+"rest"] = [2]uint64{2, uint64(len(frames[2]) + len(frames[3]))}
			}
			require.Equal(t, output, egress(worker))
			requireRuleCounters(t, harness, path, worker, want)
		}
	}

	previous, err := backend.Update("main", forward.RuleSet{Compiled: rules("port0")})
	require.NoError(t, err)
	harness.RetainConfig(previous.Free)
	run(0, "port0")
	pinned, err := harness.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	snapshot := func() []zone.CounterGroup {
		t.Helper()
		groups, err := pinned.CountersByTags(
			[]zone.CounterTag{{Key: "module_name", Value: "main"}}, []string{"port0*"},
		)
		require.NoError(t, err)
		require.Len(t, groups, 2)
		return groups
	}
	before := snapshot()
	require.NoError(t, updateForwardRules(t, harness, backend, "main", rules("port1")))
	run(1, "port1")

	require.ErrorIs(t, previous.Free(), cpconfig.ErrStillReferenced)
	require.Equal(t, before, snapshot())
	pinned.Release()
	require.NoError(t, previous.Free())
}

// Test_ForwardHandle_RuleUpdateRebuildsThePortContexts verifies that an
// update of the rules takes effect on the next round: the VLAN the new
// rules dropped no longer matches and the one they added does.
func Test_ForwardHandle_RuleUpdateRebuildsThePortContexts(t *testing.T) {
	harness, backend, _ := newForwardHarness(t, vlanRule("old", 7, 7))
	oldFrame := udp6(t, 7, "2001:db8::1", "2001:db8::2", 0)
	newFrame := udp6(t, 8, "2001:db8::1", "2001:db8::2", 3)
	run := func(frame []byte) *nativetest.RoundResult {
		return segmentedRound(t, harness, [][]byte{frame})
	}

	require.Len(t, run(oldFrame).Output, 1, "the VLAN of the first rules matches")

	require.NoError(t, updateForwardRules(
		t, harness, backend, "main", []forwardshm.ForwardRule{vlanRule("new", 8, 8)},
	))
	require.Len(t, run(oldFrame).Output, 1, "an unmatched packet still leaves, through the chain")
	require.Len(t, run(newFrame).Output, 1, "the VLAN the new rules added matches")

	// The old rule counts its packet of the first round alone; the
	// frame it no longer matches went on through the chain, where tail
	// counted it.
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"old": {1, uint64(len(oldFrame))},
		"new": {1, uint64(len(newFrame))},
	})
	requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
		"chain": {1, uint64(len(oldFrame))},
	})
}

// Test_ForwardHandle_UpdatesChangeTheWinningFields verifies that a
// replacement can change which fields matter and where the packets go.
//
// The last run crosses a batch boundary on every round.
func Test_ForwardHandle_UpdatesChangeTheWinningFields(t *testing.T) {
	harness, backend, _ := newForwardHarness(t, rule("initial", "port1", forwardshm.ModeIn))
	ipv4 := icmp4(t, "192.0.2.1", "192.0.2.2", 40)
	ipv6 := udp6(t, 0, "2001:db8::1", "2001:db8::2", 1)
	frames := [][]byte{ipv4, ipv6}
	var otherBytes uint64
	for idx := range 65 {
		other := udp6(t, 7, "2001:db8::3", "2001:db8::3", idx)
		frames = append(frames, other)
		otherBytes += uint64(len(other))
	}
	all := [2]uint64{uint64(len(frames)), uint64(len(ipv4)+len(ipv6)) + otherBytes}
	run := func(want map[string][2]uint64, chain [2]uint64) {
		t.Helper()
		result := segmentedRound(t, harness, singleSegments(frames)...)
		require.Empty(t, result.Drop)
		require.Equal(t, frames, result.Output)
		requireRuleCounters(t, harness, mainPath, 0, want)
		// Only the first round visits the input of port1.
		requireRuleCounters(t, harness, sinkPath, 0, map[string][2]uint64{"port1in": all})
		requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{"chain": chain})
	}

	run(map[string][2]uint64{"initial": all}, [2]uint64{})
	require.NoError(t, updateForwardRules(t, harness, backend, "main", []forwardshm.ForwardRule{
		dst4Rule("destination4", "192.0.2.2/32"),
		src6Rule("source6", "2001:db8::1/128"),
		outRule("rest"),
	}))
	run(map[string][2]uint64{
		"destination4": {1, uint64(len(ipv4))},
		"source6":      {1, uint64(len(ipv6))},
		"rest":         {65, otherBytes},
	}, [2]uint64{})
	require.NoError(t, updateForwardRules(t, harness, backend, "main", []forwardshm.ForwardRule{
		dst6Rule("destination6", "2001:db8::2/128"),
		outRule("fallback"),
		dst6Rule("shadowed", "2001:db8::3/128"),
	}))
	run(map[string][2]uint64{
		"destination6": {1, uint64(len(ipv6))},
		"fallback":     {66, uint64(len(ipv4)) + otherBytes},
		"shadowed":     {},
	}, [2]uint64{})

	otherPort := outRule("other")
	otherPort.Devices = filter.Devices{{Name: "port1"}}
	require.NoError(t, updateForwardRules(t, harness, backend, "main", []forwardshm.ForwardRule{otherPort}))
	run(map[string][2]uint64{"other": {}}, all)
}

// Test_ForwardHandle_NonIpPacketsTakeTheLineRule verifies that a frame of
// no address family, in the middle of a batch, follows the line rules
// alone: tagged with the VLAN of a line rule it is charged to that rule
// and sent with the packets around it, untagged it goes on unmatched,
// and the packets around it take their own rules.
func Test_ForwardHandle_NonIpPacketsTakeTheLineRule(t *testing.T) {
	harness, _, _ := newForwardHarness(t, vlanRule("vlan", 100, 100), src6Rule("src6", "2001:db8:1::/48"))

	tagged := arp(t, 100)
	untagged := arp(t, 0)
	addressed := udp6(t, 0, "2001:db8:1::1", "2001:db8:9::1", 1)
	frames := [][]byte{addressed, tagged, addressed, untagged, addressed}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, outputByPort(
		[][]byte{untagged},
		[][]byte{addressed, tagged, addressed, addressed},
	), result.Output)
	require.Empty(t, result.Drop)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"vlan": {1, uint64(len(tagged))},
		"src6": {3, 3 * uint64(len(addressed))},
	})
	requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
		"chain": {1, uint64(len(untagged))},
	})
}

// Test_ForwardHandle_ZeroSourceMatchesRule verifies that a zero source
// takes its own rule and only the unmatched frame reaches the next module.
func Test_ForwardHandle_ZeroSourceMatchesRule(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		rules                   []forwardshm.ForwardRule
		bySource, byDestination []byte
		zeroSource, unmatched   []byte
	}{
		{
			name: "IPv6",
			rules: []forwardshm.ForwardRule{
				src6Rule("realSrc", "2001:db8::/32"),
				dst6Rule("realDst", "2001:db8:ff::/48"),
				src6Rule("zeroSrc", "::/8"),
			},
			bySource:      udp6(t, 0, "2001:db8::1", "2001:db8:9::1", 0),
			byDestination: udp6(t, 0, "2001:dead::1", "2001:db8:ff::2", 1),
			zeroSource:    udp6(t, 0, "::", "2001:db8:9::1", 2),
			unmatched:     udp6(t, 0, "2001:dead::1", "::", 3),
		},
		{
			name: "IPv4",
			rules: []forwardshm.ForwardRule{
				src4Rule("realSrc", "10.1.0.0/16"),
				dst4Rule("realDst", "10.2.0.0/16"),
				src4Rule("zeroSrc", "0.0.0.0/8"),
			},
			bySource:      icmp4(t, "10.1.0.1", "10.9.0.1", 0),
			byDestination: icmp4(t, "10.9.0.1", "10.2.0.1", 32),
			zeroSource:    icmp4(t, "0.0.0.0", "10.9.0.1", 40),
			unmatched:     icmp4(t, "10.9.0.1", "0.0.0.0", 48),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			harness, _, _ := newForwardHarness(t, tc.rules...)
			frames := [][]byte{tc.bySource, tc.byDestination, tc.zeroSource, tc.unmatched}
			result, err := harness.Round(0, 0, frames...)
			require.NoError(t, err)
			require.Zero(t, result.OutstandingMbufs)
			require.ElementsMatch(t, frames, result.Output)
			require.Empty(t, result.Drop)
			requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
				"realSrc": {1, uint64(len(tc.bySource))},
				"realDst": {1, uint64(len(tc.byDestination))},
				"zeroSrc": {1, uint64(len(tc.zeroSource))},
			})
			requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
				"chain": {1, uint64(len(tc.unmatched))},
			})
		})
	}
}

// Test_ForwardHandle_RunFillingABatchEndsBeforeTheRemainder verifies that
// a run filling a whole handler batch ends at its last packet: the packets
// after the batch, on the chain, follow it and none of them is taken along.
func Test_ForwardHandle_RunFillingABatchEndsBeforeTheRemainder(t *testing.T) {
	harness, _, _ := newForwardHarness(t, vlanRule("vlan", 100, 200))

	frames := make([][]byte, 0, 70)
	var routedBytes uint64
	for idx := range 64 {
		frames = append(frames, udp6(t, 150, "2001:db8:9::1", "2001:db8:ff::1", idx%3))
		routedBytes += uint64(len(frames[idx]))
	}
	var chainBytes uint64
	for idx := range 6 {
		frames = append(frames, udp6(t, 0, "2001:db8:9::1", "2001:db8:ff::1", idx%2))
		chainBytes += uint64(len(frames[64+idx]))
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Empty(t, result.Drop)
	require.Equal(t, outputByPort(frames[64:], frames[:64]), result.Output)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"vlan": {64, routedBytes},
	})
	requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
		"chain": {6, chainBytes},
	})
}

// Test_ForwardHandle_RunToAVanishedTargetIsChargedAndDropped verifies that
// a run of several packets whose target device left the configuration is
// charged to its rule and dropped whole, packet by packet in the order
// they came, between runs of several packets whose targets still route.
func Test_ForwardHandle_RunToAVanishedTargetIsChargedAndDropped(t *testing.T) {
	harness, backend, owner := newForwardHarness(t, outRule("kept"))

	gone, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{
		Name:   "gone",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "in1", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(
		owner.Instance, []*layout.CpDevice{gone}, cpconfig.WithDelivery(harness.Deliver),
	))

	vanished := dst6Rule("vanished", "2001:db8:5::/64")
	vanished.Target = "gone"
	require.NoError(t, updateForwardRules(
		t, harness, backend, "main", []forwardshm.ForwardRule{vanished, outRule("kept")},
	))
	require.NoError(t, cpconfig.DeleteDevice(
		owner.Instance, "gone", cpconfig.WithDelivery(harness.Deliver),
	))

	// Three runs: two packets kept, three vanished, two kept again.
	frames := make([][]byte, 0, 7)
	var vanishedBytes, keptBytes uint64
	for idx := range 2 {
		kept := udp6(t, 0, "2001:db8:9::1", "2001:db8:6::1", idx)
		frames = append(frames, kept)
		keptBytes += uint64(len(kept))
	}
	for idx := range 3 {
		gone := udp6(t, 0, "2001:db8:9::1", "2001:db8:5::1", idx)
		frames = append(frames, gone)
		vanishedBytes += uint64(len(gone))
	}
	for idx := range 2 {
		kept := udp6(t, 0, "2001:db8:9::1", "2001:db8:6::1", 5+idx)
		frames = append(frames, kept)
		keptBytes += uint64(len(kept))
	}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, [][]byte{frames[0], frames[1], frames[5], frames[6]}, result.Output, "the kept packets leave through port1")
	require.Equal(t, [][]byte{frames[2], frames[3], frames[4]}, result.Drop, "the packets of the vanished target drop")
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"vanished": {3, vanishedBytes},
		"kept":     {4, keptBytes},
	})
	requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
		"chain": {0, 0},
	})
}

// Test_ForwardHandle_LoopingPacketsDropOnceTheirBudgetIsSpent verifies
// that packets a rule sends back to the input they came from leave for
// the target as long as their redirect budget lasts, are charged at
// every pass, and drop on the pass that finds the budget spent, while a
// packet of another rule in the same batch leaves once.
func Test_ForwardHandle_LoopingPacketsDropOnceTheirBudgetIsSpent(t *testing.T) {
	loop := dst6Rule("loop", "2001:db8:5::/64")
	loop.Mode = forwardshm.ModeIn
	loop.Target = "port0"
	harness, _, _ := newForwardHarness(t, loop, dst6Rule("pass", "2001:db8:6::/64"))

	one := udp6(t, 0, "2001:db8:9::1", "2001:db8:5::1", 2)
	two := udp6(t, 0, "2001:db8:9::2", "2001:db8:5::2", 4)
	passing := udp6(t, 0, "2001:db8:9::3", "2001:db8:6::1", 6)
	frames := [][]byte{one, passing, two}

	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, [][]byte{passing}, result.Output, "only the passing packet leaves")
	require.ElementsMatch(t, [][]byte{one, two}, result.Drop, "the looping packets drop")
	for _, descriptor := range result.DropDescriptors {
		require.Zero(t, descriptor.RecircRemaining, "a dropped packet spent its budget")
	}

	// Every pass charges the rule: the last one finds no budget left.
	passes := uint64(forwardRecircLimit + 1)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"loop": {2 * passes, passes * uint64(len(one)+len(two))},
		"pass": {1, uint64(len(passing))},
	})
}

// newForwardBenchmark publishes one forward module on a single worker.
// All rules redirect straight to the port's empty output pipeline.
func newForwardBenchmark(b *testing.B, rules []forwardshm.ForwardRule) *nativetest.Dataplane {
	b.Helper()
	harness := nativetest.NewDataplane(b, nativetest.Config{
		Workers:     1,
		Devices:     []string{"port1"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"forward"},
	})
	owner := harness.AttachAgent(b, "forward", uint64(16*datasize.MB))
	backend := forward.NewBackend(owner, cpconfig.WithDelivery(harness.Deliver))
	require.NoError(b, updateForwardRules(b, harness, backend, "main", rules))
	harness.WireInput(b, owner, "port1", "main", []cpconfig.ChainModuleConfig{{Type: "forward", Name: "main"}})
	return harness
}

// benchmarkPackets permutes 1,024 distinct tagged 86-byte UDP frames.
// Source, destination and VLAN hits vary independently, including within
// the even and odd halves used for mixed traffic.
func benchmarkPackets(b *testing.B, ipv6 bool) []gopacket.Packet {
	b.Helper()
	const count = 1024
	packets := make([]gopacket.Packet, count)
	for idx := range packets {
		key := (idx * 405) % count
		source := 1 + (key>>8)&1
		destination := 2 + (key>>9)&1
		tag := &layers.Dot1Q{VLANIdentifier: 7}
		if key&128 != 0 {
			tag.VLANIdentifier = 4095
		}
		udp := &layers.UDP{SrcPort: 32768, DstPort: 40000}
		var header gopacket.SerializableLayer
		padding := 40
		if ipv6 {
			tag.Type = layers.EthernetTypeIPv6
			ip := &layers.IPv6{
				Version:    6,
				NextHeader: layers.IPProtocolUDP,
				HopLimit:   64,
				SrcIP:      net.ParseIP(fmt.Sprintf("2001:db8:%x::%x", source, key)),
				DstIP:      net.ParseIP(fmt.Sprintf("2001:db8:%x::%x", destination, idx)),
			}
			require.NoError(b, udp.SetNetworkLayerForChecksum(ip))
			header = ip
			padding = 20
		} else {
			tag.Type = layers.EthernetTypeIPv4
			ip := &layers.IPv4{
				Version:  4,
				TTL:      64,
				Protocol: layers.IPProtocolUDP,
				SrcIP:    net.IPv4(10, byte(source), byte(key>>8), byte(key)),
				DstIP:    net.IPv4(192, 0, byte(destination), byte(idx)),
			}
			require.NoError(b, udp.SetNetworkLayerForChecksum(ip))
			header = ip
		}
		packet, err := xpacket.LayersToPacketChecked(
			ethernet(layers.EthernetTypeDot1Q), tag, header, udp, gopacket.Payload(make([]byte, padding)),
		)
		require.NoError(b, err)
		packets[idx] = packet
	}
	return packets
}

// A benchmarkProfile counts matches per 1,024 packets of each family.
// The first rule wins the matches and the second takes the rest.
type benchmarkProfile struct {
	name         string
	rules        []forwardshm.ForwardRule
	hits4, hits6 int
}

// benchmarkProfiles covers each combination of address lookups the worker
// can skip, with a separate counter for packets that miss the first rule.
func benchmarkProfiles() []benchmarkProfile {
	destination := dst6Rule("match", "2001:db8:2::/48")
	networks6 := destination
	networks6.Src6s = src6Rule("match", "2001:db8:1::/48").Src6s
	networks4 := dst4Rule("match", "192.0.2.0/24")
	networks4.Src4s = src4Rule("match", "10.1.0.0/16").Src4s
	both := networks4
	both.Src6s, both.Dst6s = networks6.Src6s, networks6.Dst6s
	fallback := outRule("fallback")
	return []benchmarkProfile{
		{"constant", []forwardshm.ForwardRule{outRule("match"), fallback}, 1024, 1024},
		{"vlan", []forwardshm.ForwardRule{vlanRule("match", 4095, 4095), fallback}, 512, 512},
		{"family", []forwardshm.ForwardRule{src6Rule("match", "::/0"), fallback}, 0, 1024},
		{"destination6", []forwardshm.ForwardRule{destination, fallback}, 0, 512},
		{"networks4", []forwardshm.ForwardRule{networks4, fallback}, 256, 0},
		{"networks6", []forwardshm.ForwardRule{networks6, fallback}, 0, 256},
		{"both", []forwardshm.ForwardRule{both, fallback}, 256, 256},
	}
}

// Benchmark_ForwardHandle measures one worker processing 1,024 packets per
// iteration in bursts of 32, including routing and descriptor recycling.
// Configuration, packet preparation and counter reads are outside the timer.
func Benchmark_ForwardHandle(b *testing.B) {
	ipv4 := benchmarkPackets(b, false)
	ipv6 := benchmarkPackets(b, true)
	mixed := make([]gopacket.Packet, len(ipv4))
	for idx := range mixed {
		if idx%2 == 0 {
			mixed[idx] = ipv4[idx]
		} else {
			mixed[idx] = ipv6[idx]
		}
	}
	position := zone.ModulePosition{
		Device: "port1", Pipeline: "main", Function: "main", Chain: "main_chain",
		ModuleType: "forward", ModuleName: "main",
	}
	for _, profile := range benchmarkProfiles() {
		for _, tc := range []struct {
			name    string
			packets []gopacket.Packet
			hits    int
		}{
			{"ipv4", ipv4, profile.hits4},
			{"ipv6", ipv6, profile.hits6},
			{"mixed", mixed, (profile.hits4 + profile.hits6) / 2},
		} {
			b.Run(profile.name+"/"+tc.name, func(b *testing.B) {
				harness := newForwardBenchmark(b, profile.rules)
				harness.Bench(b, tc.packets, nativetest.BenchConfig{BurstSize: 32})

				total := uint64(b.N) * uint64(len(tc.packets))
				hits := uint64(b.N) * uint64(tc.hits)
				harness.RequireModuleCounter(b, position, "match", hits, hits*86)
				harness.RequireModuleCounter(b, position, "fallback", total-hits, (total-hits)*86)
				output := harness.Counters(b, []zone.CounterTag{
					{Key: "kind", Value: "device"}, {Key: "device", Value: "port1"},
				}, []string{"output_rx"})
				require.Equal(b, total, nativetest.SingleValueCounters(output)["output_rx"])
			})
		}
	}
}
