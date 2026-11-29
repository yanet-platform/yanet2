//go:build linux && (amd64 || arm64)

package dscpshm_test

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscppb/v1"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
)

// prefixes parses the prefixes of a test configuration.
func prefixes(values ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		out = append(out, netip.MustParsePrefix(value))
	}
	return out
}

// fullConfig returns a configuration populating both directions in both
// families, marking always with mark 46.
func fullConfig() dscpshm.Config {
	return dscpshm.Config{
		SourcePrefixes4:      prefixes("192.0.2.0/24"),
		SourcePrefixes6:      prefixes("2001:db8:1::/48"),
		DestinationPrefixes4: prefixes("198.51.100.0/24"),
		DestinationPrefixes6: prefixes("2001:db8:2::/48"),
		Flag:                 uint8(layout.DscpMarkAlways),
		Mark:                 46,
	}
}

// manyPrefixes returns count /25 prefixes over distinct second octets,
// each splitting two pages off an ipv4 tree, so 40 of them outgrow the
// tree's first page chunk.
func manyPrefixes(count int) []netip.Prefix {
	out := make([]netip.Prefix, 0, count)
	for idx := range count {
		out = append(out, netip.MustParsePrefix(fmt.Sprintf("10.%d.%d.128/25", idx, idx%7)))
	}
	return out
}

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose module table names dscp, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Agent   layout.Agent
}

// ownerArena is the size of a test agent's memory, enough for the trees
// of the benchmark's prefixes.
const ownerArena = 32 << 20

// newOwner returns an agent over an arena serving a dataplane that knows
// dscp, all in one block of Go memory the relative pointers stay within.
func newOwner() *agent.Agent {
	backing := make([]byte, ownerArena)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "dscp")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the dscp configuration a module header opens.
