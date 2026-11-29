//go:build linux && (amd64 || arm64)

package routemplsshm_test

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsshm"
)

// tunnel returns a weighted tunnel nexthop between the addresses,
// counted under the counter.
func tunnel(source, destination string, label uint32, weight uint64, counter string) routemplsshm.Nexthop {
	return routemplsshm.Nexthop{
		Kind:        routemplsshm.KindTun,
		Source:      netip.MustParseAddr(source),
		Destination: netip.MustParseAddr(destination),
		MPLSLabel:   label,
		Weight:      weight,
		Counter:     counter,
	}
}

// noRoute returns the nexthop of a default rule: no tunnel, counted under
// the counter.
func noRoute(counter string) routemplsshm.Nexthop {
	return routemplsshm.Nexthop{Kind: routemplsshm.KindNone, Weight: 1, Counter: counter}
}

// dst4 returns the IPv4 destination match set of one network.
func dst4(prefix string) []xnetip.Contiguous[xnetip.Network4] {
	return []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(prefix)}
}

// dst6 returns the IPv6 destination match set of one network.
func dst6(prefix string) []xnetip.BiContiguous {
	return []xnetip.BiContiguous{xnetip.MustParseBiContiguous(prefix)}
}

// mixedRules returns a ruleset in the shape the service builds, longest
// prefix first and the two defaults last.
//
// It holds a weighted IPv4 rule, an IPv6 rule, a rule of both families
// whose prefixes cover the first two, with a zero-weight nexthop and a
// counter an earlier rule names, and the two defaults without a tunnel.
func mixedRules() []routemplsshm.Rule {
	return []routemplsshm.Rule{
		{
			Dst4s: dst4("10.1.0.0/16"),
			Nexthops: []routemplsshm.Nexthop{
				tunnel("4.2.4.2", "10.12.1.1", 45, 1, "tun4"),
				tunnel("4.2.4.2", "10.12.1.2", 46, 3, "tun4alt"),
			},
		},
		{
			Dst6s:    dst6("2001:db8:1::/48"),
			Nexthops: []routemplsshm.Nexthop{tunnel("2424::1212", "ccee::11", 47, 2, "tun6")},
		},
		{
			Dst4s: dst4("10.0.0.0/8"),
			Dst6s: dst6("2001:db8::/32"),
			Nexthops: []routemplsshm.Nexthop{
				tunnel("4.2.4.2", "10.12.1.1", 45, 1, "tun4"),
				tunnel("2424::1212", "ccee::12", 48, 0, "zero"),
			},
		},
		{Dst4s: dst4("0.0.0.0/0"), Nexthops: []routemplsshm.Nexthop{noRoute("no route mpls v4")}},
		{Dst6s: dst6("::/0"), Nexthops: []routemplsshm.Nexthop{noRoute("no route mpls v6")}},
	}
}

// ownerMemory is what the memory of a test's agent holds before its
// arena: a dataplane zone header whose module table names route-mpls, and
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
// the route-mpls module, all in one block of Go memory that the relative
// pointers stay within.
func newOwner() *agent.Agent {
	backing := make([]byte, ownerArena)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "route-mpls")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the route-mpls configuration a module header opens.
func configOf(module *layout.CpModule) *layout.RouteMplsModuleConfig {
	return (*layout.RouteMplsModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration mpls0 the owner built of the rules,
// freed when the test ends.
func newConfig(t *testing.T, owner *agent.Agent, rules []routemplsshm.Rule) *layout.RouteMplsModuleConfig {
	t.Helper()
	module, err := routemplsshm.NewConfig(owner, "mpls0", rules)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, routemplsshm.FreeConfig(module)) })
	return configOf(module)
}

// targets returns the targets of a configuration, in rule order.
func targets(config *layout.RouteMplsModuleConfig) []*layout.RouteMplsTarget {
	slots := unsafe.Slice(config.Targets.Get(), config.TargetCount)
	out := make([]*layout.RouteMplsTarget, len(slots))
	for idx := range slots {
		out[idx] = slots[idx].Get()
	}
	return out
}

