//go:build linux && (amd64 || arm64)

package l3bshm_test

import (
	"net/netip"
	"slices"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// serviceOwner attaches a native owner to a helper with both L3B object types.
func serviceOwner(t *testing.T) (*agent.Agent, *nativetest.Dataplane) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, CPMemory: uint64(128 * datasize.MB), Modules: []string{"l3b", "blackhole"}, ObjectTypes: []string{"l3b_session_table", "l3b_virtual_service"}})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", uint64(32*datasize.MB))
	require.NoError(t, err)
	return owner, dataplane
}

// completeService exercises both classifier families and tunnel layouts.
func completeService() l3bshm.VirtualServiceConfig {
	return l3bshm.VirtualServiceConfig{
		HashMask: 0xff, IndexMask: 0x7f, RingCapacity: 8,
		SchedulerFlags: 1, Flags: 3, DSCPFlags: 0xba,
		SourceFilterRules: []l3bshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}}},
		RealServers: []l3bshm.RealServer{
			{Type: l3bshm.IPv4, DestinationAddress: netip.MustParseAddr("192.0.2.1"), SourceNet: xnetip.MustParseNetwork("198.51.100.0/24")},
			{Type: l3bshm.IPv6, DestinationAddress: netip.MustParseAddr("2001:db8::1"), SourceNet: xnetip.MustParseNetwork("2001:db8:2::/64")},
		},
	}
}

// Test_NewVirtualService_EachAllocationFailure verifies that every failed
// allocation of the counters and of both source classifiers leaves the
// borrowed table, its records included, and the arena intact.
func Test_NewVirtualService_EachAllocationFailure(t *testing.T) {
	owner, _ := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	layer := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object())).Table.Head.Get()
	key := layout.L3sKey{Family: 4, SrcPort: 7, SrcAddr: netip.MustParseAddr("10.0.0.1").As16()}
	value := layout.L3sValue{Family: 4, ExpiresAt: 200, Destination: netip.MustParseAddr("192.0.2.1").As16()}
	var views statemap.Views
	view, err := views.Open(owner.Instance, layer)
	require.NoError(t, err)
	*(*layout.L3sKey)(view.Key(0)) = key
	*(*layout.L3sValue)(view.Value(0)) = value
	// recordIntact checks the record the table held before the build.
	recordIntact := func() {
		t.Helper()
		require.Equal(t, key, *(*layout.L3sKey)(view.Key(0)), "the borrowed table's record key")
		require.Equal(t, value, *(*layout.L3sValue)(view.Value(0)), "the borrowed table's record value")
	}
	before := snapshotOwner(owner)
	nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		expected := snapshotOwner(owner)
		service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
		if err != nil {
			require.Nil(t, service)
		} else {
			require.NoError(t, service.Free())
		}
		recordIntact()
		require.Equal(t, expected, snapshotOwner(owner))
		return err
	})
	recordIntact()
	require.Equal(t, before, snapshotOwner(owner))
	views.Release(layer)
	require.NoError(t, table.Free())
}

