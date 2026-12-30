//go:build linux && (amd64 || arm64)

package aclshm_test

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
)

const protoGRE = 47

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

var (
	tcpHeader = aclshm.Transport{Protocol: aclshm.TransportTCP}
	udpHeader = aclshm.Transport{Protocol: aclshm.TransportUDP}
	synHeader = aclshm.Transport{
		Protocol: aclshm.TransportTCP,
		TCPFlags: aclshm.TCPFlags{Value: 1 << 1, Mask: 1<<1 | 1<<4},
	}
)

// icmpHeader matches one ICMPv4 type.
func icmpHeader(icmpType uint32) aclshm.Transport {
	return aclshm.Transport{Protocol: aclshm.TransportICMPv4, ICMPTypes: []uint32{icmpType}}
}

// anyPorts is the explicit whole port domain of an unrestricted side:
// an empty side matches nothing.
var anyPorts = filter.PortRanges{{From: 0, To: 65535}}

// anyProtos is the explicit whole IP protocol domain of a rule
// leaving the protocols unconstrained: an empty set matches nothing.
var anyProtos = filter.ProtoRanges{{From: 0, To: 255}}

// mixedRules returns a ruleset of every path the build tells apart.
//
// It holds an l2 rule, IPv4 and IPv6 rules with restricted and vacuous
// ports, TCP flags, ICMP types, a protocol without a transport byte, a
// fragment rule, a catch-all, unnamed and repeated counters, and devices
// shared between rules. Each rule counts the packets it matches.
func mixedRules() []aclshm.ACLRule {
	return []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL2, Actions: counted(aclshm.ActionAllow), Counter: "l2", Devices: filter.Devices{{Name: "port1"}}},
		{
			Kind:    aclshm.RuleKindL4,
			Actions: counted(aclshm.ActionAllow), Counter: "web", Devices: filter.Devices{{Name: "port0"}},
			Src4s: clients4, Dst4s: servers4, Transports: []aclshm.Transport{tcpHeader},
			SrcPortRanges: anyPorts,
			DstPortRanges: filter.PortRanges{{From: 80, To: 80}},
		},
		{
			Kind:    aclshm.RuleKindL4,
			Actions: counted(aclshm.ActionAllow), Src4s: any4, Dst4s: resolver4,
			Transports:    []aclshm.Transport{udpHeader, synHeader},
			SrcPortRanges: anyPorts, DstPortRanges: anyPorts,
		},
		{
			Kind:    aclshm.RuleKindL4,
			Actions: counted(aclshm.ActionAllow), Counter: "web", Src4s: any4, Dst4s: servers4,
			Src6s: any6, Dst6s: servers6,
			Transports: []aclshm.Transport{
				icmpHeader(8),
				{Protocol: aclshm.TransportICMPv6, ICMPTypes: []uint32{128}},
			},
			SrcPortRanges: anyPorts, DstPortRanges: anyPorts,
		},
		{
			Kind:    aclshm.RuleKindL4,
			Actions: counted(aclshm.ActionDeny), Devices: filter.Devices{{Name: "port0"}, {Name: "port2"}},
			Src6s: clients6, Dst6s: servers6,
			Transports:    []aclshm.Transport{synHeader},
			SrcPortRanges: anyPorts, DstPortRanges: anyPorts,
		},
		{
			Kind:    aclshm.RuleKindL4,
			Actions: counted(aclshm.ActionAllow), Counter: "dns6", Src6s: any6, Dst6s: servers6, Transports: []aclshm.Transport{udpHeader},
			SrcPortRanges: filter.PortRanges{{From: 53, To: 53}}, DstPortRanges: anyPorts,
		},
		{
			Kind:    aclshm.RuleKindL3,
			Actions: counted(aclshm.ActionAllow), Counter: "tunnels", Src4s: clients4, Dst4s: servers4,
			Src6s: clients6, Dst6s: servers6, ProtoRanges: filter.ProtoRanges{{From: protoGRE, To: protoGRE}},
		},
		{
			Kind:    aclshm.RuleKindL3,
			Actions: counted(aclshm.ActionDeny), Counter: "fragments",
			Src4s: any4, Dst4s: any4, ProtoRanges: anyProtos,
			Fragment: filter.FragmentFrag,
		},
		{
			Kind:    aclshm.RuleKindL3,
			Actions: counted(aclshm.ActionDeny), Counter: "rest",
			Src4s: any4, Dst4s: any4, Src6s: any6, Dst6s: any6,
			ProtoRanges: anyProtos,
		},
	}
}

