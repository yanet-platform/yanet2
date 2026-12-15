//go:build linux && (amd64 || arm64)

package mirrorshm_test

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorshm"
)

// devices are the devices of the test dataplane, in index order.
var devices = []string{"port0", "port1", "port2"}

// mirrorDataplane is a dataplane whose device port0 runs the
// configuration mirror0 of the agent "owner" on its input.
type mirrorDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newMirrorDataplane returns a one-worker dataplane with the agent
// "owner" attached and its devices port0, port1 and port2, and nothing
// published.
func newMirrorDataplane(t testing.TB) *mirrorDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     devices,
		Modules:     []string{"mirror"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(32*datasize.MB))
	require.NoError(t, err)
	return &mirrorDataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the dataplane's
// worker.
func (m *mirrorDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publishTopology publishes the devices: port0 runs mirror0 on its input,
// every other entry runs an empty pipeline of its own.
func (m *mirrorDataplane) publishTopology(t *testing.T) {
	t.Helper()
	instance := m.Instance()
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "mirror",
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: "mirror", Modules: []cpconfig.ChainModuleConfig{{Type: "mirror", Name: "mirror0"}}},
			Weight: 1,
		}},
	}}, m.deliver()))
	pipelines := []cpconfig.PipelineConfig{{Name: "mirror", Functions: []string{"mirror"}}}
	for _, name := range devices {
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: name + "_in"}, cpconfig.PipelineConfig{Name: name + "_out"})
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, pipelines, m.deliver()))
	var published []*layout.CpDevice
	for _, name := range devices {
		input := name + "_in"
		if name == "port0" {
			input = "mirror"
		}
		device, err := cpconfig.NewPlainDevice(m.owner, cpconfig.DeviceConfig{
			Name:   name,
			Input:  []cpconfig.DevicePipelineConfig{{Name: input, Weight: 1}},
			Output: []cpconfig.DevicePipelineConfig{{Name: name + "_out", Weight: 1}},
		})
		require.NoError(t, err)
		published = append(published, device)
	}
	require.NoError(t, cpconfig.UpdateDevices(instance, published, m.deliver()))
}

// counts returns the packets every counter of the tags counted in the
// published generation, by counter name, summed over the storages and
// the workers.
func (m *mirrorDataplane) counts(t *testing.T, tags ...zone.CounterTag) map[string]uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters(tags)
	require.NoError(t, err)
	out := map[string]uint64{}
	for _, group := range groups {
		for _, counter := range group.Counters {
			for _, values := range counter.Values {
				out[counter.Name] += values[0]
			}
		}
	}
	return out
}

// ruleCounts returns the packets the rule counters of mirror0 counted, by
// counter name.
func (m *mirrorDataplane) ruleCounts(t *testing.T) map[string]uint64 {
	t.Helper()
	counts := m.counts(t, zone.CounterTag{Key: "module_name", Value: "mirror0"})
	out := map[string]uint64{}
	for _, rule := range mixedRules() {
		out[rule.Counter] = counts[rule.Counter]
	}
	return out
}

// entryCounts returns the packets each device's input and output entries
// received, keyed "<device> input" and "<device> output".
func (m *mirrorDataplane) entryCounts(t *testing.T) map[string]uint64 {
	t.Helper()
	out := map[string]uint64{}
	for _, name := range devices {
		counts := m.counts(t, zone.CounterTag{Key: "device", Value: name}, zone.CounterTag{Key: "kind", Value: "device"})
		out[name+" input"] = counts["input_rx"]
		out[name+" output"] = counts["output_rx"]
	}
	return out
}

// ethernet returns the Ethernet header of a frame carrying the type.
func ethernet(etherType layers.EthernetType) *layers.Ethernet {
	return &layers.Ethernet{
		SrcMAC:       net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff},
		DstMAC:       net.HardwareAddr{0x11, 0x22, 0x33, 0x44, 0x55, 0x66},
		EthernetType: etherType,
	}
}

// serialize returns the bytes of the layers, with their lengths and
// checksums computed.
func serialize(t *testing.T, frame ...gopacket.SerializableLayer) []byte {
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, frame...))
	return buffer.Bytes()
}

// udp4 returns an untagged IPv4 UDP datagram between the addresses.
func udp4(t *testing.T, src, dst string) []byte {
	ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: 1000, DstPort: 2000}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(layers.EthernetTypeIPv4), ip, udp, gopacket.Payload("datagram"))
}