// nexthops returns the nexthops of a target, in nexthop order.
func nexthops(target *layout.RouteMplsTarget) []layout.RouteMplsNexthop {
	return unsafe.Slice(target.Nexthops.Get(), target.NexthopCount)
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
	// withNexthop returns the mixed rules with one more rule of the
	// nexthop.
	withNexthop := func(nexthops ...routemplsshm.Nexthop) []routemplsshm.Rule {
		return append(mixedRules(), routemplsshm.Rule{Dst4s: dst4("192.0.2.0/24"), Nexthops: nexthops})
	}
	cases := []struct {
		name   string
		config string
		rules  []routemplsshm.Rule
		want   error
	}{
		{
			name:   "module name without room for its terminator",
			config: strings.Repeat("n", len(layout.CpModule{}.Name)),
			rules:  mixedRules(),
			want:   cpconfig.ErrInvalidName,
		},
		{name: "module name with a NUL byte", config: "mpls\x000", rules: mixedRules(), want: cpconfig.ErrInvalidName},
		{name: "no rules", rules: []routemplsshm.Rule{}, want: routemplsshm.ErrInvalidRule},
		{name: "rule without nexthops", rules: withNexthop(), want: routemplsshm.ErrInvalidRule},
		{
			name:  "unknown nexthop kind",
			rules: withNexthop(routemplsshm.Nexthop{Kind: routemplsshm.KindTun + 1, Weight: 1, Counter: "c"}),
			want:  routemplsshm.ErrInvalidRule,
		},
		{
			name:  "IPv4 source of an IPv6 tunnel",
			rules: withNexthop(tunnel("4.2.4.2", "ccee::11", 1, 1, "c")),
			want:  routemplsshm.ErrInvalidRule,
		},
		{
			name:  "tunnel without addresses",
			rules: withNexthop(routemplsshm.Nexthop{Kind: routemplsshm.KindTun, Weight: 1, Counter: "c"}),
			want:  routemplsshm.ErrInvalidRule,
		},
		{
			name: "weights one over the selection map's slots",
			rules: withNexthop(
				tunnel("4.2.4.2", "10.12.1.1", 1, routemplsshm.MaxMapSlots, "a"),
				tunnel("4.2.4.2", "10.12.1.2", 2, 1, "b"),
			),
			want: routemplsshm.ErrInvalidRule,
		},
		{
			name: "weights wrapping 64 bits",
			rules: withNexthop(
				tunnel("4.2.4.2", "10.12.1.1", 1, 1<<63, "a"),
				tunnel("4.2.4.2", "10.12.1.2", 2, 1<<63, "b"),
			),
			want: routemplsshm.ErrInvalidRule,
		},
		{
			name:  "counter name without room for its terminator",
			rules: withNexthop(noRoute(strings.Repeat("c", 128))),
			want:  cpconfig.ErrInvalidName,
		},
		{name: "counter name with a NUL byte", rules: withNexthop(noRoute("a\x00b")), want: cpconfig.ErrInvalidName},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := cmp.Or(tc.config, "mpls0")

			_, err := routemplsshm.NewConfig(&agent.Agent{}, config, tc.rules)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build the
// agent's memory runs out for at any of its allocations fails as
// exhausted and gives the agent back every byte, unlinks its memory
// contexts and returns its hold on the agent.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner()
	rules := mixedRules()

	failed := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := routemplsshm.NewConfig(owner, "mpls0", rules)
		if err == nil {
			err = routemplsshm.FreeConfig(module)
			require.NoError(t, err)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})

	require.NotZero(t, failed)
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

// Test_NewConfig_RegistersNexthopCounters verifies that every nexthop
// counts packets and bytes under its counter name in the module's
// "routes" runtime registry, in rule and nexthop order, a repeated name
// sharing one counter.
func Test_NewConfig_RegistersNexthopCounters(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	registries := unsafe.Slice(config.CpModule.RuntimeCounterRegistries.Get(), config.CpModule.RuntimeCounterRegistryCount)
	require.Less(t, config.RoutesRegistryIdx, uint64(len(registries)))
	routes := registries[config.RoutesRegistryIdx].Get()
	require.Equal(t, "routes", shm.String(routes.Tag[:]))
	require.Equal(t, []string{
		"tun4/2", "tun4alt/2", "tun6/2", "zero/2", "no route mpls v4/2", "no route mpls v6/2",
	}, counterNames(&routes.Registry))
	var ids [][]uint64
	for _, target := range targets(config) {
		var rule []uint64
		for _, nexthop := range nexthops(target) {
			rule = append(rule, nexthop.CounterId)
		}
		ids = append(ids, rule)
	}
	require.Equal(t, [][]uint64{{0, 1}, {2}, {0, 3}, {4}, {5}}, ids)
}

// Test_NewConfig_RegistersLongestCounterName verifies that a counter name
// one byte short of its field is registered whole.
func Test_NewConfig_RegistersLongestCounterName(t *testing.T) {
	name := strings.Repeat("c", 127)
	config := newConfig(t, newOwner(), []routemplsshm.Rule{
		{Dst4s: dst4("0.0.0.0/0"), Nexthops: []routemplsshm.Nexthop{noRoute(name)}},
	})

	routes := unsafe.Slice(config.CpModule.RuntimeCounterRegistries.Get(), config.CpModule.RuntimeCounterRegistryCount)[config.RoutesRegistryIdx].Get()
	require.Equal(t, []string{name + "/2"}, counterNames(&routes.Registry))
}

// Test_NewConfig_FillsSelectionMaps verifies that each target's selection
// map holds one slot per unit of weight, each naming its nexthop, in
// nexthop order, so a zero weight takes no slot.
func Test_NewConfig_FillsSelectionMaps(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	var maps [][]uint64
	for _, target := range targets(config) {
		maps = append(maps, slices.Clone(target.NexthopMap(int(target.NexthopMapSize))))
	}
	require.Equal(t, [][]uint64{{0, 1, 1, 1}, {0, 0}, {0}, {0}, {0}}, maps)
}

// nexthopView is a nexthop as the dataplane reads it, its tunnel ends
// taken by the family its type names.
type nexthopView struct {
	Type        uint64
	Label       uint32
	Source      netip.Addr
	Destination netip.Addr
}

// viewNexthop reads a nexthop's type, label and tunnel ends.
func viewNexthop(nexthop *layout.RouteMplsNexthop) nexthopView {
	tunnel := unsafe.Slice((*byte)(unsafe.Pointer(&nexthop.Anonymous8)), unsafe.Sizeof(nexthop.Anonymous8))
	view := nexthopView{Type: uint64(nexthop.Type), Label: nexthop.MplsLabel}
	switch view.Type {
	case layout.RouteMplsNexthopTypeV4:
		view.Source = netip.AddrFrom4([4]byte(tunnel[0:4]))
		view.Destination = netip.AddrFrom4([4]byte(tunnel[4:8]))
	case layout.RouteMplsNexthopTypeV6:
		view.Source = netip.AddrFrom16([16]byte(tunnel[0:16]))
		view.Destination = netip.AddrFrom16([16]byte(tunnel[16:32]))
	}
	return view
}

// Test_NewConfig_WritesNexthops verifies that each nexthop holds the type
// of its tunnel's family, its tunnel ends and its label, and a nexthop
// without a tunnel the type that passes packets on.
func Test_NewConfig_WritesNexthops(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	var views [][]nexthopView
	for _, target := range targets(config) {
		var rule []nexthopView
		for idx := range nexthops(target) {
			rule = append(rule, viewNexthop(&nexthops(target)[idx]))
		}
		views = append(views, rule)
	}
	v4 := func(source, destination string, label uint32) nexthopView {
		return nexthopView{layout.RouteMplsNexthopTypeV4, label, netip.MustParseAddr(source), netip.MustParseAddr(destination)}
	}
	v6 := func(source, destination string, label uint32) nexthopView {
		return nexthopView{layout.RouteMplsNexthopTypeV6, label, netip.MustParseAddr(source), netip.MustParseAddr(destination)}
	}
	none := nexthopView{Type: layout.RouteMplsNexthopTypeNone}
	require.Equal(t, [][]nexthopView{
		{v4("4.2.4.2", "10.12.1.1", 45), v4("4.2.4.2", "10.12.1.2", 46)},
		{v6("2424::1212", "ccee::11", 47)},
		{v4("4.2.4.2", "10.12.1.1", 45), v6("2424::1212", "ccee::12", 48)},
		{none},
		{none},
	}, views)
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

// Test_NewConfig_NamesMemoryContexts verifies that the classifiers of a
// configuration hold their memory in contexts under the module's, named
// after the family and the role of each.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	config := newConfig(t, newOwner(), mixedRules())

	want := []string{"ip4:net4_dst:lpm", "ip4:rules", "ip6:net6_dst:hi", "ip6:net6_dst:lo", "ip6:rules"}
	slices.Sort(want)
	require.Equal(t, want, contextNames(&config.CpModule.Entity.MemoryContext))
}

// Benchmark_NewConfig measures building a route-mpls configuration of
// 1024 IPv4 and 1024 IPv6 prefixes with two weighted nexthops each and
// the two defaults; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	var rules []routemplsshm.Rule
	for idx := range 1024 {
		rules = append(rules,
			routemplsshm.Rule{
				Dst4s: dst4(fmt.Sprintf("10.%d.%d.0/24", idx/256, idx%256)),
				Nexthops: []routemplsshm.Nexthop{
					tunnel("4.2.4.2", "10.12.1.1", 45, 1, "tun4"),
					tunnel("4.2.4.2", "10.12.1.2", 46, 3, "tun4alt"),
				},
			},
			routemplsshm.Rule{
				Dst6s: dst6(fmt.Sprintf("2001:db8:%x::/48", idx)),
				Nexthops: []routemplsshm.Nexthop{
					tunnel("2424::1212", "ccee::11", 47, 1, "tun6"),
					tunnel("2424::1212", "ccee::12", 48, 3, "tun6alt"),
				},
			},
		)
	}
	rules = append(rules,
		routemplsshm.Rule{Dst4s: dst4("0.0.0.0/0"), Nexthops: []routemplsshm.Nexthop{noRoute("no route mpls v4")}},
		routemplsshm.Rule{Dst6s: dst6("::/0"), Nexthops: []routemplsshm.Nexthop{noRoute("no route mpls v6")}},
	)
	owner := newOwner()
	for b.Loop() {
		module, err := routemplsshm.NewConfig(owner, "mpls0", rules)
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, routemplsshm.FreeConfig(module))
		b.StartTimer()
	}
}