// newOwner provides a builder arena large enough for the acl suite.
func newOwner() *agent.Agent {
	return nativetest.NewModuleAgent("acl", 16<<20)
}

// configOf returns the ACL configuration a module header opens.
func configOf(module *layout.CpModule) *layout.AclModuleConfig {
	return (*layout.AclModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration acl0 the owner built of the rules,
// freed when the test ends.
func newConfig(t *testing.T, owner *agent.Agent, rules []aclshm.ACLRule, fw4MapName, fw6MapName string, options ...aclshm.Option) *layout.AclModuleConfig {
	t.Helper()
	module, err := aclshm.NewConfig(owner, "acl0", rules, fw4MapName, fw6MapName, options...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, aclshm.FreeConfig(module)) })
	return configOf(module)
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
	module, err := aclshm.NewConfig(&agent.Agent{}, "acl0", nil, "", "", aclshm.WithClassifier("unknown"))
	require.Error(t, err)
	require.Nil(t, module)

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
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: slices.Repeat([]aclshm.ACLAction{{Kind: aclshm.ActionCount}}, 9)},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "unknown action kind",
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: []aclshm.ACLAction{{Kind: aclshm.ActionLog + 1}}},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "IP protocol number exceeds one byte",
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL3, Src4s: any4, ProtoRanges: filter.ProtoRanges{{To: 256}}},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "IP ranges and typed transports on the same IP rule",
			rule: aclshm.ACLRule{
				Kind:  aclshm.RuleKindL4,
				Src4s: any4, Dst4s: any4, ProtoRanges: anyProtos,
				Transports: []aclshm.Transport{{Protocol: aclshm.TransportUDP}},
			},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "typed transport on an L2 rule",
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Transports: []aclshm.Transport{{Protocol: aclshm.TransportUDP}}},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "unknown transport protocol",
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL4, Transports: []aclshm.Transport{{Protocol: 99}}},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "tcp flags value exceeds its mask",
			rule: aclshm.ACLRule{
				Kind: aclshm.RuleKindL4,
				Transports: []aclshm.Transport{{
					Protocol: aclshm.TransportTCP,
					TCPFlags: aclshm.TCPFlags{Value: 1, Mask: 0},
				}},
			},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "icmp type exceeds one byte",
			rule: aclshm.ACLRule{
				Kind: aclshm.RuleKindL4,
				Transports: []aclshm.Transport{{
					Protocol:  aclshm.TransportICMPv4,
					ICMPTypes: []uint32{256},
				}},
			},
			want: aclshm.ErrInvalidRule,
		},
		{
			name: "udp rejects icmp fields",
			rule: aclshm.ACLRule{
				Kind: aclshm.RuleKindL4,
				Transports: []aclshm.Transport{{
					Protocol:  aclshm.TransportUDP,
					ICMPTypes: []uint32{},
				}},
			},
			want: aclshm.ErrInvalidRule,
		},
		{name: "counter name too long", rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: allow, Counter: long}, want: cpconfig.ErrInvalidName},
		{name: "counter name with a NUL byte", rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: allow, Counter: "a\x00b"}, want: cpconfig.ErrInvalidName},
		{
			name: "device name too long",
			rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: allow, Devices: filter.Devices{{Name: long[:filter.MaxDeviceNameLen]}}},
			want: cpconfig.ErrInvalidName,
		},
		{name: "ipv4 map name too long", rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: allow}, fw4: long, want: cpconfig.ErrInvalidName},
		{name: "ipv6 map name too long", rule: aclshm.ACLRule{Kind: aclshm.RuleKindL2, Actions: allow}, fw6: long, want: cpconfig.ErrInvalidName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := cmp.Or(tc.config, "acl0")

			_, err := aclshm.NewConfig(&agent.Agent{}, config, append(mixedRules(), tc.rule), tc.fw4, tc.fw6)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewConfig_RefusesOversizedGraph verifies that a policy exceeding
// the graph build limit is reported as an invalid rule and leaves no state.
func Test_NewConfig_RefusesOversizedGraph(t *testing.T) {
	// With 2048 devices and 2048 source ports, 256 ICMP types and TCP
	// push the root past 4 GiB before any graph pages are allocated.
	rules := make([]aclshm.ACLRule, 2048)
	for idx := range rules {
		port := uint16(idx)
		rules[idx] = aclshm.ACLRule{
			Kind:    aclshm.RuleKindL4,
			Actions: allow, Counter: "shared",
			Devices: filter.Devices{{Name: fmt.Sprintf("port%d", idx)}},
			Src4s:   any4, Dst4s: any4,
			Transports:    []aclshm.Transport{tcpHeader, icmpHeader(uint32(idx % 256))},
			SrcPortRanges: filter.PortRanges{{From: port, To: port}},
			DstPortRanges: anyPorts,
		}
	}
	for _, classifier := range []aclshm.Classifier{aclshm.ClassifierDAG, aclshm.ClassifierLanes} {
		t.Run(string(classifier), func(t *testing.T) {
			owner := newOwner()
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)

			module, err := aclshm.NewConfig(owner, "acl0", rules, "", "", aclshm.WithClassifier(classifier))

			require.ErrorIs(t, err, aclshm.ErrInvalidRule)
			require.Nil(t, module)
			requireAgentAsFound(t, owner, free)
		})
	}
}