// udp6 returns an untagged IPv6 UDP datagram between the addresses.
func udp6(t *testing.T, src, dst string) []byte {
	ip := &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: 1000, DstPort: 2000}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	return serialize(t, ethernet(layers.EthernetTypeIPv6), ip, udp, gopacket.Payload("datagram"))
}

// tagged4 returns an IPv4 UDP datagram between the addresses tagged with
// the VLAN.
func tagged4(t *testing.T, vlan uint16, src, dst string) []byte {
	ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: 1000, DstPort: 2000}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	tag := &layers.Dot1Q{VLANIdentifier: vlan, Type: layers.EthernetTypeIPv4}
	return serialize(t, ethernet(layers.EthernetTypeDot1Q), tag, ip, udp, gopacket.Payload("datagram"))
}

// Test_NewConfig_DataplaneMirrorsByRules verifies that the dataplane runs
// a configuration Go built as its rules say: the first rule a packet
// matches counts it and sends a copy to its target's output in the out
// mode and to its target's input in the in mode, and none in no mode; a
// packet no rule matches counts nowhere.
//
// The l2 rule matches by device and VLAN, the others by the devices and
// networks of their family; the rule with a network on one side only
// matches nothing.
func Test_NewConfig_DataplaneMirrorsByRules(t *testing.T) {
	dataplane := newMirrorDataplane(t)
	module, err := mirrorshm.NewConfig(dataplane.owner, "mirror0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	cases := []struct {
		name    string
		frame   []byte
		counter string
		entry   string
	}{
		{"tagged packet of the l2 rule's VLAN", tagged4(t, 150, "172.16.0.1", "198.51.100.1"), "vlan", "port1 output"},
		{"ipv4 from a client to a server", udp4(t, "10.1.1.1", "192.0.2.10"), "web", "port1 input"},
		{"ipv4 from elsewhere to a server", udp4(t, "172.16.0.1", "192.0.2.10"), "web", ""},
		{"ipv6 from a client to a server", udp6(t, "2001:db8:1::1", "2001:db8:2::1"), "web6", "port1 output"},
		{"ipv4 between clients", udp4(t, "10.1.1.1", "10.2.2.2"), "tunnels", "port2 output"},
		{"ipv6 from anywhere to a client", udp6(t, "2001:db8:9::1", "2001:db8:1::1"), "tunnels", "port2 output"},
		{"ipv4 to a client from elsewhere", udp4(t, "172.16.0.1", "10.0.0.1"), "", ""},
		{"tagged packet of another VLAN", tagged4(t, 200, "172.16.0.1", "198.51.100.1"), "", ""},
		{"ipv6 from a client to elsewhere", udp6(t, "2001:db8:1::1", "2001:db8:9::1"), "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rules := dataplane.ruleCounts(t)
			entries := dataplane.entryCounts(t)

			result, err := dataplane.Round(0, 0, tc.frame)

			require.NoError(t, err)
			var copies [][]byte
			if strings.HasSuffix(tc.entry, " output") {
				copies = append(copies, tc.frame)
			}
			require.ElementsMatch(t, copies, result.Output, "the copies put out")
			if tc.counter != "" {
				rules[tc.counter]++
			}
			require.Equal(t, rules, dataplane.ruleCounts(t), "the rule counters")
			entries["port0 input"]++
			if tc.entry != "" {
				entries[tc.entry]++
			}
			require.Equal(t, entries, dataplane.entryCounts(t), "the device entries")
		})
	}
}

// ruleCountsByName returns the packet counts of the named rule counters in
// the published generation.
func (m *mirrorDataplane) ruleCountsByName(t *testing.T, names ...string) map[string]uint64 {
	t.Helper()
	counts := m.counts(t, zone.CounterTag{Key: "module_name", Value: "mirror0"})
	out := map[string]uint64{}
	for _, name := range names {
		out[name] = counts[name]
	}
	return out
}

// segmentedFrame splits a frame into two segments at the given head length,
// or keeps it whole when the cut reaches the end.
func segmentedFrame(frame []byte, head int) [][]byte {
	if head == len(frame) {
		return [][]byte{frame}
	}
	return [][]byte{frame[:head], frame[head:]}
}

