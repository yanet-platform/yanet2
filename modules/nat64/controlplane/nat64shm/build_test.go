//go:build linux && (amd64 || arm64)

package nat64shm_test

import (
	"cmp"
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	nat64pb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64pb/v1"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64shm"
)

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose module table names nat64, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Agent   layout.Agent
}

// ownerArena is the size of a test agent's memory, enough for the trees of
// the largest configuration of the tests.
const ownerArena = 16 << 20

// newOwner returns an agent over an arena serving a dataplane that knows
// nat64, all in one block of Go memory the relative pointers stay within.
func newOwner() *agent.Agent {
	backing := make([]byte, ownerArena)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "nat64")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the nat64 configuration a module header opens.
func configOf(module *layout.CpModule) *layout.Nat64ModuleConfig {
	return (*layout.Nat64ModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration nat64-0 the owner built, freed when
// the test ends.
func newConfig(t *testing.T, config nat64shm.Config) *layout.Nat64ModuleConfig {
	t.Helper()
	module, err := nat64shm.NewConfig(newOwner(), "nat64-0", config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, nat64shm.FreeConfig(module)) })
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

// prefix returns the network of the /96 prefix 2001:db8:idx::/96.
func prefix(idx int) []byte {
	return []byte{0x20, 0x01, 0x0d, 0xb8, byte(idx >> 8), byte(idx), 0, 0, 0, 0, 0, 0}
}

// mapping returns the mapping idx, of 10.0.0.0/8 and 2001:db8:ffff::/48
// addresses that tell the mappings apart, through the prefix idx%prefixes.
func mapping(idx, prefixes int) nat64shm.Mapping {
	return nat64shm.Mapping{
		IPv4:        netip.AddrFrom4([4]byte{10, byte(idx >> 16), byte(idx >> 8), byte(idx)}),
		IPv6:        netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0xff, 0xff, 13: byte(idx >> 16), 14: byte(idx >> 8), 15: byte(idx)}),
		PrefixIndex: uint32(idx % prefixes),
	}
}

// configOfSizes returns a configuration of that many prefixes and
// mappings, the mappings spread over the prefixes in turn, with the
// default MTUs.
func configOfSizes(prefixCount, mappingCount int) nat64shm.Config {
	config := nat64shm.Config{IPv4MTU: 1450, IPv6MTU: 1280}
	for idx := range prefixCount {
		config.Prefixes = append(config.Prefixes, prefix(idx))
	}
	for idx := range mappingCount {
		config.Mappings = append(config.Mappings, mapping(idx, prefixCount))
	}
	return config
}

