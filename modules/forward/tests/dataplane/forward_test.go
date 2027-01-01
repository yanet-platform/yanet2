// Package forward_test drives the forward dataplane handler through the
// shared dataplane harness.
//
// A handler works through its input batch by batch and places every run
// of packets that matched the same rule in one step: the scenarios pin
// that each rule is charged with exactly its own packets and bytes
// whatever their order in the batch, that a front of any size around
// the handler batch keeps its order and its totals, that the first
// matching rule wins between the line and the family rules, that each
// mode sends its packets to the input of the target, to its output or
// on through the chain, that the line rule of a port resolves from the
// context of that port afresh after a rule update, that a run ends
// where its target has gone, and that a zero source can match a rule.
package forward_test

import (
	"net"
	"slices"
	"syscall"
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
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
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
	t *testing.T,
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

// charged returns the packets and bytes the frames add to a counter.
func charged(frames ...[]byte) [2]uint64 {
	var packets, bytes uint64
	for _, frame := range frames {
		packets++
		bytes += uint64(len(frame))
	}
	return [2]uint64{packets, bytes}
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

// Test_ForwardHandle_BatchBoundariesKeepOrderAndTotals verifies that a front
// of any size around the handler batch sends every packet where its own rule
// says, each destination receiving its packets in the order they came, and
// that every rule and the module count exactly their packets and bytes,
// whether the decision changes where a batch ends or a run of one decision
// crosses it.
func Test_ForwardHandle_BatchBoundariesKeepOrderAndTotals(t *testing.T) {
	out := dst6Rule("out", "2001:db8:1::/48")
	in := dst6Rule("in", "2001:db8:2::/48")
	in.Mode = forwardshm.ModeIn
	none := dst4Rule("none", "10.9.0.0/16")
	none.Mode = forwardshm.ModeNone

	kinds := []struct {
		rule  string
		frame func(pad int) []byte
	}{
		{"out", func(pad int) []byte { return udp6(t, 0, "2001:db8:9::1", "2001:db8:1::1", pad) }},
		{"in", func(pad int) []byte { return udp6(t, 0, "2001:db8:9::1", "2001:db8:2::1", pad) }},
		{"none", func(pad int) []byte { return icmp4(t, "172.16.0.1", "10.9.1.1", pad) }},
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
			harness, _, _ := newForwardHarness(t, out, in, none)

			// The padding tells every packet of a kind from the others.
			var frames [][]byte
			taken := map[string][][]byte{}
			for idx := range tc.count {
				kind := kinds[idx/tc.run%len(kinds)]
				frame := kind.frame(idx)
				frames = append(frames, frame)
				taken[kind.rule] = append(taken[kind.rule], frame)
			}

			// A stage runs the chain even when nothing was received.
			result, err := harness.RunStage(nativetest.Stage{}, frames...)
			require.NoError(t, err)
			require.Empty(t, result.Drop)

			// The chain ends at port0. Port1 sends what came straight
			// to its output before what passed through its input.
			rescheduled := slices.Concat(taken["out"], taken["in"])
			require.Equal(
				t, slices.Concat(taken["none"], rescheduled), result.Output,
				"every destination receives its packets in the order they came",
			)
			requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
				"out":        charged(taken["out"]...),
				"in":         charged(taken["in"]...),
				"none":       charged(taken["none"]...),
				"rx":         charged(frames...),
				"tx":         charged(taken["none"]...),
				"reschedule": charged(rescheduled...),
				"drop":       {},
			})
			requireRuleCounters(t, harness, tailPath, 0, map[string][2]uint64{
				"chain": charged(taken["none"]...),
			})
			requireRuleCounters(t, harness, sinkPath, 0, map[string][2]uint64{
				"port1in": charged(taken["in"]...),
			})
		})
	}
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

// Test_ForwardHandle_FamilySpecificWinners verifies that a wildcard IPv4
// winner leaves an earlier IPv6 exception and the non-IP fallback intact.
func Test_ForwardHandle_FamilySpecificWinners(t *testing.T) {
	harness, _, _ := newForwardHarness(t,
		src6Rule("exception", "2001:db8:1::/48"),
		src4Rule("ipv4", "0.0.0.0/0"),
		outRule("fallback"),
		dst4Rule("shadowed", "192.0.2.0/24"),
	)
	ipv4 := icmp4(t, "10.0.0.1", "192.0.2.1", 1)
	exception := udp6(t, 0, "2001:db8:1::1", "2001:db8::1", 2)
	other := udp6(t, 0, "2001:db8:2::1", "2001:db8::1", 3)
	request := arp(t, 0)
	frames := [][]byte{other, ipv4, exception, request, ipv4, other}
	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"exception": {1, uint64(len(exception))},
		"ipv4":      {2, uint64(2 * len(ipv4))},
		"fallback":  {3, uint64(2*len(other) + len(request))},
		"shadowed":  {},
	})
}

