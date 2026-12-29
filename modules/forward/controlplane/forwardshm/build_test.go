//go:build linux && (amd64 || arm64)

package forwardshm_test

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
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

// Test_NewConfig_CompactFamilyDecisions verifies that IPv4 decisions
// are terminal while all VLANs share one IPv6 continuation row.
func Test_NewConfig_CompactFamilyDecisions(t *testing.T) {
	config := newConfig(t, newOwner(), []forwardshm.ForwardRule{
		{VlanRanges: filter.VlanRanges{{From: 1, To: 1}}, Target: "port1", Counter: "first", Src4s: any4, Dst4s: any4},
		{VlanRanges: filter.VlanRanges{{From: 2, To: 2}}, Target: "port2", Counter: "second", Src4s: any4, Dst4s: any4},
		{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port1", Counter: "clients", Src6s: clients6, Dst6s: any6},
	})
	core := classifytest.Table(&config.ClassifierCore.Joint)[0]
	ip4, ip6 := &config.FilterIp4.RootJoint, &config.FilterIp6.RootJoint
	const terminal uint32 = 1 << 31
	v4 := classifytest.ClassMap(ip4)
	require.Equal(t, terminal, v4[core[1]])
	require.Equal(t, terminal|1, v4[core[2]])
	require.Equal(t, ^uint32(0), v4[core[3]])
	require.Zero(t, ip4.ClassCount)
	require.EqualValues(t, ip4.VDim, ip4.Cells.ElemLen)

	require.EqualValues(t, 1, ip6.ClassCount)
	require.EqualValues(t, ip6.VDim+ip6.HDim, ip6.Cells.ElemLen)
	require.Equal(t, make([]uint32, ip6.VDim), classifytest.ClassMap(ip6))
	require.ElementsMatch(t, []uint32{2, ^uint32(0)}, classifytest.RuleTable(ip6)[0])
}
