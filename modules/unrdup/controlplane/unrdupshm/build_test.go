//go:build linux && (amd64 || arm64)

package unrdupshm_test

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
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/controlplane/native/classify/classifytest"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// The addresses of the services of the tests.
var (
	vip4      = netip.MustParseAddr("192.0.2.1")
	otherVIP4 = netip.MustParseAddr("192.0.2.2")
	vip6      = netip.MustParseAddr("2001:db8::1")
	peer4     = netip.MustParseAddr("10.0.0.10")
	peer6     = netip.MustParseAddr("2001:db8:b::11")
	source4   = xnetip.MustParseNetwork4("10.0.0.0/30")
	source6   = xnetip.MustParseNetwork6("2001:db8:a::/96")
)

// The protocol number of ICMP, a transport no endpoint is served over.
const protoICMP = 1

// mixedServices returns services of both families that tell the build's
// cases apart.
//
// The first IPv4 service serves one port over both transports, the
// lowest and the highest port, and a port over ICMP; the second serves
// another VIP without peers. The IPv6 service has an IPv4 peer, and the
// last service serves another port of the first VIP through its
// IPv4-mapped form.
func mixedServices() []unrdupconfig.Service {
	return []unrdupconfig.Service{
		{
			VIP:   vip4,
			Peers: []netip.Addr{peer4, peer6},
			Endpoints: []unrdupconfig.Endpoint{
				{Port: 443, Proto: unix.IPPROTO_TCP},
				{Port: 443, Proto: unix.IPPROTO_UDP},
				{Port: 0, Proto: unix.IPPROTO_TCP},
				{Port: 65535, Proto: unix.IPPROTO_UDP},
				{Port: 80, Proto: protoICMP},
			},
		},
		{VIP: otherVIP4, Endpoints: []unrdupconfig.Endpoint{{Port: 53, Proto: unix.IPPROTO_UDP}}},
		{VIP: vip6, Peers: []netip.Addr{peer4}, Endpoints: []unrdupconfig.Endpoint{{Port: 443, Proto: unix.IPPROTO_TCP}}},
		{
			VIP:       netip.AddrFrom16(vip4.As16()),
			Peers:     []netip.Addr{peer6},
			Endpoints: []unrdupconfig.Endpoint{{Port: 8443, Proto: unix.IPPROTO_UDP}},
		},
	}
}

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose module table names unrdup, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Agent   layout.Agent
}

// ownerArena is the size of a test agent's memory, enough for the
// classifiers of both families of the benchmark's services.
const ownerArena = 32 << 20

// newOwner returns an agent over an arena serving a dataplane that knows
// unrdup, all in one block of Go memory the relative pointers stay within.
func newOwner() *agent.Agent {
	backing := make([]byte, ownerArena)
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], "unrdup")
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the unrdup configuration a module header opens.
func configOf(module *layout.CpModule) *layout.UnrdupModuleConfig {
	return (*layout.UnrdupModuleConfig)(unsafe.Pointer(module))
}

// withSources configures a source network for each family used by the tests.
func withSources(services []unrdupconfig.Service) unrdupconfig.Config {
	return unrdupconfig.Config{SourceV4: source4, SourceV6: source6, Services: services}
}