func classifiers() []aclshm.Classifier {
	return []aclshm.Classifier{aclshm.ClassifierRFC, aclshm.ClassifierDAG, aclshm.ClassifierLanes}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build the
// agent's memory runs out for at any of its allocations fails as
// exhausted and gives the agent back every byte, unlinks its memory
// contexts and returns its hold on the agent.
//
// Every allocation fails in turn until the build succeeds, and the built
// configuration's free does the same.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	for _, classifier := range classifiers() {
		t.Run(string(classifier), func(t *testing.T) {
			checkClassifierCleanup(t, classifier)
		})
	}
}

// checkClassifierCleanup fails each allocation in a dual-family build.
func checkClassifierCleanup(t *testing.T, classifier aclshm.Classifier) {
	t.Helper()
	owner := newOwner()
	rules := mixedRules()

	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
		module, err := aclshm.NewConfig(owner, "acl0", rules, "fw4", "fw6", aclshm.WithClassifier(classifier))
		if err == nil {
			err = aclshm.FreeConfig(module)
			require.NoError(t, err)
		}
		requireAgentAsFound(t, owner, free)
		return err
	})
}

// Test_NewConfig_RegistersModuleCounters verifies that a configuration
// registers the counters every module has and then the ACL counters in
// C's order and sizes, and records the index of each.
func Test_NewConfig_RegistersModuleCounters(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "")

	names := counterNames(&config.CpModule.CounterRegistry)
	require.Equal(t, []string{
		"rx/2", "tx/2", "drop/2", "reschedule/2",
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
	require.Equal(t, want, counterNames(&config.CpModule.CounterRegistry)[4:])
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
	config := newConfig(t, newOwner(), []aclshm.ACLRule{{Kind: aclshm.RuleKindL2, Actions: kinds}, {Kind: aclshm.RuleKindL2, Actions: deny}}, "", "")

	targets := unsafe.Slice(config.Targets.Get(), config.TargetCount)
	require.Len(t, targets, 2)
	require.Equal(t, uint64(6), targets[0].ActionCount)
	require.Equal(t, [8]uint64{5, 2, 3, 4, 1, 0, 0, 0}, targets[0].Actions)
	require.Equal(t, uint64(1), targets[1].ActionCount)
	require.Equal(t, [8]uint64{1}, targets[1].Actions)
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

// Test_NewConfig_GraphPortClasses verifies that a restriction in one
// address family leaves the other family's port class unchanged.
func Test_NewConfig_GraphPortClasses(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules(), "", "", aclshm.WithClassifier(aclshm.ClassifierDAG))
	source4 := &config.ClassifierPorts4.SrcAttr.Line
	destination4 := &config.ClassifierPorts4.DstAttr.Line
	source6 := &config.ClassifierPorts6.SrcAttr.Line
	destination6 := &config.ClassifierPorts6.DstAttr.Line

	// Only IPv4 restricts destination port 80. Only IPv6 restricts
	// source port 53.
	for _, tc := range []struct {
		name                     string
		port                     uint16
		restricted, unrestricted *layout.Vline
	}{
		{"destination", 80, destination4, destination6},
		{"source", 53, source6, source4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restricted := unsafe.Slice(tc.restricted.Values.Get(), tc.restricted.Size)
			unrestricted := unsafe.Slice(tc.unrestricted.Values.Get(), tc.unrestricted.Size)
			require.NotEqual(t, restricted[tc.port], restricted[tc.port+1])
			require.Equal(t, unrestricted[tc.port], unrestricted[tc.port+1])
		})
	}
}

