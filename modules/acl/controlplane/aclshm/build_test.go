//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

// The protocols of IP the rules of the tests match.
const (
	protoICMPv4 = 1
	protoTCP    = 6
	protoUDP    = 17
	protoGRE    = 47
)

// The rule actions the tests build rules of.
var (
	allow = []aclshm.ACLAction{{Kind: aclshm.ActionAllow}}
	deny  = []aclshm.ACLAction{{Kind: aclshm.ActionDeny}}
)

// The networks the rules of the tests match.
var (
	any4      = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("0.0.0.0/0")}
	clients4  = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("10.0.0.0/8")}
	servers4  = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.0/24")}
	resolver4 = []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4("192.0.2.53/32")}
	any6      = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("::/0")}
	clients6  = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:1::/48")}
	servers6  = []xnetip.BiContiguous{xnetip.MustParseBiContiguous("2001:db8:2::/48")}
)

// counted returns the actions that count a packet in its rule's counter
// and then take the terminal action of the kind.
func counted(kind uint32) []aclshm.ACLAction {
	return []aclshm.ACLAction{{Kind: aclshm.ActionCount}, {Kind: kind}}
}

// protocol returns the protocol ranges of one protocol with any subtype.
func protocol(proto uint8) filter.ProtoRanges {
	return filter.ProtoRanges{filter.NewProtoRange(proto, filter.AnySubtype())}
}

// mixedRules returns a ruleset of every path the build tells apart.
//
// It holds an l2 rule, IPv4 and IPv6 rules with restricted and vacuous
// ports, TCP flags, an ICMP type, a protocol without a transport byte, a
// fragment rule, a catch-all, unnamed and repeated counters, and devices
// shared between rules. Each rule counts the packets it matches.
func mixedRules() []aclshm.ACLRule {
	return []aclshm.ACLRule{
		{Actions: counted(aclshm.ActionAllow), Counter: "l2", Devices: filter.Devices{{Name: "port1"}}},
		{
			Actions: counted(aclshm.ActionAllow), Counter: "web", Devices: filter.Devices{{Name: "port0"}},
			Src4s: clients4, Dst4s: servers4, ProtoRanges: protocol(protoTCP),
			DstPortRanges: filter.PortRanges{{From: 80, To: 80}},
		},
		{
			Actions: counted(aclshm.ActionAllow), Src4s: any4, Dst4s: resolver4,
			ProtoRanges: append(protocol(protoUDP), filter.NewProtoRange(protoTCP, filter.ExactSubtype(0x02))),
		},
		{
			Actions: counted(aclshm.ActionAllow), Counter: "web", Src4s: any4, Dst4s: servers4,
			ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(protoICMPv4, filter.ExactSubtype(8))},
		},
		{
			Actions: counted(aclshm.ActionDeny), Devices: filter.Devices{{Name: "port0"}, {Name: "port2"}},
			Src6s: clients6, Dst6s: servers6,
			ProtoRanges: filter.ProtoRanges{filter.NewProtoRange(protoTCP, filter.ExactSubtype(0x02))},
		},
		{
			Actions: counted(aclshm.ActionAllow), Counter: "dns6", Src6s: any6, Dst6s: servers6, ProtoRanges: protocol(protoUDP),
			SrcPortRanges: filter.PortRanges{{From: 53, To: 53}},
		},
		{
			Actions: counted(aclshm.ActionAllow), Counter: "tunnels", Src4s: clients4, Dst4s: servers4,
			Src6s: clients6, Dst6s: servers6, ProtoRanges: protocol(protoGRE),
		},
		{Actions: counted(aclshm.ActionDeny), Counter: "fragments", Src4s: any4, Dst4s: any4, Fragment: filter.FragmentFrag},
		{Actions: counted(aclshm.ActionDeny), Counter: "rest", Src4s: any4, Dst4s: any4, Src6s: any6, Dst6s: any6},
	}
}

// ownerMemory is what the memory of a test's agent holds before its
// arena: a dataplane zone header whose module table names acl, and the
// agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Agent   layout.Agent
}