// newConfig returns the configuration unrdup0 the owner built of both
// sources and the services, freed when the test ends.
func newConfig(t *testing.T, services []unrdupconfig.Service) *layout.UnrdupModuleConfig {
	t.Helper()
	module, err := unrdupshm.NewConfig(newOwner(), "unrdup0", withSources(services))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unrdupshm.FreeConfig(module)) })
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
// service the build cannot take is refused before anything is allocated.
//
// The owner has no agent, so any allocation from it would fault.
func Test_NewConfig_RefusesInvalidRequest(t *testing.T) {
	cases := []struct {
		name     string
		config   string
		services []unrdupconfig.Service
		want     error
	}{
		{
			name:     "module name without room for its terminator",
			config:   strings.Repeat("n", len(layout.CpModule{}.Name)),
			services: mixedServices(),
			want:     cpconfig.ErrInvalidName,
		},
		{name: "module name with a NUL byte", config: "unrdup\x000", services: mixedServices(), want: cpconfig.ErrInvalidName},
		{
			name:     "vip of no family",
			services: append(mixedServices(), unrdupconfig.Service{Peers: []netip.Addr{peer4}}),
			want:     unrdupshm.ErrInvalidService,
		},
		{
			name:     "peer of no family",
			services: append(mixedServices(), unrdupconfig.Service{VIP: vip4, Peers: []netip.Addr{peer4, {}}}),
			want:     unrdupshm.ErrInvalidService,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := cmp.Or(tc.config, "unrdup0")

			_, err := unrdupshm.NewConfig(&agent.Agent{}, config, withSources(tc.services))

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build failing
// at any of its allocations fails as exhausted and leaves no trace.
//
// The agent gets back every byte, its memory contexts unlinked and its
// hold returned.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner()
	allocator := &owner.Agent.BlockAllocator

	nativetest.FailEachAllocation(t, allocator, func() error {
		module, err := unrdupshm.NewConfig(owner, "unrdup0", withSources(mixedServices()))
		if err == nil {
			err = unrdupshm.FreeConfig(module)
		}
		require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
		require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
		return err
	})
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

// Test_NewConfig_RegistersModuleCounters verifies that the counters
// follow every module's own, each index kept where the dataplane reads it.
func Test_NewConfig_RegistersModuleCounters(t *testing.T) {
	config := newConfig(t, mixedServices())

	require.Equal(t, []string{
		"rx/2", "tx/2", "drop/2", "reschedule/2",
		"unrdup_redistributed/2", "unrdup_tunneled_received/2", "unrdup_clones_sent/2",
		"unrdup_clone_failed/1", "unrdup_encap_failed/1", "unrdup_peer_no_source/1",
		"unrdup_unserved/1", "unrdup_misaddressed/1", "unrdup_malformed/1",
		"unrdup_unprovable/1", "unrdup_ambiguous/1", "unrdup_stale/1",
		"unrdup_owned/1", "unrdup_not_owned/1", "unrdup_indeterminate/1",
		"unrdup_clone_miss/1", "unrdup_not_ready/1",
		"unrdup_exhausted/1", "unrdup_untrusted/1", "unrdup_budget_unavailable/1", "unrdup_above_burst/1",
		"unrdup_unsupported_icmp/2", "unrdup_bad_ipv4_checksum/2", "unrdup_bad_icmp4_checksum/2", "unrdup_bad_icmp6_checksum/2",
		"unrdup_malformed_quote/2", "unrdup_quote_fragment/2", "unrdup_quote_ports/2",
	}, counterNames(&config.CpModule.CounterRegistry))
	require.Equal(t, []uint64{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}, []uint64{
		config.RedistributedCounterId, config.TunneledReceivedCounterId, config.ClonesSentCounterId,
		config.CloneFailedCounterId, config.EncapFailedCounterId, config.PeerNoSourceCounterId,
		config.UnservedCounterId, config.MisaddressedCounterId, config.MalformedCounterId,
		config.Unprovable, config.Ambiguous, config.Stale, config.Owned, config.NotOwned, config.Indeterminate, config.CloneMiss, config.NotReady,
		config.Exhausted, config.Untrusted, config.BudgetUnavailable, config.AboveBurst,
		config.UnsupportedIcmp, config.BadIpv4Checksum, config.BadIcmp4Checksum, config.BadIcmp6Checksum,
		config.MalformedQuote, config.QuoteFragment, config.QuotePorts,
	})
}

// sourceBytes returns the address and the mask a configuration holds for
// a family, as the dataplane reads them, of that many bytes each.
func sourceBytes(source *layout.Net, size int) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(source)), 2*size)
}

// Test_NewConfig_WritesSources verifies that each family's source is its
// address then its mask, and a zero source leaves its family unconfigured.
func Test_NewConfig_WritesSources(t *testing.T) {
	addr4, mask4 := source4.Addr().As4(), source4.Mask().As4()
	addr6, mask6 := source6.Addr().As16(), source6.Mask().As16()
	cases := []struct {
		name    string
		source4 xnetip.Network4
		source6 xnetip.Network6
		want4   []byte
		want6   []byte
	}{
		{name: "no source", want4: make([]byte, 8), want6: make([]byte, 32)},
		{name: "ipv4 source only", source4: source4, want4: slices.Concat(addr4[:], mask4[:]), want6: make([]byte, 32)},
		{name: "ipv6 source only", source6: source6, want4: make([]byte, 8), want6: slices.Concat(addr6[:], mask6[:])},
		{
			name: "both sources", source4: source4, source6: source6,
			want4: slices.Concat(addr4[:], mask4[:]), want6: slices.Concat(addr6[:], mask6[:]),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			module, err := unrdupshm.NewConfig(newOwner(), "unrdup0", unrdupconfig.Config{
				SourceV4: tc.source4, SourceV6: tc.source6, Services: mixedServices(),
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, unrdupshm.FreeConfig(module)) })
			config := configOf(module)

			require.Equal(t, tc.want4, sourceBytes(&config.Source4, 4), "the ipv4 source")
			require.Equal(t, tc.want6, sourceBytes(&config.Source6, 16), "the ipv6 source")
		})
	}
}

// peerOf is a peer as a configuration holds it: its family and the bytes
// of its address field.
type peerOf struct {
	Family layout.IpFamily
	Addr   [16]byte
}

