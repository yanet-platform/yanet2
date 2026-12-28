//go:build linux && (amd64 || arm64)

package forwardshm_test

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
)

// Test_ForwardRule_WireLimits verifies that the accepted names and modes
// fit the representation used by the native builder.
func Test_ForwardRule_WireLimits(t *testing.T) {
	require.Equal(t, len(layout.Counter{}.Name), commonfb.MaxCounterNameLen)
	require.Equal(t, forwardshm.ModeNone, forwardshm.ForwardMode(forwardfb.ForwardModeNONE))
	require.Equal(t, forwardshm.ModeIn, forwardshm.ForwardMode(forwardfb.ForwardModeIN))
	require.Equal(t, forwardshm.ModeOut, forwardshm.ForwardMode(forwardfb.ForwardModeOUT))
}

// The networks the rules of the tests match.
var (
	any4     = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("0.0.0.0/0")}
	clients4 = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")}
	servers4 = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")}
	any6     = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("::/0")}
	clients6 = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/48")}
	servers6 = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::/48")}
)

// mixedRules returns a ruleset of every projection the build tells apart.
//
// It holds an l2 rule of a device and a VLAN range, IPv4 and IPv6 rules,
// a rule of both families, a rule with a network on one side only, which
// no projection holds, every mode, a repeated counter and devices shared
// between rules.
func mixedRules() []forwardshm.ForwardRule {
	return []forwardshm.ForwardRule{
		{
			Target: "port1", Mode: forwardshm.ModeOut, Counter: "vlan",
			Devices: filter.Devices{{Name: "port0"}}, VlanRanges: filter.VlanRanges{{From: 100, To: 199}},
		},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port1", Mode: forwardshm.ModeIn, Counter: "web", Devices: filter.Devices{{Name: "port0"}}, Src4s: clients4, Dst4s: servers4},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeNone, Counter: "web", Src4s: any4, Dst4s: servers4},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port1", Mode: forwardshm.ModeOut, Counter: "web6", Src6s: clients6, Dst6s: servers6},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port2", Mode: forwardshm.ModeOut, Counter: "tunnels", Src4s: clients4, Dst4s: clients4, Src6s: any6, Dst6s: clients6},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port1", Mode: forwardshm.ModeIn, Counter: "one side", Dst4s: clients4},
	}
}

// ownerMemory is what the memory of a test's agent holds before its
// arena: a dataplane zone header whose module table names forward, and
// the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Agent   layout.Agent
}

// ownerArena is the size of a test agent's memory, enough for the tests'
// rulesets.
const ownerArena = 16 << 20

// newOwner returns an agent over an arena serving a dataplane that knows
// the forward module, all in one block of Go memory that the relative
// pointers stay within.
func newOwner() *agent.Agent {
	backing := make([]byte, ownerArena)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "forward")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the forward configuration a module header opens.