// Test_NewConfig_RefusesInvalidRequest verifies that a module name or a
// configuration the build cannot take is refused before anything is
// allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewConfig_RefusesInvalidRequest(t *testing.T) {
	valid := configOfSizes(2, 2)
	with := func(change func(*nat64shm.Config)) nat64shm.Config {
		config := configOfSizes(2, 2)
		change(&config)
		return config
	}
	cases := []struct {
		name   string
		module string
		config nat64shm.Config
		want   error
	}{
		{
			name:   "module name without room for its terminator",
			module: strings.Repeat("n", len(layout.CpModule{}.Name)),
			config: valid,
			want:   cpconfig.ErrInvalidName,
		},
		{name: "module name with a NUL byte", module: "nat64\x000", config: valid, want: cpconfig.ErrInvalidName},
		{
			name:   "prefix of 11 bytes",
			config: with(func(config *nat64shm.Config) { config.Prefixes[1] = config.Prefixes[1][:11] }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "prefix of 13 bytes",
			config: with(func(config *nat64shm.Config) { config.Prefixes[1] = append(config.Prefixes[1], 0) }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "mapping of no ipv4 address",
			config: with(func(config *nat64shm.Config) { config.Mappings[1].IPv4 = netip.Addr{} }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "mapping of a 16-byte ipv4 address",
			config: with(func(config *nat64shm.Config) { config.Mappings[1].IPv4 = netip.MustParseAddr("2001:db8::1") }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "mapping of a 4-byte ipv6 address",
			config: with(func(config *nat64shm.Config) { config.Mappings[1].IPv6 = netip.MustParseAddr("192.0.2.1") }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "mapping of an ipv4-mapped ipv6 address",
			config: with(func(config *nat64shm.Config) { config.Mappings[1].IPv6 = netip.MustParseAddr("::ffff:192.0.2.1") }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "mapping of a prefix index equal to the prefix count",
			config: with(func(config *nat64shm.Config) { config.Mappings[1].PrefixIndex = 2 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "ipv4 mtu above its field",
			config: with(func(config *nat64shm.Config) { config.IPv4MTU = 65536 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "ipv6 mtu above its field",
			config: with(func(config *nat64shm.Config) { config.IPv6MTU = 65536 }),
			want:   nat64shm.ErrInvalidConfig,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := nat64shm.NewConfig(&agent.Agent{}, cmp.Or(tc.module, "nat64-0"), tc.config)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build failing
// at any of its allocations fails as exhausted and leaves no trace.
//
// Five prefixes and nine mappings take every kind of allocation: the
// block, the header, the trees and their pages, and growths of both
// arrays. The agent gets back every byte, its memory contexts unlinked and
// its hold returned.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner()
	config := configOfSizes(5, 9)

	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := nat64shm.NewConfig(owner, "nat64-0", config)
		if err == nil {
			err = nat64shm.FreeConfig(module)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})
}

// prefixesOf returns the networks the configuration holds, in order.
func prefixesOf(config *layout.Nat64ModuleConfig) [][]byte {
	var out [][]byte
	for _, entry := range unsafe.Slice(config.Prefixes.Prefixes.Get(), config.Prefixes.Count) {
		out = append(out, slices.Clone(entry.Prefix[:]))
	}
	return out
}

// mappingsOf returns the mappings the configuration holds, in order.
func mappingsOf(config *layout.Nat64ModuleConfig) []nat64shm.Mapping {
	var out []nat64shm.Mapping
	for _, entry := range unsafe.Slice(config.Mappings.List.Get(), config.Mappings.Count) {
		var ip4 [4]byte
		binary.NativeEndian.PutUint32(ip4[:], entry.Ip4)
		out = append(out, nat64shm.Mapping{
			IPv4:        netip.AddrFrom4(ip4),
			IPv6:        netip.AddrFrom16(entry.Ip6),
			PrefixIndex: uint32(entry.PrefixIndex),
		})
	}
	return out
}

// Test_NewConfig_WritesPrefixesAndMappings verifies that the configuration
// holds the prefixes and the mappings in order with their counts, and no
// array of either when it has none.
//
// The sizes fall on both sides of the doublings of both arrays.
func Test_NewConfig_WritesPrefixesAndMappings(t *testing.T) {
	cases := []struct {
		name     string
		prefixes int
		mappings int
	}{
		{name: "nothing", prefixes: 0, mappings: 0},
		{name: "one prefix", prefixes: 1, mappings: 0},
		{name: "five prefixes and one mapping", prefixes: 5, mappings: 1},
		{name: "nine prefixes and eight mappings", prefixes: 9, mappings: 8},
		{name: "seventeen prefixes and nine mappings", prefixes: 17, mappings: 9},
		{name: "one prefix and 4096 mappings", prefixes: 1, mappings: 4096},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := configOfSizes(tc.prefixes, tc.mappings)

			config := newConfig(t, want)

			require.Equal(t, want.Prefixes, prefixesOf(config), "the prefixes")
			require.Equal(t, want.Mappings, mappingsOf(config), "the mappings")
			require.Equal(t, tc.prefixes == 0, config.Prefixes.Prefixes.IsNil(), "a prefix array only with prefixes")
			require.Equal(t, tc.mappings == 0, config.Mappings.List.IsNil(), "a mapping array only with mappings")
		})
	}
}

// treeEntry is a stretch of keys a prefix tree maps to one value.
type treeEntry struct {
	From  string
	To    string
	Value uint32
}

// treeEntries returns the stretches the tree maps to a value, in key
// order, with the keys as bytes in a string.
func treeEntries(tree *layout.Lpm, keySize int) []treeEntry {
	var out []treeEntry
	lpm.Walk(tree, keySize, func(from, to []byte, value uint32) {
		if value != lpm.InvalidValue {
			out = append(out, treeEntry{From: string(from), To: string(to), Value: value})
		}
	})
	return out
}

// keyEntries returns the single keys mapped each to its index, in key
// order.
func keyEntries(keys [][]byte) []treeEntry {
	var out []treeEntry
	for idx, key := range keys {
		out = append(out, treeEntry{From: string(key), To: string(key), Value: uint32(idx)})
	}
	slices.SortFunc(out, func(left, right treeEntry) int { return strings.Compare(left.From, right.From) })
	return out
}

// Test_NewConfig_MapsAddressesInTrees verifies that each prefix tree maps
// each of its keys alone to its index: the prefix tree the networks, the
// IPv6 tree the mappings' IPv6 addresses and the IPv4 tree their IPv4
// ones.
func Test_NewConfig_MapsAddressesInTrees(t *testing.T) {
	want := configOfSizes(5, 9)
	var ip4s, ip6s [][]byte
	for _, mapping := range want.Mappings {
		ip4s = append(ip4s, mapping.IPv4.AsSlice())
		ip6s = append(ip6s, mapping.IPv6.AsSlice())
	}

	config := newConfig(t, want)

	require.Equal(t, keyEntries(want.Prefixes), treeEntries(&config.Prefixes.V6Prefixes, 12), "the prefix tree")
	require.Equal(t, keyEntries(ip6s), treeEntries(&config.Mappings.V6ToV4, 16), "the ipv6 tree")
	require.Equal(t, keyEntries(ip4s), treeEntries(&config.Mappings.V4ToV6, 4), "the ipv4 tree")
}

// Test_NewConfig_LaterMappingWinsSharedIPv6 verifies that an IPv6 address
// in two mappings maps to the later one, while each IPv4 address keeps its
// own.
func Test_NewConfig_LaterMappingWinsSharedIPv6(t *testing.T) {
	want := configOfSizes(1, 2)
	want.Mappings[1].IPv6 = want.Mappings[0].IPv6

	config := newConfig(t, want)

	ip6 := want.Mappings[0].IPv6.AsSlice()
	require.Equal(t, []treeEntry{{From: string(ip6), To: string(ip6), Value: 1}}, treeEntries(&config.Mappings.V6ToV4, 16))
	require.Equal(t, keyEntries([][]byte{want.Mappings[0].IPv4.AsSlice(), want.Mappings[1].IPv4.AsSlice()}),
		treeEntries(&config.Mappings.V4ToV6, 4),
	)
}

// Test_NewConfig_WritesMTUsAndFlags verifies that the configuration holds
// the MTUs and the drop flags as given, its malformed-packet count zero.
func Test_NewConfig_WritesMTUsAndFlags(t *testing.T) {
	cases := []struct {
		name               string
		ipv4MTU            uint32
		ipv6MTU            uint32
		dropUnknownPrefix  bool
		dropUnknownMapping bool
	}{
		{name: "zero mtus and no drops", ipv4MTU: 0, ipv6MTU: 0},
		{name: "default mtus and an unknown prefix dropped", ipv4MTU: 1450, ipv6MTU: 1280, dropUnknownPrefix: true},
		{name: "largest mtus and an unknown mapping dropped", ipv4MTU: 65535, ipv6MTU: 65535, dropUnknownMapping: true},
		{name: "unequal mtus and both dropped", ipv4MTU: 1500, ipv6MTU: 9000, dropUnknownPrefix: true, dropUnknownMapping: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := configOfSizes(1, 1)
			want.IPv4MTU, want.IPv6MTU = tc.ipv4MTU, tc.ipv6MTU
			want.DropUnknownPrefix, want.DropUnknownMapping = tc.dropUnknownPrefix, tc.dropUnknownMapping

			config := newConfig(t, want)

			require.Equal(t, layout.Nat64ModuleConfigMtu{Ipv4: uint16(tc.ipv4MTU), Ipv6: uint16(tc.ipv6MTU)}, config.Mtu)
			require.Equal(t, tc.dropUnknownPrefix, config.Prefixes.DropUnknownPrefix, "the unknown prefix drop")
			require.Equal(t, tc.dropUnknownMapping, config.Mappings.DropUnknownMapping, "the unknown mapping drop")
			require.Zero(t, config.Stats.MalformedPackets, "the malformed-packet count")
		})
	}
}

// Test_NewConfig_HoldsNothingWithoutPrefixesOrMappings verifies that an
// empty build holds no prefix or mapping, no array of either, no drop and
// a zero malformed-packet count.
func Test_NewConfig_HoldsNothingWithoutPrefixesOrMappings(t *testing.T) {
	config := newConfig(t, nat64shm.Config{})

	require.Zero(t, config.Prefixes.Count, "the prefix count")
	require.True(t, config.Prefixes.Prefixes.IsNil(), "the prefix array")
	require.Zero(t, config.Mappings.Count, "the mapping count")
	require.True(t, config.Mappings.List.IsNil(), "the mapping array")
	require.False(t, config.Prefixes.DropUnknownPrefix, "the unknown prefix drop")
	require.False(t, config.Mappings.DropUnknownMapping, "the unknown mapping drop")
	require.Zero(t, config.Stats.MalformedPackets, "the malformed-packet count")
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

// Test_NewConfig_NamesMemoryContexts verifies that the prefix trees hold
// their memory under the module's, in contexts named after the trees.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	config := newConfig(t, configOfSizes(1, 1))

	require.Equal(t, []string{"v4_to_v6", "v6_prefixes", "v6_to_v4"}, contextNames(&config.CpModule.Entity.MemoryContext))
}

// Test_MaxMTU_MatchesMTUFields verifies that the largest MTU a request may
// carry is the largest value the configuration's MTU fields hold.
func Test_MaxMTU_MatchesMTUFields(t *testing.T) {
	var mtu layout.Nat64ModuleConfigMtu
	require.Equal(t, unsafe.Sizeof(mtu.Ipv4), unsafe.Sizeof(mtu.Ipv6), "the widths of the MTU fields")

	require.EqualValues(t, uint64(1)<<(8*unsafe.Sizeof(mtu.Ipv4))-1, nat64pb.MaxMTU)
}

// Benchmark_NewConfig measures building a nat64 configuration of one
// prefix and 4,096 mappings; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	config := configOfSizes(1, 4096)
	owner := newOwner()
	for b.Loop() {
		module, err := nat64shm.NewConfig(owner, "nat64-0", config)
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, nat64shm.FreeConfig(module))
		b.StartTimer()
	}
}