// Test_NewVirtualService_RealServerFamilies verifies that a tunnel type must
// agree with the address families of its endpoint before anything is
// allocated, that a valid endpoint is stored exactly as it was given, and
// that a service built without real servers stores none.
func Test_NewVirtualService_RealServerFamilies(t *testing.T) {
	owner, _ := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "families", 1, 64, 4)
	require.NoError(t, err)
	before := snapshotOwner(owner)
	destination4 := netip.MustParseAddr("198.51.100.1")
	destination6 := netip.MustParseAddr("2001:db8:1::1")
	mappedDestination := netip.MustParseAddr("::ffff:198.51.100.1")
	source4 := xnetip.MustParseNetwork("192.0.2.0/24")
	source6 := xnetip.MustParseNetwork("2001:db8::/64")
	mappedSource := xnetip.MustParseNetwork("::ffff:192.0.2.0/120")
	for _, tc := range []struct {
		name        string
		family      l3bshm.IPFamily
		destination netip.Addr
		source      xnetip.Network
		valid       bool
	}{
		{"native IPv4", l3bshm.IPv4, destination4, source4, true},
		{"native IPv6", l3bshm.IPv6, destination6, source6, true},
		{"mapped IPv6", l3bshm.IPv6, mappedDestination, mappedSource, true},
		{"mapped destination native IPv6 source", l3bshm.IPv6, mappedDestination, source6, true},
		{"native IPv6 destination mapped source", l3bshm.IPv6, destination6, mappedSource, true},
		{"zero IPv6 network", l3bshm.IPv6, destination6, xnetip.Network{}, true},
		{"IPv4 zero mask", l3bshm.IPv4, destination4, xnetip.MustParseNetwork("0.0.0.0/0"), true},
		{"IPv4 arbitrary mask", l3bshm.IPv4, destination4, xnetip.MustParseNetwork("192.0.2.0/255.0.255.0"), true},
		{"IPv6 arbitrary mask", l3bshm.IPv6, destination6, xnetip.MustParseNetwork("2001:db8::/ffff:0:ffff::"), true},
		{"IPv4 source IPv6 destination", l3bshm.IPv6, destination6, source4, false},
		{"IPv6 source IPv4 destination", l3bshm.IPv4, destination4, source6, false},
		{"IPv4 source mapped destination", l3bshm.IPv4, mappedDestination, source4, false},
		{"mapped source IPv4 destination", l3bshm.IPv6, destination4, mappedSource, false},
		{"IPv4 addresses IPv6 type", l3bshm.IPv6, destination4, source4, false},
		{"IPv6 addresses IPv4 type", l3bshm.IPv4, destination6, source6, false},
		{"unsupported type", l3bshm.IPFamily(99), destination4, source4, false},
		{"invalid destination IPv4 source", l3bshm.IPv4, netip.Addr{}, source4, false},
		{"invalid destination IPv6 source", l3bshm.IPv6, netip.Addr{}, source6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, err := l3bshm.NewVirtualService(owner, "families", l3bshm.VirtualServiceConfig{RealServers: []l3bshm.RealServer{{
				Type: tc.family, DestinationAddress: tc.destination, SourceNet: tc.source,
			}}}, table)
			if !tc.valid {
				require.ErrorContains(t, err, "real server 0")
				require.Nil(t, service)
				require.Equal(t, before, snapshotOwner(owner))
				return
			}
			require.NoError(t, err)
			virtualService := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService
			real := unsafe.Slice(virtualService.RealServers.Get(), virtualService.RealServerCount)[0]
			require.Equal(t, layout.IpFamily(tc.family), real.Type)
			if tc.family == l3bshm.IPv4 {
				require.Equal(t, tc.source.Addr().As4(), (*layout.Net4)(unsafe.Pointer(&real.SourceNet)).Addr)
				require.Equal(t, tc.source.Mask().As4(), (*layout.Net4)(unsafe.Pointer(&real.SourceNet)).Mask)
				require.Equal(t, tc.destination.As4(), (*layout.Net4Addr)(unsafe.Pointer(&real.DestinationAddr)).Bytes)
			} else {
				require.Equal(t, tc.source.Addr().As16(), (*layout.Net6)(unsafe.Pointer(&real.SourceNet)).Addr)
				require.Equal(t, tc.source.Mask().As16(), (*layout.Net6)(unsafe.Pointer(&real.SourceNet)).Mask)
				require.Equal(t, tc.destination.As16(), (*layout.Net6Addr)(unsafe.Pointer(&real.DestinationAddr)).Bytes)
			}
			require.NoError(t, service.Free())
			require.Equal(t, before, snapshotOwner(owner))
		})
	}
	t.Run("empty real collection", func(t *testing.T) {
		service, err := l3bshm.NewVirtualService(owner, "empty", l3bshm.VirtualServiceConfig{}, table)
		require.NoError(t, err)
		virtualService := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService
		require.Zero(t, virtualService.RealServerCount)
		require.NoError(t, service.Free())
		require.Equal(t, before, snapshotOwner(owner))
	})
	require.NoError(t, table.Free())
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