func configOf(module *layout.CpModule) *layout.ForwardModuleConfig {
	return (*layout.ForwardModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration forward0 the owner built of the
// rules, freed when the test ends.
func newConfig(t *testing.T, owner *agent.Agent, rules []forwardshm.ForwardRule) *layout.ForwardModuleConfig {
	t.Helper()
	module, err := forwardshm.NewConfig(owner, "forward0", rules)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, forwardshm.FreeConfig(module)) })
	return configOf(module)
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// Test_NewConfig_RefusesInvalidRequest verifies that a module name or a
// ruleset the configuration cannot take is refused before anything is
// allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewConfig_RefusesInvalidRequest(t *testing.T) {
	long := strings.Repeat("x", 128)
	cases := []struct {
		name   string
		config string
		rules  []forwardshm.ForwardRule
		want   error
	}{
		{
			name:   "module name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			rules:  mixedRules(),
			want:   cpconfig.ErrInvalidName,
		},
		{name: "module name with a NUL byte", config: "forward\x000", rules: mixedRules(), want: cpconfig.ErrInvalidName},
		{name: "no rules", want: forwardshm.ErrInvalidRule},
		{
			name:  "unknown mode",
			rules: append(mixedRules(), forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut + 1}),
			want:  forwardshm.ErrInvalidRule,
		},
		{
			name:  "target name without room for its terminator",
			rules: append(mixedRules(), forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: long[:filter.MaxDeviceNameLen]}),
			want:  cpconfig.ErrInvalidName,
		},
		{
			name:  "target name with a NUL byte",
			rules: append(mixedRules(), forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port\x000"}),
			want:  cpconfig.ErrInvalidName,
		},
		{
			name:  "counter name too long",
			rules: append(mixedRules(), forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Counter: long}),
			want:  cpconfig.ErrInvalidName,
		},
		{
			name:  "counter name with a NUL byte",
			rules: append(mixedRules(), forwardshm.ForwardRule{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Counter: "a\x00b"}),
			want:  cpconfig.ErrInvalidName,
		},
		{
			name: "device name too long",
			rules: append(mixedRules(), forwardshm.ForwardRule{
				VlanRanges: filter.VlanRanges{{To: 4095}},
				Target:     "port0", Devices: filter.Devices{{Name: long[:filter.MaxDeviceNameLen]}},
			}),
			want: cpconfig.ErrInvalidName,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := cmp.Or(tc.config, "forward0")

			_, err := forwardshm.NewConfig(&agent.Agent{}, config, tc.rules)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// allocations returns the count of blocks the allocator has given out.
func allocations(allocator *layout.BlockAllocator) uint64 {
	var total uint64
	for idx := range allocator.Pools {
		total += allocator.Pools[idx].Allocate
	}
	return total
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build the
// agent's memory runs out for at any of its allocations fails as
// exhausted and gives the agent back every byte, unlinks its memory
// contexts and returns its hold on the agent.
//
// The agent keeps blocks for a prefix of the build's requests, one more
// each time: the smallest block that lets the build allocate further is
// the one its failing request takes, so every allocation fails in turn
// until the build succeeds.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner()
	allocator := &owner.Agent.BlockAllocator
	rules := mixedRules()
	// attempt builds with blocks kept for the requests and returns the
	// count of allocations the build made and whether it succeeded.
	attempt := func(kept []uintptr) (uint64, bool) {
		restore := nativetest.LeaveOnly(t, allocator, kept...)
		defer restore()
		free := shmalloc.FreeSize(allocator)
		before := allocations(allocator)

		module, err := forwardshm.NewConfig(owner, "forward0", rules)

		made := allocations(allocator) - before
		if err == nil {
			require.NoError(t, forwardshm.FreeConfig(module))
			requireAgentAsFound(t, owner, free)
			return made, true
		}
		require.ErrorIs(t, err, shmalloc.ErrNoMemory, "after %d allocations", made)
		requireAgentAsFound(t, owner, free)
		return made, false
	}

	var kept []uintptr
	for {
		made, built := attempt(kept)
		if built {
			break
		}
		grown := false
		for pool := range shmalloc.PoolCount {
			request := uintptr(1) << (shmalloc.MinBits + pool)
			if further, _ := attempt(append(slices.Clone(kept), request)); further > made {
				kept = append(kept, request)
				grown = true
				break
			}
		}
		require.True(t, grown, "no block lets the build past its allocation %d", made+1)
	}
	t.Logf("failed each of %d allocations in turn", len(kept))
}

// counterNames returns the names and sizes of a registry's counters, in
// index order.
func counterNames(registry *layout.CounterRegistry) []string {
	out := make([]string, registry.Count)
	for idx := range registry.Count {
		counter := registry.Counter(idx)
		out[idx] = fmt.Sprintf("%s/%d", shm.String(counter.Name[:]), counter.Size)
	}
	return out
}

// Test_NewConfig_RegistersRuleCounters verifies that every rule counts
// packets and bytes under its counter name in the module's counter
// registry, after the counters every module has, a repeated name sharing
// one counter.
func Test_NewConfig_RegistersRuleCounters(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	require.Equal(t, []string{
		"rx/2", "tx/2", "drop/2", "reschedule/2",
		"vlan/2", "web/2", "web6/2", "tunnels/2", "one side/2",
	}, counterNames(&config.CpModule.CounterRegistry))
	var ids []uint64
	for _, target := range unsafe.Slice(config.Targets.Get(), config.TargetCount) {
		ids = append(ids, target.CounterId)
	}
	require.Equal(t, []uint64{4, 5, 5, 6, 7, 8}, ids)
}

// moduleDevices returns the names of the devices a module links, in index
// order.
func moduleDevices(module *layout.CpModule) []string {
	var out []string
	for _, device := range unsafe.Slice(module.Devices.Get(), module.DeviceCount) {
		out = append(out, shm.String(device.Name[:]))
	}
	return out
}

// Test_NewConfig_LinksDevicesInRuleOrder verifies that each rule links its
// target before its match devices, every device once, in the order the
// rules first name them, after the device every module links, and that
// each target holds its device's index.
func Test_NewConfig_LinksDevicesInRuleOrder(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	require.Equal(t, []string{"", "port1", "port0", "port2"}, moduleDevices(&config.CpModule))
	var ids []uint64
	for _, target := range unsafe.Slice(config.Targets.Get(), config.TargetCount) {
		ids = append(ids, target.DeviceId)
	}
	require.Equal(t, []uint64{1, 1, 2, 1, 3, 1}, ids)
}

// Test_NewConfig_CopiesModes verifies that each target holds its rule's
// mode as the dataplane's mode code.
func Test_NewConfig_CopiesModes(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	var modes []uint64
	for _, target := range unsafe.Slice(config.Targets.Get(), config.TargetCount) {
		modes = append(modes, uint64(target.Mode))
	}
	require.Equal(t, []uint64{
		layout.ForwardModeOut, layout.ForwardModeIn, layout.ForwardModeNone,
		layout.ForwardModeOut, layout.ForwardModeOut, layout.ForwardModeIn,
	}, modes)
}

// contextNames returns the names of a memory context's children, sorted.
func contextNames(context *layout.MemoryContext) []string {
	var out []string
	for child := context.FirstChild.Get(); child != nil; child = child.NextSibling.Get() {
		out = append(out, shm.String(child.Name[:]))
	}
	slices.Sort(out)
	return out
}

// Test_NewConfig_NamesMemoryContexts verifies that the classifiers and
// filters of a configuration hold their memory in contexts under the
// module's, named after the stage and the role of each.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	want := []string{
		"l2:device:line", "l2:joint:table", "l2:rules",
		"ip4:net4_src:lpm", "ip4:net4_dst:lpm", "ip4:nets_joint:table", "ip4:root_joint:table",
		"ip6:net6_src:hi", "ip6:net6_src:lo", "ip6:net6_dst:hi", "ip6:net6_dst:lo",
		"ip6:nets_joint:table", "ip6:root_joint:table",
	}
	slices.Sort(want)
	require.Equal(t, want, contextNames(&config.CpModule.Entity.MemoryContext))
}