// addrField returns the bytes the address field of a peer holds for an
// address: the address, zero padded.
func addrField(addr netip.Addr) [16]byte {
	var field [16]byte
	copy(field[:], addr.AsSlice())
	return field
}

// Test_NewConfig_WritesServicesWithPeers verifies that every service holds
// its peers in order with their families, and one without peers holds none.
func Test_NewConfig_WritesServicesWithPeers(t *testing.T) {
	config := newConfig(t, mixedServices())

	var got [][]peerOf
	services := unsafe.Slice(config.Services.Get(), config.ServiceCount)
	for idx := range services {
		service := &services[idx]
		require.Equal(t, service.PeerCount == 0, service.Peers.IsNil(), "a service holds a peer table only with peers")
		var peers []peerOf
		for _, peer := range unsafe.Slice(service.Peers.Get(), service.PeerCount) {
			peers = append(peers, peerOf{Family: peer.Family, Addr: *(*[16]byte)(unsafe.Pointer(&peer.Addr))})
		}
		got = append(got, peers)
	}
	require.Equal(t, [][]peerOf{
		{{layout.IpFamilyIp4, addrField(peer4)}, {layout.IpFamilyIp6, addrField(peer6)}},
		nil,
		{{layout.IpFamilyIp4, addrField(peer4)}},
		{{layout.IpFamilyIp6, addrField(peer6)}},
	}, got)
}

// endpoints returns the endpoints of a family as the configuration holds
// them.
func endpoints(table *layout.UnrdupEndpoint, count uint64) []layout.UnrdupEndpoint {
	return slices.Clone(unsafe.Slice(table, count))
}

// Test_NewConfig_MergesEndpointsByVIPAndPort verifies that each family
// holds one endpoint per VIP and port, in service and endpoint order.
//
// An endpoint names the first service serving it and the transports it is
// served over; a transport other than TCP and UDP makes none.
func Test_NewConfig_MergesEndpointsByVIPAndPort(t *testing.T) {
	tcp, udp := uint32(layout.UnrdupProtoTcpBit), uint32(layout.UnrdupProtoUdpBit)

	config := newConfig(t, mixedServices())

	require.Equal(t, []layout.UnrdupEndpoint{
		{ServiceIdx: 0, ProtoMask: tcp | udp},
		{ServiceIdx: 0, ProtoMask: tcp},
		{ServiceIdx: 0, ProtoMask: udp},
		{ServiceIdx: 1, ProtoMask: udp},
		{ServiceIdx: 3, ProtoMask: udp},
	}, endpoints(config.Endpoints4.Get(), config.Endpoint4Count), "the ipv4 endpoints")
	require.Equal(t, []layout.UnrdupEndpoint{
		{ServiceIdx: 2, ProtoMask: tcp},
	}, endpoints(config.Endpoints6.Get(), config.Endpoint6Count), "the ipv6 endpoints")
}

// Test_NewConfig_ClassifiesEndpoints verifies that each family's
// classifier names the endpoint of a served VIP and port, and none else.
//
// The lookup reads the attributes, the joint and the rule map as the
// dataplane does.
func Test_NewConfig_ClassifiesEndpoints(t *testing.T) {
	config := newConfig(t, mixedServices())
	classifier4, classifier6 := config.Classifier4.Get(), config.Classifier6.Get()
	// lookup returns the endpoint of a VIP and port, as the dataplane
	// finds it from the VIP's class and the port's.
	lookup := func(vip uint32, port uint16, rules *layout.Vline, joint *layout.ValueTable, ports *layout.ClassifyAttrPort) uint32 {
		return classifytest.Values(rules)[classifytest.Table(joint)[vip][classifytest.Values(&ports.Line)[port]]]
	}
	lookup4 := func(addr netip.Addr, port uint16) uint32 {
		key := binary.BigEndian.Uint32(addr.AsSlice())
		vip := classifytest.ReadNet4(&classifier4.SrcAttr).Class(key)
		return lookup(vip, port, &classifier4.RuleMap, &classifier4.RootJoint, &classifier4.PortAttr)
	}
	lookup6 := func(addr netip.Addr, port uint16) uint32 {
		bytes := addr.As16()
		key := classifytest.Net6Key{Hi: binary.BigEndian.Uint64(bytes[:8]), Lo: binary.BigEndian.Uint64(bytes[8:])}
		vip := classifytest.ReadNet6(&classifier6.SrcAttr).Class(key)
		return lookup(vip, port, &classifier6.RuleMap, &classifier6.RootJoint, &classifier6.PortAttr)
	}

	cases := []struct {
		name   string
		lookup func(netip.Addr, uint16) uint32
		vip    netip.Addr
		port   uint16
		want   uint32
	}{
		{"port served over both transports", lookup4, vip4, 443, 0},
		{"lowest port", lookup4, vip4, 0, 1},
		{"highest port", lookup4, vip4, 65535, 2},
		{"another vip", lookup4, otherVIP4, 53, 3},
		{"another service's port of the vip", lookup4, vip4, 8443, 4},
		{"port served over icmp only", lookup4, vip4, 80, classify.InvalidRule},
		{"port of another vip", lookup4, otherVIP4, 443, classify.InvalidRule},
		{"vip without a service", lookup4, netip.MustParseAddr("192.0.2.9"), 443, classify.InvalidRule},
		{"ipv6 port", lookup6, vip6, 443, 0},
		{"ipv6 port without a service", lookup6, vip6, 444, classify.InvalidRule},
		{"ipv6 vip without a service", lookup6, netip.MustParseAddr("2001:db8::2"), 443, classify.InvalidRule},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.lookup(tc.vip, tc.port))
		})
	}
}