// ownerArena is the size of a test agent's memory, enough for the tests'
// rulesets.
const ownerArena = 16 << 20

// newOwner returns an agent over an arena serving a dataplane that knows
// the acl module, all in one block of Go memory that the relative pointers
// stay within.
func newOwner() *agent.Agent {
	backing := make([]byte, ownerArena)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "acl")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the ACL configuration a module header opens.
func configOf(module *layout.CpModule) *layout.AclModuleConfig {
	return (*layout.AclModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration acl0 the owner built of the rules,
// freed when the test ends.
func newConfig(t *testing.T, owner *agent.Agent, rules []aclshm.ACLRule, fw4MapName, fw6MapName string) *layout.AclModuleConfig {
	t.Helper()
	module, err := aclshm.NewConfig(owner, "acl0", rules, fw4MapName, fw6MapName)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, aclshm.FreeConfig(module)) })
	return configOf(module)
}

// counterNames returns the names and sizes of a registry's counters, in
// index order.
func counterNames(registry *layout.CounterRegistry) []string {
	names := unsafe.Slice(registry.Names.Get(), registry.Count)
	out := make([]string, len(names))
	for idx := range names {
		out[idx] = fmt.Sprintf("%s/%d", shm.String(names[idx].Name[:]), names[idx].Size)
	}
	return out
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// Test_NewConfig_RefusesInvalidRequest verifies that a module name, a rule
// or a map name the configuration cannot take is refused before anything
// is allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewConfig_RefusesInvalidRequest(t *testing.T) {
	long := strings.Repeat("x", 128)
	cases := []struct {
		name     string
		config   string
		rule     aclshm.ACLRule
		fw4, fw6 string
		want     error
	}{
		{
			name:   "module name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			want:   cpconfig.ErrInvalidName,
		},
		{name: "module name with a NUL byte", config: "acl\x000", want: cpconfig.ErrInvalidName},
		{
			name: "more actions than a target holds",
			rule: aclshm.ACLRule{Actions: slices.Repeat([]aclshm.ACLAction{{Kind: aclshm.ActionCount}}, 9)},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "unknown action kind",
			rule: aclshm.ACLRule{Actions: []aclshm.ACLAction{{Kind: aclshm.ActionLog + 1}}},
			want: aclshm.ErrInvalidRule,
		},
		{name: "counter name too long", rule: aclshm.ACLRule{Actions: allow, Counter: long}, want: cpconfig.ErrInvalidName},
		{name: "counter name with a NUL byte", rule: aclshm.ACLRule{Actions: allow, Counter: "a\x00b"}, want: cpconfig.ErrInvalidName},
		{
			name: "device name too long",
			rule: aclshm.ACLRule{Actions: allow, Devices: filter.Devices{{Name: long[:filter.MaxDeviceNameLen]}}},
			want: cpconfig.ErrInvalidName,
		},
		{name: "ipv4 map name too long", rule: aclshm.ACLRule{Actions: allow}, fw4: long, want: cpconfig.ErrInvalidName},
		{name: "ipv6 map name too long", rule: aclshm.ACLRule{Actions: allow}, fw6: long, want: cpconfig.ErrInvalidName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := cmp.Or(tc.config, "acl0")

			_, err := aclshm.NewConfig(&agent.Agent{}, config, append(mixedRules(), tc.rule), tc.fw4, tc.fw6)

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

		module, err := aclshm.NewConfig(owner, "acl0", rules, "fw4", "fw6")

		made := allocations(allocator) - before
		if err == nil {
			require.NoError(t, aclshm.FreeConfig(module))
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
			request := nativetest.BlockRequest(uintptr(1) << (shmalloc.MinBits + pool))
			if request == 0 {
				continue
			}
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

// Test_NewConfig_RegistersModuleCounters verifies that a configuration
// registers the counters every module has and then the ACL counters in
// C's order and sizes, and records the index of each.
func Test_NewConfig_RegistersModuleCounters(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "")

	names := counterNames(&config.CpModule.CounterRegistry)
	require.Equal(t, []string{
		"rx/2", "tx/2", "drop/2", "pending_input/2", "pending_output/2",
		"acl_no_match/1", "acl_action_allow/1", "acl_action_deny/1", "acl_action_check_pass/1",
		"acl_action_check_miss/1", "acl_action_create_state/1", "acl_action_invalid/1",
		"acl_action_non_term/1", "acl_sync_sent/2", "acl_sync_overflow/1",
	}, names)
	for _, counter := range []struct {
		ID   uint64
		Name string
	}{
		{config.NoMatchCounterId, "acl_no_match/1"},
		{config.ActionAllowCounterId, "acl_action_allow/1"},
		{config.ActionDenyCounterId, "acl_action_deny/1"},
		{config.ActionCheckPassCounterId, "acl_action_check_pass/1"},
		{config.ActionCheckMissCounterId, "acl_action_check_miss/1"},
		{config.ActionCreateStateCounterId, "acl_action_create_state/1"},
		{config.ActionInvalidCounterId, "acl_action_invalid/1"},
		{config.ActionNonTermCounterId, "acl_action_non_term/1"},
		{config.SyncSentCounterId, "acl_sync_sent/2"},
		{config.SyncOverflowCounterId, "acl_sync_overflow/1"},
	} {
		require.Less(t, counter.ID, uint64(len(names)), counter.Name)
		require.Equal(t, counter.Name, names[counter.ID])
	}
}

// Test_ModuleCounters_NamesRegisteredCounters verifies that the exported
// module counters are the ACL counters a configuration registers, in
// order.
func Test_ModuleCounters_NamesRegisteredCounters(t *testing.T) {
	config := newConfig(t, newOwner(), nil, "", "")

	var want []string
	for _, counter := range aclshm.ModuleCounters {
		want = append(want, fmt.Sprintf("%s/%d", counter.Name, counter.Size))
	}
	require.Equal(t, want, counterNames(&config.CpModule.CounterRegistry)[5:])
}

// Test_NewConfig_RegistersRuleCounters verifies that every rule counts
// under its counter name, or "rule <index>" without one, in the module's
// runtime registry "rules", a repeated name sharing one counter.
func Test_NewConfig_RegistersRuleCounters(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "")

	require.Equal(t, uint64(1), config.CpModule.RuntimeCounterRegistryCount)
	require.Zero(t, config.RulesRegistryIdx)
	entry := unsafe.Slice(config.CpModule.RuntimeCounterRegistries.Get(), 1)[0].Get()
	require.Equal(t, "rules", shm.String(entry.Tag[:]))
	require.Equal(t, []string{
		"l2/2", "web/2", "rule 2/2", "rule 4/2", "dns6/2", "tunnels/2", "fragments/2", "rest/2",
	}, counterNames(&entry.Registry))

	var ids []uint64
	for _, target := range unsafe.Slice(config.Targets.Get(), config.TargetCount) {
		ids = append(ids, target.CounterId)
	}
	require.Equal(t, []uint64{0, 1, 2, 1, 3, 4, 5, 6, 7}, ids)
}

// Test_NewConfig_MapsActions verifies that a target holds its rule's
// actions as the dataplane's action codes, in rule order, and nothing
// past them.
func Test_NewConfig_MapsActions(t *testing.T) {
	kinds := []aclshm.ACLAction{
		{Kind: aclshm.ActionLog}, {Kind: aclshm.ActionCount}, {Kind: aclshm.ActionCheckState},
		{Kind: aclshm.ActionCreateState}, {Kind: aclshm.ActionDeny}, {Kind: aclshm.ActionAllow},
	}
	config := newConfig(t, newOwner(), []aclshm.ACLRule{{Actions: kinds}, {Actions: deny}}, "", "")

	targets := unsafe.Slice(config.Targets.Get(), config.TargetCount)
	require.Len(t, targets, 2)
	require.Equal(t, uint64(6), targets[0].ActionCount)
	require.Equal(t, [8]uint64{5, 2, 3, 4, 1, 0, 0, 0}, targets[0].Actions)
	require.Equal(t, uint64(1), targets[1].ActionCount)
	require.Equal(t, [8]uint64{1}, targets[1].Actions)
}

// Test_MaxActions_MatchesC verifies that the pure-Go action bound matches
// the C per-rule storage capacity.
func Test_MaxActions_MatchesC(t *testing.T) {
	require.Equal(t, aclpb.MaxActions, len(layout.AclTarget{}.Actions))
}

// Test_NewConfig_EmptyRulesetHoldsNoTargets verifies that a configuration
// without rules holds no targets, its rules registry empty.
func Test_NewConfig_EmptyRulesetHoldsNoTargets(t *testing.T) {
	config := newConfig(t, newOwner(), nil, "", "")

	require.Zero(t, config.TargetCount)
	require.True(t, config.Targets.IsNil())
	entry := unsafe.Slice(config.CpModule.RuntimeCounterRegistries.Get(), 1)[0].Get()
	require.Zero(t, entry.Registry.Count)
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

// Test_NewConfig_LinksDevicesInRuleOrder verifies that the devices the
// rules name are linked once each, in the order the rules first name them,
// after the device every module links.
func Test_NewConfig_LinksDevicesInRuleOrder(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "")

	require.Equal(t, []string{"", "port1", "port0", "port2"}, moduleDevices(&config.CpModule))
}

// moduleObjects returns the type and name of every object a module links,
// in index order.
func moduleObjects(module *layout.CpModule) []string {
	var out []string
	for _, object := range unsafe.Slice(module.Objects.Get(), module.ObjectCount) {
		out = append(out, shm.String(object.Type[:])+":"+shm.String(object.Name[:]))
	}
	return out
}

// Test_NewConfig_LinksFwstateMaps verifies that a configuration links the
// fwstate map of each family a name is given for, the IPv4 map first, and
// marks a family without a name as unlinked.
func Test_NewConfig_LinksFwstateMaps(t *testing.T) {
	const none = ^uint64(0)
	cases := []struct {
		name     string
		fw4, fw6 string
		links    []string
		v4, v6   uint64
	}{
		{name: "no maps", v4: none, v6: none},
		{name: "ipv4 map only", fw4: "fw4", links: []string{"fwstate_map_v4:fw4"}, v4: 0, v6: none},
		{name: "ipv6 map only", fw6: "fw6", links: []string{"fwstate_map_v6:fw6"}, v4: none, v6: 0},
		{
			name: "both maps", fw4: "fw4", fw6: "fw6",
			links: []string{"fwstate_map_v4:fw4", "fwstate_map_v6:fw6"}, v4: 0, v6: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newConfig(t, newOwner(), mixedRules(), tc.fw4, tc.fw6)

			require.Equal(t, tc.links, moduleObjects(&config.CpModule))
			require.Equal(t, [2]uint64{tc.v4, tc.v6}, [2]uint64{config.V4ObjectLinkIdx, config.V6ObjectLinkIdx})
		})
	}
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
// module's, named after the path and the role of each.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "")

	want := []string{"l2:device:line", "l2:rules"}
	for _, family := range []string{"ip4", "ip6"} {
		for _, role := range []string{
			"device:line", "ipproto:line", "nets_joint:table", "mid_joint:table", "proto_joint:table",
			"plain_ipproto:line", "plain_proto_joint:table", "ipfrag:table", "root_joint:table", "rules",
			"src_port:line", "dst_port:line", "ports_joint:table", "udp_root_joint",
			"tcp_flags:line", "flags_joint:table", "tcp_root_joint", "icmp_type:line", "icmp_root_joint",
			"tcp_vac_joint", "udp_vac_rules",
		} {
			want = append(want, family+":"+role)
		}
	}
	want = append(want, "ip4:net4_src:lpm", "ip4:net4_dst:lpm")
	want = append(want, "ip6:net6_src:hi", "ip6:net6_src:lo", "ip6:net6_dst:hi", "ip6:net6_dst:lo")
	slices.Sort(want)
	require.Equal(t, want, contextNames(&config.CpModule.Entity.MemoryContext))
}