// Test_NewConfig_CoreJointHoldsEveryVlanID verifies that the core joint
// keeps a row for every device class and a column for every VLAN id, so
// the row an execution context keeps covers any id a packet carries.
//
// The only VLAN range of the rules ends far below the last id.
func Test_NewConfig_CoreJointHoldsEveryVlanID(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())
	core := &config.ClassifierCore

	require.EqualValues(t, 4096, core.Joint.HDim, "the columns of the core joint")
	require.EqualValues(t, slices.Max(classifytest.Values(&core.DevAttr.Line))+1, core.Joint.VDim, "the rows of the core joint")
}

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
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(128 * datasize.MB),
		Devices:     devices,
		Modules:     []string{"forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(32*datasize.MB))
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

// Test_NewConfig_FamilyOverrideAcrossExtents verifies that the last
// device row can select a family rule beyond the first root extent.
func Test_NewConfig_FamilyOverrideAcrossExtents(t *testing.T) {
	dataplane := newForwardDataplane(t)
	// 2,048 distinct VLANs on another device put the IPv4
	// override past two pages of core classes in the one-column root.
	rules := make([]forwardshm.ForwardRule, 2048)
	for idx := range rules {
		rules[idx] = forwardshm.ForwardRule{
			Target:     "port2",
			Counter:    "other",
			Devices:    filter.Devices{{Name: "port1"}},
			VlanRanges: filter.VlanRanges{{From: uint16(idx), To: uint16(idx)}},
		}
	}
	rules = append(rules, forwardshm.ForwardRule{
		Target:     "port1",
		Mode:       forwardshm.ModeOut,
		Counter:    "ipv4",
		Devices:    filter.Devices{{Name: "port0"}},
		VlanRanges: filter.VlanRanges{{From: 4095, To: 4095}},
		Src4s:      any4,
		Dst4s:      any4,
	}, forwardshm.ForwardRule{
		Target:     "port2",
		Mode:       forwardshm.ModeOut,
		Counter:    "fallback",
		VlanRanges: filter.VlanRanges{{To: 4095}},
	})
	module, err := forwardshm.NewConfig(dataplane.owner, "forward0", rules)
	require.NoError(t, err)
	config := configOf(module)
	device, err := cpconfig.LinkDevice(module, "port0")
	require.NoError(t, err)
	class := classifytest.Values(&config.ClassifierCore.DevAttr.Line)[device]
	joint := &config.ClassifierCore.Joint
	core := classifytest.Table(joint)[class][4095]
	root := &config.FilterIp4.RootJoint
	require.EqualValues(t, 1, root.HDim)
	require.GreaterOrEqual(t, class*joint.HDim+4095, joint.Values.Extents.Get().Bytes/4)
	require.GreaterOrEqual(t, core, root.Values.Extents.Get().Bytes/4)
	paths := unsafe.Slice(config.Paths.Get(), config.PathCount)
	require.Equal(t, layout.ForwardNoNetworks, paths[class])
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{module}, dataplane.deliver()))
	dataplane.publishTopology(t)

	for _, tc := range []struct {
		vlan    uint16
		counter string
		entry   string
	}{
		{4095, "ipv4", "port1 output"},
		{4094, "fallback", "port2 output"},
	} {
		entries := dataplane.entryCounts(t)
		entries["port0 input"]++
		entries[tc.entry]++
		frame := tagged4(t, tc.vlan, "10.1.1.1", "192.0.2.10")
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Equal(t, [][]byte{frame}, result.Output)
		require.Equal(t, entries, dataplane.entryCounts(t))
		counts := dataplane.counts(t, zone.CounterTag{Key: "module_name", Value: "forward0"})
		require.EqualValues(t, 1, counts[tc.counter])
	}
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