// Test_NewVirtualService_NamesMemoryContexts verifies that each address
// family holds its source filter in memory contexts of its own, named as
// the C build names them.
func Test_NewVirtualService_NamesMemoryContexts(t *testing.T) {
	owner, _ := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
	require.NoError(t, err)
	want := []string{
		"ip4:net4_src:lpm", "ip4:port:line", "ip4:root_joint:table", "ip4:rules",
		"ip6:net6_src:hi", "ip6:net6_src:lo", "ip6:port:line", "ip6:root_joint:table", "ip6:rules",
	}
	slices.Sort(want)
	require.Equal(t, want, contextNames(&service.Object().Entity.MemoryContext))
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}

// Test_VirtualService_LayoutRuntimeAndBorrowedTable verifies that runtime
// changes preserve the borrowed table and every tunnel field matches C layout.
func Test_VirtualService_LayoutRuntimeAndBorrowedTable(t *testing.T) {
	owner, _ := serviceOwner(t)
	before := snapshotOwner(owner)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	config := completeService()
	config.SessionTimeouts.TCPSyn = 9
	service, err := l3bshm.NewVirtualService(owner, "svc", config, table)
	require.NoError(t, err)
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService
	require.Equal(t, uint32(9), value.SessionTimeouts.TcpSyn)
	require.Equal(t, uint32(60_000), value.SessionTimeouts.Tcp)
	require.Equal(t, uint32(60_000), value.SessionTimeouts.TcpSynAck)
	require.Equal(t, uint32(60_000), value.SessionTimeouts.TcpFin)
	require.Equal(t, uint32(60_000), value.SessionTimeouts.Udp)
	require.Equal(t, uint32(60_000), value.SessionTimeouts.Other)
	require.Equal(t, config.HashMask, value.SchedulerHashMask)
	require.Equal(t, config.IndexMask, value.SchedulerIndexMask)
	require.Equal(t, config.Flags, value.Flags)
	require.Equal(t, config.DSCPFlags, value.DscpFlags)
	reals := unsafe.Slice(value.RealServers.Get(), value.RealServerCount)
	require.Equal(t, config.RealServers[0].SourceNet.Addr().As4(), (*layout.Net4)(unsafe.Pointer(&reals[0].SourceNet)).Addr)
	require.Equal(t, config.RealServers[1].SourceNet.Mask().As16(), (*layout.Net6)(unsafe.Pointer(&reals[1].SourceNet)).Mask)
	require.Equal(t, config.RealServers[1].DestinationAddress.As16(), (*layout.Net6Addr)(unsafe.Pointer(&reals[1].DestinationAddr)).Bytes)
	for _, real := range reals {
		require.Zero(t, real.State)
	}
	require.NoError(t, service.UpdateRing([]uint32{1, 0, 1}))
	sequence := value.RealRing.Sequence
	require.Error(t, service.UpdateRing([]uint32{2}))
	require.Error(t, service.UpdateRing(make([]uint32, 9)))
	require.Equal(t, sequence, value.RealRing.Sequence)
	require.Equal(t, []uint32{1, 0, 1}, unsafe.Slice(value.RealRing.ServerIndexes.Get(), value.RealRing.Count))
	require.NoError(t, service.SetRealServerState(1, true))
	require.Equal(t, layout.RealState(layout.L3bRealEnabled), reals[1].State)
	require.Error(t, service.SetRealServerState(2, true))
	require.NoError(t, service.UpdateRing(nil))
	require.Zero(t, value.RealRing.Count)
	require.NoError(t, service.Free())
	require.NotNil(t, table.Object())
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
	require.Equal(t, before, snapshotOwner(owner))
}