// Test_NewConfig_DataplaneChainedIPv4HeaderAbsentAddressesClassifyAsZero
// verifies that an IPv4 packet whose addresses lie past the head segment is
// classified with zero addresses in their place.
//
// A packet matches its real source while the source fits in the head segment,
// matches the zero-source rule once the source crosses into the second
// segment, and matches no destination rule once the destination crosses out of
// the head segment.
func Test_NewConfig_DataplaneChainedIPv4HeaderAbsentAddressesClassifyAsZero(t *testing.T) {
	dataplane := newMirrorDataplane(t)
	rules := []mirrorshm.MirrorRule{
		{
			Target: "port0", Mode: mirrorshm.ModeNone, Counter: "realSrc",
			Src4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.1.0.0/16")},
			Dst4s: any4,
		},
		{
			Target: "port0", Mode: mirrorshm.ModeNone, Counter: "realDst",
			Src4s: any4,
			Dst4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.2.0.0/16")},
		},
		{
			Target: "port0", Mode: mirrorshm.ModeNone, Counter: "zeroSrc",
			Src4s: []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("0.0.0.0/8")},
			Dst4s: any4,
		},
	}
	module, err := mirrorshm.NewConfig(dataplane.owner, "mirror0", rules)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	bySource := udp4(t, "10.1.0.1", "10.9.0.1")
	byDestination := udp4(t, "10.9.0.1", "10.2.0.1")
	const (
		// Before both IPv4 addresses.
		bothAbsent = 14 + 12
		// One byte short of the source address: its last byte lies in
		// the second segment.
		sourceCut = 14 + 15
		// After the IPv4 source address: the destination sits in the second
		// segment.
		destinationAbsent = 14 + 16
		// One byte short of the destination address: its last byte lies
		// in the second segment.
		destinationCut = 14 + 19
	)

	cases := []struct {
		name    string
		frame   []byte
		head    int
		counter string
	}{
		{"whole frame matches source", bySource, len(bySource), "realSrc"},
		{"destination in second segment still matches source", bySource, destinationAbsent, "realSrc"},
		{"source cut across segments classifies as zero", bySource, sourceCut, "zeroSrc"},
		{"both addresses in second segment classify as zero", bySource, bothAbsent, "zeroSrc"},
		{"whole frame matches destination", byDestination, len(byDestination), "realDst"},
		{"destination cut across segments matches no rule", byDestination, destinationCut, ""},
		{"destination in second segment matches no rule", byDestination, destinationAbsent, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counts := dataplane.ruleCountsByName(t, "realSrc", "realDst", "zeroSrc")

			result, err := dataplane.SegmentedRound(0, 0, segmentedFrame(tc.frame, tc.head))

			require.NoError(t, err)
			require.Zero(t, result.OutstandingMbufs, "every mbuf is released")
			if tc.counter != "" {
				counts[tc.counter]++
			}
			require.Equal(t, counts, dataplane.ruleCountsByName(t, "realSrc", "realDst", "zeroSrc"))
		})
	}
}