// Test_NewConfig_NamesMemoryContexts verifies that each classifier
// charges its memory to the corresponding family and role.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	for _, classifier := range classifiers() {
		t.Run(string(classifier), func(t *testing.T) {
			config := newConfig(t, newOwner(), mixedRules(), "", "", aclshm.WithClassifier(classifier))
			want := []string{
				"l2:device:line", "l2:rules",
				"ip4:net4_src:lpm", "ip4:net4_dst:lpm",
				"ip6:net6_src:hi", "ip6:net6_src:lo", "ip6:net6_dst:hi", "ip6:net6_dst:lo",
			}
			roles := []string{"device:line", "ipproto:line", "src_port:line", "dst_port:line"}
			switch classifier {
			case aclshm.ClassifierLanes:
				roles = append(roles, "lanes")
			case aclshm.ClassifierDAG:
				roles = append(roles, "graph")
			default:
				want = append(want, "ip6:dst_mid:table")
				roles = append(roles,
					"nets_joint:table", "mid_joint:table", "proto_joint:table",
					"plain_ipproto:line", "plain_proto_joint:table", "ipfrag:table", "root_joint:table",
					"ports_joint:table", "udp_root_joint", "tcp_flags:line",
					"tcp_root_joint", "icmp_type:line", "icmp_root_joint", "tcp_vac_joint", "udp_vac_rules",
				)
			}
			for _, family := range []string{"ip4", "ip6"} {
				for _, role := range roles {
					want = append(want, family+":"+role)
				}
			}
			slices.Sort(want)
			require.Equal(t, want, contextNames(&config.CpModule.Entity.MemoryContext))
		})
	}
}

// Test_ACLModuleConfig_OverlongCounterReturnsErrorAndAllowsRetry verifies that
// repeated counter registration failures leave a valid config compilable.
func Test_ACLModuleConfig_OverlongCounterReturnsErrorAndAllowsRetry(t *testing.T) {
	owner := nativetest.NewModuleAgent("acl", 8<<20)
	rule := aclshm.ACLRule{
		Kind:    aclshm.RuleKindL2,
		Actions: []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
		Counter: strings.Repeat("a", 128),
	}

	for range 20 {
		config, err := aclshm.NewConfig(owner, "counter-boundary", []aclshm.ACLRule{rule}, "", "")
		require.ErrorIs(t, err, cpconfig.ErrInvalidName)
		require.Nil(t, config)

		validRule := rule
		validRule.Counter = strings.Repeat("a", 127)
		config, err = aclshm.NewConfig(owner, "counter-boundary", []aclshm.ACLRule{validRule}, "", "")
		require.NoError(t, err)
		require.NoError(t, aclshm.FreeConfig(config))
	}
}

// Test_ACLModuleConfig_CounterAllocationFailureAllowsRetry verifies that
// counter allocation failures leave a smaller configuration compilable.
func Test_ACLModuleConfig_CounterAllocationFailureAllowsRetry(t *testing.T) {
	// The agent fits the recovery compiles, while the full ruleset must
	// still exhaust counter storage.
	owner := nativetest.NewModuleAgent("acl", 8<<20)
	rules := make([]aclshm.ACLRule, 65536)
	for idx := range rules {
		rules[idx] = aclshm.ACLRule{
			Kind:    aclshm.RuleKindL2,
			Actions: []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
			Counter: fmt.Sprintf("counter-%d", idx),
		}
	}

	for range 20 {
		config, err := aclshm.NewConfig(owner, "counter-allocation", rules, "", "")
		require.ErrorIs(t, err, shmalloc.ErrNoMemory)
		require.Nil(t, config)

		config, err = aclshm.NewConfig(owner, "counter-allocation", rules[:1], "", "")
		require.NoError(t, err)
		require.NoError(t, aclshm.FreeConfig(config))
	}
}

// Full-range port catch-alls resolve on the plain
// path, yet their networks split the network core the port paths share.
//
// The root joint of a port path joins the core classes with the port
// classes of the port restricted rules. It spans only the core classes
// those rules tell apart, so the catch-alls share one row; a joint over
// the whole core grows with the product of both class spaces instead of
// the ruleset.
const (
	// Each catch-all owns a core class and each restricted rule a port
	// class; the restricted rules of a path share one core footprint.
	catchAllVacuous    = 2048
	catchAllRestricted = 2048

	// The agent holds the compile peak with a third to spare; the joints
	// over the whole core need more than three times the agent.
	catchAllAgent = 16 * datasize.MB
)

var allPorts = filter.PortRanges{{From: 0, To: 65535}}

// catchAllProto alternates the rules between TCP and UDP, so the port
// restricted rules give both transport paths a root joint to pin.
func catchAllProto(idx int) []aclshm.Transport {
	if idx%2 == 0 {
		return []aclshm.Transport{tcpHeader}
	}
	return []aclshm.Transport{udpHeader}
}