func configOf(module *layout.CpModule) *layout.DscpModuleConfig {
	return (*layout.DscpModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration dscp0 a fresh owner built, freed
// when the test ends.
func newConfig(t *testing.T, config dscpshm.Config) *layout.DscpModuleConfig {
	t.Helper()
	module, err := dscpshm.NewConfig(newOwner(), "dscp0", config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dscpshm.FreeConfig(module)) })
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

// Test_NewConfig_RefusesInvalidRequest verifies that a module name, a
// prefix, a mode or a mark the build cannot take is refused before
// anything is allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewConfig_RefusesInvalidRequest(t *testing.T) {
	// with returns the full configuration changed by the edit.
	with := func(edit func(*dscpshm.Config)) dscpshm.Config {
		config := fullConfig()
		edit(&config)
		return config
	}
	cases := []struct {
		name   string
		module string
		config dscpshm.Config
		want   error
	}{
		{
			name:   "module name without room for its terminator",
			module: strings.Repeat("n", len(layout.CpModule{}.Name)),
			config: fullConfig(),
			want:   cpconfig.ErrInvalidName,
		},
		{name: "module name with a NUL byte", module: "dscp\x000", config: fullConfig(), want: cpconfig.ErrInvalidName},
		{
			name: "zero prefix",
			config: with(func(config *dscpshm.Config) {
				config.SourcePrefixes4 = append(config.SourcePrefixes4, netip.Prefix{})
			}),
			want: dscpshm.ErrInvalidConfig,
		},
		{
			name: "prefix longer than its address",
			config: with(func(config *dscpshm.Config) {
				config.DestinationPrefixes4 = []netip.Prefix{netip.PrefixFrom(netip.MustParseAddr("10.0.0.0"), 33)}
			}),
			want: dscpshm.ErrInvalidConfig,
		},
		{
			name: "ipv6 prefix in the ipv4 source list",
			config: with(func(config *dscpshm.Config) {
				config.SourcePrefixes4 = append(config.SourcePrefixes4, prefixes("2001:db8::/32")...)
			}),
			want: dscpshm.ErrInvalidConfig,
		},
		{
			name: "ipv4 prefix in the ipv6 destination list",
			config: with(func(config *dscpshm.Config) {
				config.DestinationPrefixes6 = append(config.DestinationPrefixes6, prefixes("10.0.0.0/8")...)
			}),
			want: dscpshm.ErrInvalidConfig,
		},
		{
			name:   "mode past always",
			config: with(func(config *dscpshm.Config) { config.Flag = uint8(layout.DscpMarkAlways) + 1 }),
			want:   dscpshm.ErrInvalidConfig,
		},
		{
			name:   "mark past six bits",
			config: with(func(config *dscpshm.Config) { config.Mark = 64 }),
			want:   dscpshm.ErrInvalidConfig,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dscpshm.NewConfig(&agent.Agent{}, cmp.Or(tc.module, "dscp0"), tc.config)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build failing
// at any of its allocations fails as exhausted and leaves no trace.
//
// The ipv4 source prefixes outgrow a page chunk of their tree. The agent
// gets back every byte, its memory contexts unlinked and its hold
// returned.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner()
	config := fullConfig()
	config.SourcePrefixes4 = manyPrefixes(40)

	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := dscpshm.NewConfig(owner, "dscp0", config)
		if err == nil {
			err = dscpshm.FreeConfig(module)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})
}

// matched returns the address ranges a tree maps to a match, adjacent
// stretches joined, as "first-last".
func matched(tree *layout.Lpm, keySize int) []string {
	type span struct{ From, To netip.Addr }
	var spans []span
	lpm.Walk(tree, keySize, func(from, to []byte, value uint32) {
		if value != 1 {
			return
		}
		first, _ := netip.AddrFromSlice(from)
		last, _ := netip.AddrFromSlice(to)
		if len(spans) > 0 && spans[len(spans)-1].To.Next() == first {
			spans[len(spans)-1].To = last
			return
		}
		spans = append(spans, span{From: first, To: last})
	})
	out := make([]string, 0, len(spans))
	for _, span := range spans {
		out = append(out, span.From.String()+"-"+span.To.String())
	}
	return out
}

// Test_NewConfig_MapsPrefixesToTrees verifies that each tree matches the
// networks of its direction and family, host bits cleared, and nothing
// else.
func Test_NewConfig_MapsPrefixesToTrees(t *testing.T) {
	cases := []struct {
		name   string
		config dscpshm.Config
		// want holds the ranges of the source ipv4, source ipv6,
		// destination ipv4 and destination ipv6 trees.
		want [4][]string
	}{
		{name: "no prefixes", want: [4][]string{{}, {}, {}, {}}},
		{
			name:   "nested prefixes",
			config: dscpshm.Config{SourcePrefixes4: prefixes("10.1.0.0/16", "10.0.0.0/8", "192.0.2.0/25")},
			want:   [4][]string{{"10.0.0.0-10.255.255.255", "192.0.2.0-192.0.2.127"}, {}, {}, {}},
		},
		{
			name:   "host bits",
			config: dscpshm.Config{DestinationPrefixes4: prefixes("198.51.100.77/24")},
			want:   [4][]string{{}, {}, {"198.51.100.0-198.51.100.255"}, {}},
		},
		{
			name:   "ipv6 host bits",
			config: dscpshm.Config{SourcePrefixes6: prefixes("2001:db8::1/64")},
			want:   [4][]string{{}, {"2001:db8::-2001:db8::ffff:ffff:ffff:ffff"}, {}, {}},
		},
		{
			name:   "default routes",
			config: dscpshm.Config{DestinationPrefixes4: prefixes("0.0.0.0/0"), DestinationPrefixes6: prefixes("::/0")},
			want: [4][]string{
				{}, {},
				{"0.0.0.0-255.255.255.255"},
				{"::-ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},
			},
		},
		{
			name:   "every direction and family",
			config: fullConfig(),
			want: [4][]string{
				{"192.0.2.0-192.0.2.255"},
				{"2001:db8:1::-2001:db8:1:ffff:ffff:ffff:ffff:ffff"},
				{"198.51.100.0-198.51.100.255"},
				{"2001:db8:2::-2001:db8:2:ffff:ffff:ffff:ffff:ffff"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newConfig(t, tc.config)

			require.Equal(t, tc.want, [4][]string{
				matched(&config.SourceLpmV4, 4),
				matched(&config.SourceLpmV6, 16),
				matched(&config.DestinationLpmV4, 4),
				matched(&config.DestinationLpmV6, 16),
			})
		})
	}
}

// Test_NewConfig_MapsPrefixesPastPageChunk verifies that prefixes
// outgrowing a tree's first page chunk are all matched.
func Test_NewConfig_MapsPrefixesPastPageChunk(t *testing.T) {
	var want []string
	for _, prefix := range manyPrefixes(40) {
		last := prefix.Addr().As4()
		last[3] = 0xff
		want = append(want, prefix.Addr().String()+"-"+netip.AddrFrom4(last).String())
	}

	config := newConfig(t, dscpshm.Config{SourcePrefixes4: manyPrefixes(40)})

	require.Greater(t, config.SourceLpmV4.PageCount, uint64(16), "the source ipv4 tree's pages")
	require.Equal(t, want, matched(&config.SourceLpmV4, 4))
}

// Test_NewConfig_MarksPopulatedDirections verifies that a direction is
// marked populated exactly when it holds a prefix of either family.
func Test_NewConfig_MarksPopulatedDirections(t *testing.T) {
	cases := []struct {
		name            string
		config          dscpshm.Config
		wantSource      uint8
		wantDestination uint8
	}{
		{name: "no prefixes"},
		{name: "ipv4 source only", config: dscpshm.Config{SourcePrefixes4: prefixes("192.0.2.0/24")}, wantSource: 1},
		{name: "ipv6 source only", config: dscpshm.Config{SourcePrefixes6: prefixes("2001:db8::/32")}, wantSource: 1},
		{
			name:            "ipv4 destination only",
			config:          dscpshm.Config{DestinationPrefixes4: prefixes("192.0.2.0/24")},
			wantDestination: 1,
		},
		{
			name:            "ipv6 destination only",
			config:          dscpshm.Config{DestinationPrefixes6: prefixes("2001:db8::/32")},
			wantDestination: 1,
		},
		{
			name: "ipv4 source and ipv6 destination",
			config: dscpshm.Config{
				SourcePrefixes4:      prefixes("192.0.2.0/24"),
				DestinationPrefixes6: prefixes("2001:db8::/32"),
			},
			wantSource:      1,
			wantDestination: 1,
		},
		{name: "both directions in both families", config: fullConfig(), wantSource: 1, wantDestination: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newConfig(t, tc.config)

			require.Equal(t, tc.wantSource, config.HasSourcePrefixes, "the source direction")
			require.Equal(t, tc.wantDestination, config.HasDestinationPrefixes, "the destination direction")
		})
	}
}

// Test_NewConfig_StoresMarking verifies that every mode is stored with
// the lowest and the highest mark as given.
func Test_NewConfig_StoresMarking(t *testing.T) {
	for _, flag := range []uint64{layout.DscpMarkNever, layout.DscpMarkDefault, layout.DscpMarkAlways} {
		for _, mark := range []uint8{0, 63} {
			t.Run(fmt.Sprintf("mode %d mark %d", flag, mark), func(t *testing.T) {
				config := newConfig(t, dscpshm.Config{SourcePrefixes4: prefixes("192.0.2.0/24"), Flag: uint8(flag), Mark: mark})

				require.Equal(t, layout.DscpConfig{Flag: uint8(flag), Mark: mark}, config.Dscp)
			})
		}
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

// Test_NewConfig_NamesMemoryContexts verifies that the four trees hold
// their memory under the module's, in contexts named by direction and
// family.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	config := newConfig(t, fullConfig())

	require.Equal(t,
		[]string{"destination_lpm_v4", "destination_lpm_v6", "source_lpm_v4", "source_lpm_v6"},
		contextNames(&config.CpModule.Entity.MemoryContext),
	)
}

// Test_MarkLimits_MatchDataplane verifies that the API's largest mode and
// mark are the dataplane's.
func Test_MarkLimits_MatchDataplane(t *testing.T) {
	require.EqualValues(t, layout.DscpMarkAlways, dscppb.MaxFlag)
	require.EqualValues(t, layout.DscpMarkMask>>layout.DscpMarkShift, dscppb.MaxMark)
}

// benchmarkConfig returns a configuration of 256 prefixes per direction,
// 128 of each family: /24s over 10.0.0.0/12 and 172.16.0.0/12, and /64s
// over 2001:db8:1::/56 and 2001:db8:2::/56.
func benchmarkConfig() dscpshm.Config {
	config := dscpshm.Config{Flag: uint8(layout.DscpMarkAlways), Mark: 46}
	for idx := range 128 {
		third, second := idx/16, idx%16
		config.SourcePrefixes4 = append(config.SourcePrefixes4, netip.MustParsePrefix(fmt.Sprintf("10.%d.%d.0/24", second, third)))
		config.DestinationPrefixes4 = append(config.DestinationPrefixes4, netip.MustParsePrefix(fmt.Sprintf("172.%d.%d.0/24", 16+second, third)))
		config.SourcePrefixes6 = append(config.SourcePrefixes6, netip.MustParsePrefix(fmt.Sprintf("2001:db8:1:%x::/64", idx)))
		config.DestinationPrefixes6 = append(config.DestinationPrefixes6, netip.MustParsePrefix(fmt.Sprintf("2001:db8:2:%x::/64", idx)))
	}
	return config
}

// Benchmark_NewConfig measures building a dscp configuration of 256
// prefixes per direction; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	config := benchmarkConfig()
	owner := newOwner()
	for b.Loop() {
		module, err := dscpshm.NewConfig(owner, "dscp0", config)
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, dscpshm.FreeConfig(module))
		b.StartTimer()
	}
}

// Benchmark_UpdateModules measures building a dscp configuration of 256
// prefixes per direction and publishing it through the dataplane
// helper's worker.
//
// The configuration each publication replaced is freed outside the
// measurement, so the agent's memory lasts the run.
func Benchmark_UpdateModules(b *testing.B) {
	b.ReportAllocs()
	config := benchmarkConfig()
	dataplane := nativetest.NewDataplane(b, nativetest.Config{Modules: []string{"dscp"}})
	instance := dataplane.Instance()
	owner, err := agent.Attach(instance, "dscp", uint64(16*datasize.MB))
	require.NoError(b, err)
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	var replaced *layout.CpModule
	for b.Loop() {
		module, err := dscpshm.NewConfig(owner, "dscp0", config)
		require.NoError(b, err)
		require.NoError(b, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, deliver))
		b.StopTimer()
		if replaced != nil {
			require.NoError(b, dscpshm.FreeConfig(replaced))
		}
		replaced = module
		b.StartTimer()
	}
}