// Test_NewConfig_LeavesFamilyWithoutEndpointsUnclassified verifies that a
// family serving no TCP or UDP endpoint gets no endpoints or classifier.
func Test_NewConfig_LeavesFamilyWithoutEndpointsUnclassified(t *testing.T) {
	cases := []struct {
		name     string
		services []unrdupconfig.Service
	}{
		{name: "no services"},
		{name: "services without endpoints", services: []unrdupconfig.Service{{VIP: vip6, Peers: []netip.Addr{peer4}}}},
		{
			name:     "endpoints of another transport",
			services: []unrdupconfig.Service{{VIP: vip6, Endpoints: []unrdupconfig.Endpoint{{Port: 443, Proto: protoICMP}}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := newConfig(t, tc.services)

			require.True(t, config.Classifier6.IsNil(), "the ipv6 classifier")
			require.True(t, config.Endpoints6.IsNil(), "the ipv6 endpoints")
			require.Zero(t, config.Endpoint6Count, "the count of ipv6 endpoints")
		})
	}
}

// Test_NewConfig_HoldsNoServicesWithoutServices verifies that a build of no
// services holds no service table and classifies nothing.
func Test_NewConfig_HoldsNoServicesWithoutServices(t *testing.T) {
	config := newConfig(t, nil)

	require.True(t, config.Services.IsNil(), "the service table")
	require.Zero(t, config.ServiceCount, "the count of services")
	require.True(t, config.Classifier4.IsNil(), "the ipv4 classifier")
	require.True(t, config.Classifier6.IsNil(), "the ipv6 classifier")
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

// Test_NewConfig_NamesMemoryContexts verifies that the classifiers hold
// their memory under the module's, in contexts named by family and role.
func Test_NewConfig_NamesMemoryContexts(t *testing.T) {
	config := newConfig(t, mixedServices())

	want := []string{
		"ip4:net4_src:lpm", "ip4:port_src:line", "ip4:root_joint:table", "ip4:rules",
		"ip6:net6_src:hi", "ip6:net6_src:lo", "ip6:net6_src:comb", "ip6:port_src:line", "ip6:root_joint:table", "ip6:rules",
	}
	slices.Sort(want)
	require.Equal(t, want, contextNames(&config.CpModule.Entity.MemoryContext))
}

// benchmarkServices returns that many services, half of each family, each
// serving two ports over both transports to two peers.
func benchmarkServices(count int) []unrdupconfig.Service {
	services := make([]unrdupconfig.Service, 0, count)
	for idx := range count {
		vip := netip.AddrFrom4([4]byte{10, byte(idx >> 16), byte(idx >> 8), byte(idx)})
		if idx%2 == 1 {
			vip = netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 14: byte(idx >> 8), 15: byte(idx)})
		}
		services = append(services, unrdupconfig.Service{
			VIP:   vip,
			Peers: []netip.Addr{peer4, peer6},
			Endpoints: []unrdupconfig.Endpoint{
				{Port: 443, Proto: unix.IPPROTO_TCP},
				{Port: 443, Proto: unix.IPPROTO_UDP},
				{Port: uint16(1024 + idx), Proto: unix.IPPROTO_TCP},
			},
		})
	}
	return services
}

// Benchmark_NewConfig measures building an unrdup configuration of 1,024
// services; each build is freed outside the measurement.
func Benchmark_NewConfig(b *testing.B) {
	services := benchmarkServices(1024)
	owner := newOwner()
	for b.Loop() {
		module, err := unrdupshm.NewConfig(owner, "unrdup0", withSources(services))
		require.NoError(b, err)
		b.StopTimer()
		require.NoError(b, unrdupshm.FreeConfig(module))
		b.StartTimer()
	}
}