// catchAllRuleset builds the port restricted rules followed by the
// full-range port catch-alls.
//
// Each restricted rule takes one destination port over one shared
// network, each catch-all one network inside it.
func catchAllRuleset() []aclshm.ACLRule {
	shared := []xnetip.BiContiguous{xnetip.MustParseBiContiguous("3fff::/20")}
	anyNetwork := []xnetip.BiContiguous{xnetip.MustParseBiContiguous("::/0")}
	devices := filter.Devices{{Name: "port0"}}

	rules := make([]aclshm.ACLRule, 0, catchAllRestricted+catchAllVacuous)
	for idx := range catchAllRestricted {
		port := uint16(1024 + idx)
		rules = append(rules, aclshm.ACLRule{
			Kind:          aclshm.RuleKindL4,
			Devices:       devices,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionDeny}},
			Transports:    catchAllProto(idx),
			SrcPortRanges: allPorts,
			DstPortRanges: filter.PortRanges{{From: port, To: port}},
			Src6s:         shared,
			Dst6s:         anyNetwork,
		})
	}
	for idx := range catchAllVacuous {
		network := xnetip.MustParseBiContiguous(
			fmt.Sprintf("3fff:0:%x::/48", idx),
		)
		rules = append(rules, aclshm.ACLRule{
			Kind:          aclshm.RuleKindL4,
			Devices:       devices,
			Actions:       []aclshm.ACLAction{{Kind: aclshm.ActionAllow}},
			Transports:    catchAllProto(idx),
			SrcPortRanges: allPorts,
			DstPortRanges: allPorts,
			Src6s:         []xnetip.BiContiguous{network},
			Dst6s:         anyNetwork,
		})
	}
	return rules
}

// Test_ACLModuleConfig_PortCatchAllsStayBounded verifies that full-range
// port catch-alls splitting the network core compile within a small agent.
//
// No root joint may span the core classes only the catch-alls tell apart.
func Test_ACLModuleConfig_PortCatchAllsStayBounded(t *testing.T) {
	agent := nativetest.NewModuleAgent("acl", int(catchAllAgent))

	module, err := aclshm.NewConfig(agent, "catchall", catchAllRuleset(), "", "")
	require.NoError(t, err)

	used := uint64(catchAllAgent) - agent.FreeSize()
	t.Logf("compiled within %s agent: %s used", catchAllAgent, datasize.ByteSize(used))
	require.Less(
		t, used, uint64(catchAllAgent)*7/8,
		"the catch-all ruleset must stay well below the agent budget",
	)

	require.NoError(t, aclshm.FreeConfig(module))
}

// Test_CatchAllRuleset_DistinctClasses verifies that every catch-all lists
// its own network and every port restricted rule its own destination port.
func Test_CatchAllRuleset_DistinctClasses(t *testing.T) {
	networks := map[xnetip.BiContiguous]struct{}{}
	ports := map[filter.PortRange]struct{}{}
	for _, rule := range catchAllRuleset() {
		if slices.Equal(rule.DstPortRanges, allPorts) {
			networks[rule.Src6s[0]] = struct{}{}
			continue
		}
		ports[rule.DstPortRanges[0]] = struct{}{}
	}

	require.Len(t, networks, catchAllVacuous)
	require.Len(t, ports, catchAllRestricted)
}

// Test_NewConfig_IPv6DestinationDecisions verifies that only the destination
// with an unconditional network winner can bypass the source lookup.
func Test_NewConfig_IPv6DestinationDecisions(t *testing.T) {
	config := newConfig(t, newOwner(), []aclshm.ACLRule{
		{Kind: aclshm.RuleKindL3, Actions: allow, Src6s: any6, Dst6s: servers6, ProtoRanges: anyProtos},
		{Kind: aclshm.RuleKindL3, Actions: deny, Src6s: clients6, Dst6s: any6, ProtoRanges: anyProtos},
	}, "", "")
	core := &config.ClassifierCore6
	decisions := classifytest.Table(&core.DstMid)
	require.Len(t, decisions, 1)
	require.Len(t, decisions[0], 3)
	require.EqualValues(t, 1, decisions[0][0])
	pairs := classifytest.Table(&core.NetsJoint)
	require.Len(t, pairs, 2)
	middle := classifytest.Table(&core.MidJoint)[0]
	for column, decision := range decisions[0][1:] {
		first, second := middle[pairs[0][column]], middle[pairs[1][column]]
		if first == second {
			require.Equal(t, first, decision)
		} else {
			require.Equal(t, ^uint32(0), decision)
		}
	}
}