// Test_ForwardHandle_ManyVlanClasses verifies that many distinct VLAN
// classes resolve both the exception and the line rule.
func Test_ForwardHandle_ManyVlanClasses(t *testing.T) {
	rules := []forwardshm.ForwardRule{src6Rule("exception", "2001:db8:1::/48")}
	var frames [][]byte
	var fallbackBytes, exceptionBytes uint64
	for vlan := uint16(1); vlan <= 150; vlan++ {
		rules = append(rules, vlanRule("fallback", vlan, vlan))
		fallback := udp6(t, vlan, "2001:db8:2::1", "2001:db8::1", 1)
		exception := udp6(t, vlan, "2001:db8:1::1", "2001:db8::1", 2)
		frames = append(frames, fallback, exception)
		fallbackBytes += uint64(len(fallback))
		exceptionBytes += uint64(len(exception))
	}
	harness, _, _ := newForwardHarness(t, rules...)
	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"exception": {150, exceptionBytes},
		"fallback":  {150, fallbackBytes},
	})
}

// Test_ForwardHandle_AlternatingVlanDecisions verifies that alternating
// terminal and unresolved VLANs preserve packet order and rule counters.
func Test_ForwardHandle_AlternatingVlanDecisions(t *testing.T) {
	exception := src6Rule("exception", "2001:db8:1::/48")
	exception.VlanRanges = nil
	for vlan := uint16(2); vlan <= 300; vlan += 2 {
		exception.VlanRanges = append(exception.VlanRanges, filter.VlanRange{From: vlan, To: vlan})
	}
	rules := []forwardshm.ForwardRule{exception}
	var frames [][]byte
	var hitBytes, fallbackBytes uint64
	for vlan := uint16(1); vlan <= 300; vlan++ {
		rules = append(rules, vlanRule("fallback", vlan, vlan))
		frame := udp6(t, vlan, "2001:db8:1::1", "2001:db8::1", 1+int(vlan%2))
		frames = append(frames, frame)
		if vlan%2 == 0 {
			hitBytes += uint64(len(frame))
		} else {
			fallbackBytes += uint64(len(frame))
		}
	}
	harness, _, _ := newForwardHarness(t, rules...)
	result := segmentedRound(t, harness, singleSegments(frames)...)
	require.Equal(t, frames, result.Output)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{
		"exception": {150, hitBytes},
		"fallback":  {150, fallbackBytes},
	})
}

// Test_ForwardHandle_DestinationArena verifies that a failed preparation
// keeps the active rules and that replacing a generation frees its destinations.
func Test_ForwardHandle_DestinationArena(t *testing.T) {
	harness, backend, owner := newForwardHarness(t, outRule("original"))
	arena := &owner.Instance.Dp.MemoryContext
	live := func() uint64 { return arena.BallocSize - arena.BfreeSize }
	before := live()
	replace := func(name string) error {
		return updateForwardRules(t, harness, backend, "main", []forwardshm.ForwardRule{outRule(name)})
	}

	// Leave space for one context so a later failure must unwind it.
	func() {
		allocator := arena.BlockAllocator.Get()
		const single = 32
		reserved := shmalloc.Alloc(allocator, single)
		require.NotNil(t, reserved)
		for size := uintptr(datasize.MB); size >= single; size /= 2 {
			for {
				block := shmalloc.Alloc(allocator, size)
				if block == nil {
					break
				}
				defer shmalloc.Free(allocator, block, size)
			}
		}
		shmalloc.Free(allocator, reserved, single)
		allocated := arena.BallocCount
		err := replace("refused")
		var refusal *cpconfig.PrepareError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, "forward", refusal.Type)
		require.ErrorIs(t, err, syscall.ENOMEM)
		require.Greater(t, arena.BallocCount, allocated)
		require.Equal(t, before, live())
	}()

	frame := udp6(t, 7, "2001:db8::1", "2001:db8::2", 0)
	result := segmentedRound(t, harness, [][]byte{frame})
	require.Equal(t, [][]byte{frame}, result.Output)
	requireRuleCounters(t, harness, mainPath, 0, map[string][2]uint64{"original": {1, uint64(len(frame))}})
	require.NoError(t, replace("new"))
	require.Equal(t, before, live())
}