// Test_NewConfig_DataplaneChainedIPv6HeaderAbsentAddressesClassifyAsZero
// verifies that an IPv6 packet whose addresses lie past the head segment is
// classified with zero addresses in their place.
//
// A packet matches its real source while the source fits in the head segment,
// matches the zero-source rule once the source crosses into the second
// segment, and matches no destination rule once the destination crosses out of
// the head segment.
func Test_NewConfig_DataplaneChainedIPv6HeaderAbsentAddressesClassifyAsZero(t *testing.T) {
	dataplane := newMirrorDataplane(t)
	rules := []mirrorshm.MirrorRule{
		{
			Target: "port0", Mode: mirrorshm.ModeNone, Counter: "realSrc",
			Src6s: clients6,
			Dst6s: any6,
		},
		{
			Target: "port0", Mode: mirrorshm.ModeNone, Counter: "realDst",
			Src6s: any6,
			Dst6s: servers6,
		},
		{
			Target: "port0", Mode: mirrorshm.ModeNone, Counter: "zeroSrc",
			Src6s: []xnetip.BiContiguous{xnetip.MustParseBiContiguous("::/8")},
			Dst6s: any6,
		},
	}
	module, err := mirrorshm.NewConfig(dataplane.owner, "mirror0", rules)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	bySource := udp6(t, "2001:db8:1::1", "2001:db8:9::1")
	byDestination := udp6(t, "2001:dead::1", "2001:db8:2::2")
	const (
		// Before both IPv6 addresses.
		bothAbsent = 14 + 8
		// One byte short of the source address: its last byte lies in
		// the second segment.
		sourceCut = 14 + 23
		// After the IPv6 source address: the destination sits in the second
		// segment.
		destinationAbsent = 14 + 24
		// One byte short of the destination address: its last byte lies
		// in the second segment.
		destinationCut = 14 + 39
	)

	cases := []struct {
		name    string
		frame   []byte
		head    int
		counter string
	}{
		{"whole frame matches source", bySource, len(bySource), "realSrc"},
		{"destination in second segment still matches source", bySource, destinationAbsent, "realSrc"},
		{"source cut across segments classifies as zero", bySource, sourceCut, "zeroSrc"},
		{"both addresses in second segment classify as zero", bySource, bothAbsent, "zeroSrc"},
		{"whole frame matches destination", byDestination, len(byDestination), "realDst"},
		{"destination cut across segments matches no rule", byDestination, destinationCut, ""},
		{"destination in second segment matches no rule", byDestination, destinationAbsent, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counts := dataplane.ruleCountsByName(t, "realSrc", "realDst", "zeroSrc")

			result, err := dataplane.SegmentedRound(0, 0, segmentedFrame(tc.frame, tc.head))

			require.NoError(t, err)
			require.Zero(t, result.OutstandingMbufs, "every mbuf is released")
			if tc.counter != "" {
				counts[tc.counter]++
			}
			require.Equal(t, counts, dataplane.ruleCountsByName(t, "realSrc", "realDst", "zeroSrc"))
		})
	}
}

// benchmarkRules returns that many rules over distinct IPv4 and IPv6
// networks and VLAN ranges, a quarter of them l2 rules of a device,
// ending with a catch-all.
func benchmarkRules(count int) []mirrorshm.MirrorRule {
	rules := make([]mirrorshm.MirrorRule, 0, count)
	for idx := range count - 1 {
		rule := mirrorshm.MirrorRule{
			Target:  devices[idx%len(devices)],
			Mode:    mirrorshm.MirrorMode(idx % 3),
			Counter: fmt.Sprintf("rule%d", idx%64),
		}
		if idx%4 == 0 {
			rule.Devices = filter.Devices{{Name: devices[idx%len(devices)]}}
			rule.VlanRanges = filter.VlanRanges{{From: uint16(idx % 4096), To: uint16(idx%4096 + 16)}}
		} else {
			rule.Src4s = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(fmt.Sprintf("10.%d.%d.0/24", idx/256%256, idx%256))}
			rule.Dst4s = servers4
			rule.Src6s = []xnetip.BiContiguous{xnetip.MustParseBiContiguous(fmt.Sprintf("2001:db8:%x::/48", idx))}
			rule.Dst6s = servers6
		}
		rules = append(rules, rule)
	}
	return append(rules, mirrorshm.MirrorRule{Target: "port0", Counter: "rest", Src4s: any4, Dst4s: any4, Src6s: any6, Dst6s: any6})
}

// Benchmark_NewConfig measures building a mirror configuration of 1,024
// rules; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	rules := benchmarkRules(1024)
	owner := newOwner()
	for b.Loop() {
		module, err := mirrorshm.NewConfig(owner, "mirror0", rules)
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, mirrorshm.FreeConfig(module))
		b.StartTimer()
	}
}

// Benchmark_UpdateModules measures building a mirror configuration of
// 1,024 rules and publishing it through the dataplane helper's worker.
//
// The configuration each publication replaced is freed outside the
// measurement, so the agent's memory lasts the run, and the one published
// last is deleted and freed after it.
func Benchmark_UpdateModules(b *testing.B) {
	b.ReportAllocs()
	rules := benchmarkRules(1024)
	dataplane := newMirrorDataplane(b)
	instance := dataplane.Instance()
	var replaced *layout.CpModule
	for b.Loop() {
		module, err := mirrorshm.NewConfig(dataplane.owner, "mirror0", rules)
		require.NoError(b, err)
		require.NoError(b, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))
		b.StopTimer()
		if replaced != nil {
			require.NoError(b, mirrorshm.FreeConfig(replaced))
		}
		replaced = module
		b.StartTimer()
	}
	require.NoError(b, cpconfig.DeleteModule(instance, "mirror", "mirror0", dataplane.deliver()))
	require.NoError(b, mirrorshm.FreeConfig(replaced))
}
