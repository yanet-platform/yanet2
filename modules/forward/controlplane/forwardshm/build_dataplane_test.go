//go:build linux && (amd64 || arm64)

package forwardshm_test

import (
	"fmt"
	"net"
	"syscall"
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
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// devices are the devices of the test dataplane, in index order.
var devices = []string{"port0", "port1", "port2"}

// forwardDataplane is a dataplane whose device port0 runs the
// configuration forward0 of the agent "owner" on its input.
type forwardDataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newForwardDataplane returns a one-worker dataplane with the agent
// "owner" attached and its devices port0, port1 and port2, and nothing
// published.
func newForwardDataplane(t testing.TB) *forwardDataplane {
	t.Helper()
	return newForwardDataplaneWithMemory(t, 32*datasize.MB)
}

// newForwardDataplaneWithMemory reserves the requested space for the owner.
func newForwardDataplaneWithMemory(t testing.TB, size datasize.ByteSize) *forwardDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(96*datasize.MB + size),
		Devices:     devices,
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(size))
	require.NoError(t, err)
	return &forwardDataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the dataplane's
// worker.
func (m *forwardDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publishTopology publishes the devices: port0 runs forward0 on its input,
// every other entry runs an empty pipeline of its own.
func (m *forwardDataplane) publishTopology(t *testing.T) {
	t.Helper()
	instance := m.Instance()
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "forward",
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: "forward", Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: "forward0"}}},
			Weight: 1,
		}},
	}}, m.deliver()))
	pipelines := []cpconfig.PipelineConfig{{Name: "forward", Functions: []string{"forward"}}}
	for _, name := range devices {
		pipelines = append(pipelines, cpconfig.PipelineConfig{Name: name + "_in"}, cpconfig.PipelineConfig{Name: name + "_out"})
	}
	require.NoError(t, cpconfig.UpdatePipelines(instance, pipelines, m.deliver()))
	var published []*layout.CpDevice
	for _, name := range devices {
		input := name + "_in"
		if name == "port0" {
			input = "forward"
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
func (m *forwardDataplane) counts(t *testing.T, tags ...zone.CounterTag) map[string]uint64 {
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

// ruleCounts returns the packets the rule counters of forward0 counted, by
// counter name.
func (m *forwardDataplane) ruleCounts(t *testing.T) map[string]uint64 {
	t.Helper()
	counts := m.counts(t, zone.CounterTag{Key: "module_name", Value: "forward0"})
	out := map[string]uint64{}
	for _, rule := range mixedRules() {
		out[rule.Counter] = counts[rule.Counter]
	}
	return out
}

// entryCounts returns the packets each device's input and output entries
// received, keyed "<device> input" and "<device> output".
func (m *forwardDataplane) entryCounts(t *testing.T) map[string]uint64 {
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

// Test_NewConfig_DataplaneForwardsByRules verifies that the dataplane runs
// a configuration Go built as its rules say: the first rule a packet
// matches counts it and sends it to its target's output in the out mode,
// to its target's input in the in mode, and on through the chain in no
// mode; a packet no rule matches counts nowhere and moves to no device.
//
// The l2 rule matches by device and VLAN, the others by the networks of
// their family; the rule with a network on one side only matches nothing.
func Test_NewConfig_DataplaneForwardsByRules(t *testing.T) {
	dataplane := newForwardDataplane(t)
	// A rule with no VLANs must never shadow a subsequent match.
	rules := append([]forwardshm.ForwardRule{{Target: "port1", Mode: forwardshm.ModeOut, Counter: "empty-vlan"}}, mixedRules()...)
	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", rules)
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

			_, err := dataplane.Round(0, 0, tc.frame)

			require.NoError(t, err)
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

// Test_NewConfig_IPv6HostPages verifies that the worker distinguishes
// hosts on both sides of a page boundary from other addresses in the row.
func Test_NewConfig_IPv6HostPages(t *testing.T) {
	dataplane := newForwardDataplane(t)
	rules := make([]forwardshm.ForwardRule, 257)
	for idx := range rules {
		prefix := fmt.Sprintf("2001:db8:%x::%x/128", idx, idx)
		rules[idx] = forwardshm.ForwardRule{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous(prefix)},
			Dst6s:      any6,
			Target:     "port1",
			Mode:       forwardshm.ModeOut,
			Counter:    fmt.Sprintf("host%d", idx),
		}
	}
	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", rules)
	require.NoError(t, err)
	require.NotZero(t, configOf(module).ClassifierNet6.SrcAttr.PageCount)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	want := map[string]uint64{}
	for _, host := range []int{0, 126, 127, 128, 255, 256} {
		for _, low := range []int{host, host + 1} {
			source := fmt.Sprintf("2001:db8:%x::%x", host, low)
			_, err := dataplane.Round(0, 0, udp6(t, source, "2001:db8:ffff::1"))
			require.NoError(t, err)
			if low == host {
				want[rules[host].Counter]++
			}
		}
	}
	counts := dataplane.counts(t, zone.CounterTag{Key: "module_name", Value: "forward0"})
	for _, rule := range rules {
		require.Equal(t, want[rule.Counter], counts[rule.Counter], rule.Counter)
	}
}

// Test_NewConfig_WideIPv6Pages verifies that the worker keeps the high
// bits of both a page number and the class it selects.
func Test_NewConfig_WideIPv6Pages(t *testing.T) {
	dataplane := newForwardDataplaneWithMemory(t, 96*datasize.MB)
	rules := make([]forwardshm.ForwardRule, 1<<16)
	for idx := range rules {
		prefix := fmt.Sprintf("2001:db8:0:%x::1/128", idx)
		rules[idx] = forwardshm.ForwardRule{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Src6s:      []xnetip.BiContiguous{xnetip.MustParseBiContiguous(prefix)},
			Dst6s:      any6,
			Target:     "port1",
			Mode:       forwardshm.ModeOut,
			Counter:    "other",
		}
	}
	// Each first page holds a different class. The extra columns make
	// the second pages of the other rows share a page of misses.
	for low := range 192 {
		prefix := fmt.Sprintf("2001:db8:1::%x/128", low)
		rules[0].Src6s = append(rules[0].Src6s, xnetip.MustParseBiContiguous(prefix))
	}
	rules[len(rules)-1].Counter = "last"
	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", rules)
	require.NoError(t, err)
	source := &configOf(module).ClassifierNet6.SrcAttr
	require.EqualValues(t, 1, source.WidePages)
	require.EqualValues(t, 1, source.WideClasses)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	for _, source := range []string{"2001:db8::1", "2001:db8:0:ffff::1", "2001:db8:0:ffff::2"} {
		_, err := dataplane.Round(0, 0, udp6(t, source, "2001:db8:ffff::1"))
		require.NoError(t, err)
	}
	counts := dataplane.counts(t, zone.CounterTag{Key: "module_name", Value: "forward0"})
	require.EqualValues(t, 1, counts["last"])
	require.EqualValues(t, 1, counts["other"])
}

// Test_UpdateModules_RefusesInvalidIPv6Index verifies that a root asking
// for more bytes than its storage holds cannot enter the dataplane.
func Test_UpdateModules_RefusesInvalidIPv6Index(t *testing.T) {
	dataplane := newForwardDataplane(t)
	published, err := forwardshm.NewConfig(dataplane.owner, "forward0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{published}, dataplane.deliver()))
	dataplane.publishTopology(t)

	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", mixedRules())
	require.NoError(t, err)
	source := &configOf(module).ClassifierNet6.SrcAttr
	require.EqualValues(t, 56, source.HiShift)
	source.HiShift = 48

	err = cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver())

	var refusal *cpconfig.PrepareError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, syscall.EINVAL, refusal.Errno)
	require.Zero(t, source.Hi.Words.AbsView)
	source.HiShift = 56
	require.NoError(t, forwardshm.FreeConfig(module))
}

// Test_UpdateModules_RefusesTableOfOtherDimensions verifies that a
// configuration with a table whose cells differ from its dimensions is
// refused with EINVAL, naming the module, and that the configuration it would
// replace forwards on.
//
// No build writes such a table, so the test takes the last cell off a built
// one, whose other cells its storage still holds.
func Test_UpdateModules_RefusesTableOfOtherDimensions(t *testing.T) {
	dataplane := newForwardDataplane(t)
	instance := dataplane.Instance()
	published, err := forwardshm.NewConfig(dataplane.owner, "forward0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{published}, dataplane.deliver()))
	dataplane.publishTopology(t)
	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", mixedRules())
	require.NoError(t, err)
	cells := &configOf(module).ClassifierNet4.Joint.Values
	cells.ElemLen--

	err = cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver())

	var refusal *cpconfig.PrepareError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "module", refusal.Kind)
	require.Equal(t, "forward", refusal.Type)
	require.Equal(t, "forward0", refusal.Name)
	require.Equal(t, syscall.EINVAL, refusal.Errno)
	require.Zero(t, cells.AbsView, "a refused table has no address")
	_, err = dataplane.Round(0, 0, udp4(t, "10.1.1.1", "192.0.2.10"))
	require.NoError(t, err)
	require.EqualValues(t, 1, dataplane.ruleCounts(t)["web"], "the published rules run on")
	cells.ElemLen++
	require.NoError(t, forwardshm.FreeConfig(module))
}

// benchmarkRules returns that many rules over distinct IPv4 and IPv6
// networks and VLAN ranges, a quarter of them l2 rules of a device,
// ending with a catch-all.
func benchmarkRules(count int) []forwardshm.ForwardRule {
	rules := make([]forwardshm.ForwardRule, 0, count)
	for idx := range count - 1 {
		rule := forwardshm.ForwardRule{
			VlanRanges: filter.VlanRanges{{To: 4095}},
			Target:     devices[idx%len(devices)],
			Mode:       forwardshm.ForwardMode(idx % 3),
			Counter:    fmt.Sprintf("rule%d", idx%64),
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
	return append(rules, forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Counter: "rest", Src4s: any4, Dst4s: any4, Src6s: any6, Dst6s: any6})
}

// Benchmark_NewConfig measures building a forward configuration of 1,024
// rules; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	rules := benchmarkRules(1024)
	owner := newOwner()
	for b.Loop() {
		module, err := forwardshm.NewConfig(owner, "forward0", rules)
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, forwardshm.FreeConfig(module))
		b.StartTimer()
	}
}

// Benchmark_UpdateModules measures building a forward configuration of
// 1,024 rules and publishing it through the dataplane helper's worker.
//
// The configuration each publication replaced is freed outside the
// measurement, so the agent's memory lasts the run, and the one published
// last is deleted and freed after it.
func Benchmark_UpdateModules(b *testing.B) {
	b.ReportAllocs()
	rules := benchmarkRules(1024)
	dataplane := newForwardDataplane(b)
	instance := dataplane.Instance()
	var replaced *layout.CpModule
	for b.Loop() {
		module, err := forwardshm.NewConfig(dataplane.owner, "forward0", rules)
		require.NoError(b, err)
		require.NoError(b, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))
		b.StopTimer()
		if replaced != nil {
			require.NoError(b, forwardshm.FreeConfig(replaced))
		}
		replaced = module
		b.StartTimer()
	}
	require.NoError(b, cpconfig.DeleteModule(instance, "forward", "forward0", dataplane.deliver()))
	require.NoError(b, forwardshm.FreeConfig(replaced))
}
