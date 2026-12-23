//go:build linux && (amd64 || arm64)

package nat64shm_test

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
)

// newOwner provides a builder arena large enough for the nat64s suite.
func newOwner() *agent.Agent {
	return nativetest.NewModuleAgent("nat64s", 16<<20)
}

// configOf returns the nat64s configuration a module header opens.
func configOf(module *layout.CpModule) *layout.Nat64sModuleConfig {
	return (*layout.Nat64sModuleConfig)(unsafe.Pointer(module))
}

// newConfig returns the configuration nat64s-0 a fresh owner built, freed
// when the test ends.
func newConfig(t *testing.T, config nat64shm.Config) *layout.Nat64sModuleConfig {
	t.Helper()
	module, err := nat64shm.NewConfig(newOwner(), "nat64s-0", config)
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

// address returns the pool address 198.51.100.idx.
func address(lastOctet int) netip.Addr {
	return netip.AddrFrom4([4]byte{198, 51, 100, byte(lastOctet)})
}

// wordOf returns an address as the word the shared memory holds: its four
// bytes in network order.
func wordOf(address netip.Addr) uint32 {
	octets := address.As4()
	return binary.NativeEndian.Uint32(octets[:])
}

// configOfSizes returns a configuration of that many prefixes and pool
// addresses.
//
// The pool holds distinct addresses, the session map is named, and the MTUs
// are the defaults.
func configOfSizes(prefixCount, poolCount int) nat64shm.Config {
	config := nat64shm.Config{IPv4MTU: 1450, IPv6MTU: 1280, Map: "sessions"}
	for idx := range prefixCount {
		config.Prefixes = append(config.Prefixes, prefix(idx))
	}
	for idx := range poolCount {
		config.Pool = append(config.Pool, address(idx+1))
	}
	return config
}

// Test_NewConfig_RefusesInvalidRequest verifies that an invalid module name
// or configuration is refused before anything is allocated.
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
		{name: "module name with a NUL byte", module: "nat64s\x000", config: valid, want: cpconfig.ErrInvalidName},
		{
			name:   "no session map named",
			config: with(func(config *nat64shm.Config) { config.Map = "" }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "map name without room for its terminator",
			config: with(func(config *nat64shm.Config) { config.Map = strings.Repeat("s", len(layout.CpModuleObject{}.Name)) }),
			want:   cpconfig.ErrInvalidName,
		},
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
			name:   "one prefix more than a configuration holds",
			config: configOfSizes(nat64shm.MaxPrefixes+1, 1),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name: "pool address that is an ipv6 address",
			config: with(func(config *nat64shm.Config) {
				config.Pool[1] = netip.MustParseAddr("2001:db8::1")
			}),
			want: nat64shm.ErrInvalidConfig,
		},
		{
			name: "pool address that is an ipv4-mapped ipv6 address",
			config: with(func(config *nat64shm.Config) {
				config.Pool[1] = netip.MustParseAddr("::ffff:198.51.100.1")
			}),
			want: nat64shm.ErrInvalidConfig,
		},
		{
			name:   "port window with a zero lower bound",
			config: with(func(config *nat64shm.Config) { config.PortLo, config.PortHi = 0, 4096 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "port window whose bounds meet",
			config: with(func(config *nat64shm.Config) { config.PortLo, config.PortHi = 4096, 4096 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "port window past the last port",
			config: with(func(config *nat64shm.Config) { config.PortLo, config.PortHi = 1024, nat64shm.PortWindowHiMax+1 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "udp lifetime below its minimum",
			config: with(func(config *nat64shm.Config) { config.Timeouts.UDP = nat64shm.MinUDPTimeout - 1 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "transitory lifetime below its minimum",
			config: with(func(config *nat64shm.Config) { config.Timeouts.TCPTransitory = nat64shm.MinTCPTransitoryTimeout - 1 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "established lifetime below its minimum",
			config: with(func(config *nat64shm.Config) { config.Timeouts.TCPEstablished = nat64shm.MinTCPEstablishedTimeout - 1 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "ipv4 mtu below the ipv4 minimum",
			config: with(func(config *nat64shm.Config) { config.IPv4MTU = nat64shm.MinIPv4MTU - 1 }),
			want:   nat64shm.ErrInvalidConfig,
		},
		{
			name:   "ipv6 mtu below the ipv6 minimum",
			config: with(func(config *nat64shm.Config) { config.IPv6MTU = nat64shm.MinIPv6MTU - 1 }),
			want:   nat64shm.ErrInvalidConfig,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := nat64shm.NewConfig(&agent.Agent{}, cmp.Or(tc.module, "nat64s-0"), tc.config)

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build failing
// at any of its allocations fails as exhausted and leaves no trace.
//
// Five prefixes and nine pool addresses take every kind of allocation: the
// block, the header, the counters, the link and both arrays. The agent
// gets back every byte, its memory contexts unlinked and its hold
// returned.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner()
	config := configOfSizes(5, 9)

	count := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := nat64shm.NewConfig(owner, "nat64s-0", config)
		if err == nil {
			err = nat64shm.FreeConfig(module)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})
	require.GreaterOrEqual(t, count, 4, "every allocation of the build failed in turn")
}

// prefixesOf returns the networks the configuration holds, in order.
func prefixesOf(config *layout.Nat64sModuleConfig) [][]byte {
	networks := unsafe.Slice(config.Prefixes.List.Get(), config.Prefixes.Count*12)
	var out [][]byte
	for idx := range config.Prefixes.Count {
		out = append(out, slices.Clone(networks[idx*12:(idx+1)*12]))
	}
	return out
}

// Test_NewConfig_WritesPrefixesAndSortedPool verifies that the prefixes keep
// their order and the pool is sorted ascending.
//
// Each carries its count, and neither has an array when it holds none.
func Test_NewConfig_WritesPrefixesAndSortedPool(t *testing.T) {
	for _, size := range []struct{ Prefixes, Pool int }{{0, 0}, {1, 1}, {5, 9}, {16, 205}} {
		t.Run(fmt.Sprintf("%d prefixes and %d pool addresses", size.Prefixes, size.Pool), func(t *testing.T) {
			config := configOfSizes(size.Prefixes, size.Pool)
			slices.Reverse(config.Pool)

			installed := newConfig(t, config)

			var wantPrefixes [][]byte
			var wantPool []uint32
			for idx := range size.Prefixes {
				wantPrefixes = append(wantPrefixes, prefix(idx))
			}
			for idx := range size.Pool {
				wantPool = append(wantPool, wordOf(address(idx+1)))
			}
			require.Equal(t, wantPrefixes, prefixesOf(installed))
			require.Equal(t, wantPool, unsafe.Slice(installed.Pool.Pool.Get(), installed.Pool.Count))
			require.Equal(t, size.Prefixes == 0, installed.Prefixes.List.IsNil())
			require.Equal(t, size.Pool == 0, installed.Pool.Pool.IsNil())
		})
	}
}

// Test_NewConfig_LinksNamedMap verifies that a configuration links the
// session map it names, and nothing else.
func Test_NewConfig_LinksNamedMap(t *testing.T) {
	config := newConfig(t, configOfSizes(1, 1))

	var links []string
	for _, link := range unsafe.Slice(config.CpModule.Objects.Get(), config.CpModule.ObjectCount) {
		links = append(links, shm.String(link.Type[:])+":"+shm.String(link.Name[:]))
	}
	require.Equal(t, []string{"nat64state_map:sessions"}, links)
	require.Equal(t, uint64(0), config.MapObjectLinkIdx)
}

// Test_NewConfig_RegistersCounters verifies that a configuration registers
// one counter of packets per slot of the module.
//
// The ids are consecutive, and each slot records its own in the module's
// order.
func Test_NewConfig_RegistersCounters(t *testing.T) {
	config := newConfig(t, configOfSizes(1, 1))
	registry := &config.CpModule.CounterRegistry

	count := len(config.CounterIds)
	require.Equal(t, int(layout.Nat64sStatCount), count)
	first := registry.Count - uint64(count)
	seen := map[string]bool{}
	for idx, id := range config.CounterIds {
		require.Equal(t, first+uint64(idx), id, "slot %d records its counter's id", idx)
		counter := registry.Counter(id)
		require.Equal(t, uint64(1), counter.Size, "a nat64s counter counts packets alone")
		name := shm.String(counter.Name[:])
		require.False(t, seen[name], "the counter %q is registered once", name)
		seen[name] = true
	}
	require.Equal(t, "nat64s_translated_v6_to_v4", shm.String(registry.Counter(config.CounterIds[0]).Name[:]))
	require.Equal(t, "nat64s_hairpin_missed", shm.String(registry.Counter(config.CounterIds[count-1]).Name[:]))
}

// Test_NewConfig_InstallsWindowLifetimesAndLimits verifies that a
// configuration carries the limits it is given.
//
// The port window, the lifetimes and the MTU limits are the ones given, and a
// zero left unset selects the default of each.
func Test_NewConfig_InstallsWindowLifetimesAndLimits(t *testing.T) {
	given := configOfSizes(1, 1)
	given.PortLo, given.PortHi = 2048, 8192
	given.Timeouts = nat64shm.Timeouts{UDP: 301, ICMP: 61, TCPTransitory: 241, TCPEstablished: 8000}
	// The IPv6 limit is the largest one its field carries.
	given.IPv4MTU, given.IPv6MTU = 1500, 65535

	installed := newConfig(t, given)
	require.Equal(t, uint32(2048), installed.PortLo)
	require.Equal(t, uint32(8192), installed.PortHi)
	require.Equal(t, layout.Nat64stateTimeouts{UdpTimeout: 301, IcmpTimeout: 61, TcpTransitory: 241, TcpEstablished: 8000}, installed.Timeouts)
	require.Equal(t, layout.Nat64sModuleConfigMtu{Ipv4: 1500, Ipv6: 65535}, installed.Mtu)

	defaults := newConfig(t, nat64shm.Config{Map: "sessions"})
	require.Equal(t, uint32(1024), defaults.PortLo)
	require.Equal(t, uint32(nat64shm.PortWindowHiMax), defaults.PortHi)
	require.Equal(t, layout.Nat64stateTimeouts{}, defaults.Timeouts, "a zero lifetime selects its default in the dataplane")
	require.Equal(t, layout.Nat64sModuleConfigMtu{Ipv4: 1450, Ipv6: 1280}, defaults.Mtu)
}

// Test_Limits_MatchDataplane verifies that the bounds the build validates
// against are the dataplane's.
//
// Those are the least lifetimes of a session and the number of the module's
// counters.
func Test_Limits_MatchDataplane(t *testing.T) {
	require.Equal(t, layout.Nat64stateUdpMin, uint64(nat64shm.MinUDPTimeout))
	require.Equal(t, layout.Nat64stateTcpTransitoryMin, uint64(nat64shm.MinTCPTransitoryTimeout))
	require.Equal(t, layout.Nat64stateTcpEstablishedMin, uint64(nat64shm.MinTCPEstablishedTimeout))

	// A configuration registers one counter per slot of the dataplane's,
	// following every module's own.
	config := newConfig(t, nat64shm.Config{Map: "sessions"})
	registered := registeredCounters(&config.CpModule.CounterRegistry)[config.CounterIds[0]:]
	require.Len(t, registered, int(layout.Nat64sStatCount))
}

// registeredCounters returns the names of a registry's counters, in index
// order.
func registeredCounters(registry *layout.CounterRegistry) []string {
	out := make([]string, registry.Count)
	for idx := range registry.Count {
		out[idx] = shm.String(registry.Counter(idx).Name[:])
	}
	return out
}