// Test_UpdateModules_RefusesInconsistentLookup verifies that storage of
// the right length is not enough to publish an invalid row or target.
//
// The previous configuration must still forward after each refusal.
func Test_UpdateModules_RefusesInconsistentLookup(t *testing.T) {
	dataplane := newForwardDataplane(t)
	instance := dataplane.Instance()
	published, err := forwardshm.NewConfig(dataplane.owner, "forward0", mixedRules())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{published}, dataplane.deliver()))
	dataplane.publishTopology(t)

	// The last VLAN misses, so both family roots have two rows and
	// one column. Transposing either preserves its storage length.
	rules := []forwardshm.ForwardRule{{
		Target:     "port1",
		Mode:       forwardshm.ModeOut,
		Counter:    "tag",
		Devices:    filter.Devices{{Name: "port0"}},
		VlanRanges: filter.VlanRanges{{To: 4094}},
	}}
	transpose := func(joint *layout.ValueTable) {
		joint.VDim, joint.HDim = joint.HDim, joint.VDim
	}
	for _, tc := range []struct {
		name   string
		change func(*layout.ForwardModuleConfig)
	}{
		{"missing paths", func(config *layout.ForwardModuleConfig) {
			config.Paths.Set(nil)
		}},
		{"fewer paths than device classes", func(config *layout.ForwardModuleConfig) {
			config.PathCount--
		}},
		{"unknown packet path for the last device class", func(config *layout.ForwardModuleConfig) {
			paths := unsafe.Slice(config.Paths.Get(), config.PathCount)
			paths[len(paths)-1] = ^layout.ForwardPath(0)
		}},
		{"wrong VLAN width with the same cell count", func(config *layout.ForwardModuleConfig) {
			transpose(&config.ClassifierCore.Joint)
		}},
		{"IPv4 root disagrees with the core decoder", func(config *layout.ForwardModuleConfig) {
			transpose(&config.FilterIp4.RootJoint)
		}},
		{"IPv6 root disagrees with the core decoder", func(config *layout.ForwardModuleConfig) {
			transpose(&config.FilterIp6.RootJoint)
		}},
		{"device class past the last row", func(config *layout.ForwardModuleConfig) {
			values := classifytest.Values(&config.ClassifierCore.DevAttr.Line)
			values[len(values)-1] = config.ClassifierCore.Joint.VDim
		}},
		{"last VLAN past the last core class", func(config *layout.ForwardModuleConfig) {
			cells := (*shm.VSlice[uint32])(unsafe.Pointer(&config.ClassifierCore.Joint.Values))
			var last []uint32
			for extent := range sdk.VSliceExtents(cells) {
				last = extent
			}
			last[len(last)-1] = config.FilterVlan.RuleMap.Size
		}},
		{"L2 rule past the last target", func(config *layout.ForwardModuleConfig) {
			values := classifytest.Values(&config.FilterVlan.RuleMap)
			for idx := range values {
				values[idx] = uint32(config.TargetCount)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			module, err := forwardshm.NewConfig(dataplane.owner, "forward0", rules)
			require.NoError(t, err)
			config := configOf(module)
			paths, count := config.Paths.Get(), config.PathCount
			tc.change(config)

			err = cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver())

			var refusal *cpconfig.PrepareError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, "module", refusal.Kind)
			require.Equal(t, "forward", refusal.Type)
			require.Equal(t, "forward0", refusal.Name)
			require.Equal(t, syscall.EINVAL, refusal.Errno)
			require.Zero(t, config.ClassifierCore.Joint.Values.AbsView)
			require.Zero(t, config.ClassifierNet6.Joint.Values.AbsView)
			config.Paths.Set(paths)
			config.PathCount = count
			require.NoError(t, forwardshm.FreeConfig(module))

			// The empty input pipeline drops its packet, while the
			// output pipeline transmits its own.
			input := udp4(t, "10.1.1.1", "192.0.2.10")
			output := udp6(t, "2001:db8:1::1", "2001:db8:2::1")
			counts := dataplane.ruleCounts(t)
			counts["web"]++
			counts["web6"]++
			entries := dataplane.entryCounts(t)
			entries["port0 input"] += 2
			entries["port1 input"]++
			entries["port1 output"]++
			result, err := dataplane.Round(0, 0, input, output)
			require.NoError(t, err)
			require.Equal(t, [][]byte{input}, result.Drop)
			require.Equal(t, [][]byte{output}, result.Output)
			require.Equal(t, entries, dataplane.entryCounts(t))
			require.Equal(t, counts, dataplane.ruleCounts(t))
		})
	}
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