// Test_VirtualService_SharedSessionLayer verifies that two services
// share one mapping until the last worker context lets go of it.
func Test_VirtualService_SharedSessionLayer(t *testing.T) {
	owner, dp := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "shared", 2, 16, 4)
	require.NoError(t, err)
	layer := (*layout.L3bSessionTableObject)(unsafe.Pointer(table.Object())).Table.Head.Get()
	var services []*l3bshm.VirtualService
	var modules []*layout.CpModule
	objects := []*layout.CpObject{table.Object()}
	for _, name := range []string{"first", "second"} {
		service, err := l3bshm.NewVirtualService(owner, name, completeService(), table)
		require.NoError(t, err)
		services = append(services, service)
		objects = append(objects, service.Object())
		module, err := cpconfig.NewBlackhole(owner, name)
		require.NoError(t, err)
		_, err = cpconfig.LinkObject(module, l3bshm.VirtualServiceObjectType, name)
		require.NoError(t, err)
		modules = append(modules, module)
	}
	deliver := cpconfig.WithDelivery(dp.Deliver)
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, objects, deliver))
	require.Zero(t, layer.DpRefcnt)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, modules, deliver))
	require.Equal(t, uint64(2), layer.DpRefcnt)
	first := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(services[0].Object())).VirtualService
	second := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(services[1].Object())).VirtualService
	addr := first.AbsSessionLayer
	require.NotZero(t, addr)
	require.Equal(t, addr, second.AbsSessionLayer)
	view := layer.KeyStore.AbsView
	require.NotZero(t, view)
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "first", deliver))
	require.Equal(t, uint64(1), layer.DpRefcnt)
	require.Zero(t, first.AbsSessionLayer)
	require.Equal(t, addr, second.AbsSessionLayer)
	require.Equal(t, view, layer.KeyStore.AbsView)
	require.NoError(t, cpconfig.DeleteModule(owner.Instance, "blackhole", "second", deliver))
	require.Zero(t, layer.DpRefcnt)
	require.Zero(t, second.AbsSessionLayer)
	require.Zero(t, layer.Buckets.AbsView)
	require.Zero(t, layer.KeyStore.AbsView)
	require.Zero(t, layer.ValueStore.AbsView)

	for _, module := range modules {
		require.NoError(t, cpconfig.FreeBlackhole(module))
	}
	require.NoError(t, cpconfig.DeleteObjects(owner.Instance, l3bshm.VirtualServiceObjectType, []string{"first", "second"}, deliver))
	for _, service := range services {
		require.NoError(t, service.Free())
	}
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, "l3b_session_table", "shared", deliver))
	require.NoError(t, table.Free())
}

// Test_VirtualService_FreePinnedGeneration verifies that both objects remain
// allocated until the retired generation's last reader releases its reference.
func Test_VirtualService_FreePinnedGeneration(t *testing.T) {
	owner, dataplane := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
	require.NoError(t, err)
	options := []cpconfig.UpdateOption{cpconfig.WithDelivery(dataplane.Deliver)}
	require.NoError(t, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{service.Object(), table.Object()}, options...))
	previous, err := owner.Instance.Pin()
	require.NoError(t, err)
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, "l3b_virtual_service", "svc", options...))
	require.NoError(t, cpconfig.DeleteObject(owner.Instance, "l3b_session_table", "svc", options...))
	require.ErrorIs(t, service.Free(), cpconfig.ErrStillReferenced)
	require.ErrorIs(t, table.Free(), cpconfig.ErrStillReferenced)
	previous.Release()
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}

// Test_VirtualService_RingSequenceNeverWraps verifies that the final update
// succeeds once and an exhausted or odd sequence leaves every ring word intact.
func Test_VirtualService_RingSequenceNeverWraps(t *testing.T) {
	owner, _ := serviceOwner(t)
	table, err := l3bshm.NewSessionTable(owner, "svc", 2, 16, 4)
	require.NoError(t, err)
	service, err := l3bshm.NewVirtualService(owner, "svc", completeService(), table)
	require.NoError(t, err)
	ring := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object())).VirtualService.RealRing
	ring.Sequence = ^uint32(0) - 3
	require.NoError(t, service.UpdateRing([]uint32{1, 0}))
	require.Equal(t, ^uint32(0)-1, ring.Sequence)
	for _, sequence := range []uint32{^uint32(0) - 1, ^uint32(0), 1} {
		ring.Sequence = sequence
		before := append([]uint32{}, unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity)...)
		require.Error(t, service.UpdateRing([]uint32{0}))
		require.Equal(t, sequence, ring.Sequence)
		require.EqualValues(t, 2, ring.Count)
		require.Equal(t, before, unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity))
	}
	require.NoError(t, service.Free())
	require.NoError(t, table.Free())
}
